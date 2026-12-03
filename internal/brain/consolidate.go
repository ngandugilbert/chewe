package brain

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/chewe-ai/chewe/internal/llm"
	"github.com/chewe-ai/chewe/internal/store"
)

// profileOp is a change to the owner profile proposed by the learner.
type profileOp struct {
	Section string `json:"section"`
	Mode    string `json:"mode"`
	Content string `json:"content"`
}

// applyProfile applies profile changes, skipping invalid ones.
func (l *Learner) applyProfile(ops []profileOp) int {
	n := 0
	for _, op := range ops {
		if strings.TrimSpace(op.Section) == "" {
			continue
		}
		if op.Mode == "" {
			op.Mode = EditAppend
		}
		before := l.Brain.Workspace().Read(UserFile)
		if _, err := l.Brain.Workspace().EditSection(SectionEdit{File: UserFile, Section: op.Section, Mode: op.Mode, Content: op.Content}); err != nil {
			l.Log.Warn("profile update skipped", "section", op.Section, "err", err)
			continue
		}
		if l.Brain.Workspace().Read(UserFile) != before {
			n++
		}
	}
	if n > 0 {
		l.Log.Info("updated the owner profile", "changes", n)
	}
	return n
}

const consolidatedKey = "brain.consolidated_at"

// ConsolidateEvery is how often knowledge is consolidated (when it changed).
const ConsolidateEvery = 24 * time.Hour

const consolidateSystem = `You curate what a personal AI assistant knows about its owner. It keeps two kinds of knowledge:
- The profile (USER.md): the essentials, read with every message, in sections Basics (name, how to address them, location, timezone, languages), Work (roles, employer or business, main projects and clients, one line each), People (who matters to them) and Preferences (standing preferences: how they like answers, tools, working hours). Short bullet lines; the whole profile should stay under about 40 lines.
- Memories: everything more specific, recalled when relevant.

Tidy them up:
1. Essentials that are only in memories move to the profile; then "forget" those memories.
2. Memories that the profile already covers are "forget"-ed.
3. Duplicate or overlapping memories are merged: "update" one with the combined text and "forget" the rest.
4. Contradictions are resolved in favour of the most recently updated information.
5. Keep everything the owner wrote in the profile unless newer information contradicts it. Don't invent or infer anything that isn't stated.

Output a single JSON object and nothing else:
{
  "profile": [{"section": "Basics|Work|People|Preferences", "mode": "replace", "content": "- line\n- line"}],
  "memories": [{"op": "update", "id": 12, "content": "merged text"}, {"op": "forget", "id": 7}]
}
Use "replace" with the complete new content of each section you change; leave unchanged sections out. Only use memory ids that are listed. Returning {"profile": [], "memories": []} is fine when everything is already in order.`

// MaybeConsolidate runs Consolidate when memories changed since the last
// run and it hasn't run in the past ConsolidateEvery.
func (l *Learner) MaybeConsolidate(ctx context.Context) {
	last, err := l.Store.GetTime(ctx, consolidatedKey)
	if err != nil || time.Since(last) < ConsolidateEvery {
		return
	}
	changed := false
	for _, kind := range []string{store.KindFact, store.KindPreference, store.KindNote} {
		ms, err := l.Store.ListMemories(ctx, kind, 500)
		if err != nil {
			return
		}
		for _, m := range ms {
			changed = changed || m.UpdatedAt.After(last)
		}
	}
	if !changed {
		return
	}
	if n, err := l.Consolidate(ctx); err != nil {
		if !errors.Is(err, llm.ErrNoModel) {
			l.Log.Warn("consolidation failed", "err", err)
		}
	} else if n > 0 {
		l.Log.Info("consolidated knowledge", "changes", n)
	}
}

// Consolidate moves essentials from memory into the owner profile, drops
// memories the profile covers, and merges duplicates.
func (l *Learner) Consolidate(ctx context.Context) (int, error) {
	known := map[int64]store.Memory{}
	var sb strings.Builder
	for _, kind := range []string{store.KindFact, store.KindPreference, store.KindNote} {
		ms, err := l.Store.ListMemories(ctx, kind, 300)
		if err != nil {
			return 0, err
		}
		for _, m := range ms {
			known[m.ID] = m
			fmt.Fprintf(&sb, "#%d [%s, updated %s] %s\n", m.ID, m.Kind, m.UpdatedAt.Format("2006-01-02"), m.Content)
		}
	}
	if len(known) == 0 {
		return 0, l.Store.SetTime(ctx, consolidatedKey, time.Now())
	}
	profile := l.Brain.Workspace().ForPrompt(UserFile)
	if profile == "" {
		profile = "(empty)"
	}
	prompt := "<profile>\n" + profile + "\n</profile>\n\n<memories>\n" + sb.String() + "</memories>\n\nReturn the JSON object now."

	resp, err := l.Provider.Stream(ctx, &llm.Request{
		Model:     l.model(),
		System:    []llm.SystemBlock{{Text: consolidateSystem, Cache: true}},
		Messages:  []llm.Message{llm.UserText(prompt)},
		MaxTokens: 8000,
		Effort:    llm.EffortLow,
	}, nil)
	if err != nil {
		return 0, err
	}
	var out struct {
		Profile  []profileOp `json:"profile"`
		Memories []struct {
			Op      string `json:"op"`
			ID      int64  `json:"id"`
			Content string `json:"content"`
		} `json:"memories"`
	}
	if err := decodeJSONObject(resp.Message.TextContent(), &out); err != nil {
		return 0, fmt.Errorf("parse consolidation: %w", err)
	}
	n := l.applyProfile(out.Profile)
	for _, m := range out.Memories {
		cur, ok := known[m.ID]
		if !ok {
			continue // only memories we showed it
		}
		switch m.Op {
		case "forget":
			if l.Store.ArchiveMemory(ctx, m.ID) == nil {
				n++
			}
		case "update":
			if c := strings.TrimSpace(m.Content); c != "" && c != cur.Content && l.Store.UpdateMemory(ctx, m.ID, c, max(cur.Confidence, 0.8)) == nil {
				n++
			}
		}
	}
	return n, l.Store.SetTime(ctx, consolidatedKey, time.Now())
}
