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

// applyProfile applies profile changes, skipping invalid ones. A change
// that doesn't fit makes room first: the profile is condensed, with the
// detail moved to memory, rather than the new information being dropped.
func (l *Learner) applyProfile(ctx context.Context, ops []profileOp) int {
	ws := l.Brain.Workspace()
	n := 0
	condensed := false
	for _, op := range ops {
		if strings.TrimSpace(op.Section) == "" {
			continue
		}
		if op.Mode == "" {
			op.Mode = EditAppend
		}
		edit := SectionEdit{File: UserFile, Section: op.Section, Mode: op.Mode, Content: op.Content}
		before := ws.Read(UserFile)
		_, err := ws.EditSection(edit)
		if errors.Is(err, ErrProfileTooLong) && !condensed {
			condensed = true
			if cerr := l.condenseProfile(ctx); cerr != nil {
				l.Log.Warn("could not condense the profile", "err", cerr)
			}
			before = ws.Read(UserFile)
			_, err = ws.EditSection(edit)
		}
		if err != nil {
			l.Log.Warn("profile update skipped", "section", op.Section, "err", err)
			continue
		}
		if ws.Read(UserFile) != before {
			n++
		}
	}
	if n > 0 {
		l.Log.Info("updated the owner profile", "changes", n)
		// Keep headroom, so the assistant's own edits mid-conversation fit.
		if !condensed && len(ws.Read(UserFile)) > MaxProfileChars*85/100 {
			if err := l.condenseProfile(ctx); err != nil {
				l.Log.Warn("could not condense the profile", "err", err)
			}
		}
	}
	return n
}

// profileTargetChars is what condensing aims for, leaving room to grow.
const profileTargetChars = MaxProfileChars * 6 / 10

const condenseSystem = `You keep a personal AI assistant's owner profile short. The profile (USER.md) is read with every message and is near its size limit. Rewrite it to under %d characters.

- Keep its sections (Basics, Work, People, Preferences, and any others it has). Short bullet lines, one item each.
- Keep every essential: name and how to address them, location, timezone, languages, roles, main projects and clients, the people who matter most, standing preferences.
- Merge overlapping lines and tighten wording. Don't invent or infer anything.
- Move detail that isn't essential (specifics of projects, histories, secondary people, narrow preferences) out to memories, each a self-contained sentence, so nothing is lost.

Output a single JSON object and nothing else:
{"profile": [{"section": "Basics", "content": "- line\n- line"}], "memories": [{"kind": "fact|preference|note", "content": "..."}]}
List every section with its complete new content; a section you leave out is kept as it is.`

// condenseProfile shortens USER.md. Detail is saved to memory before the
// sections are rewritten, so the rewrite never loses anything.
func (l *Learner) condenseProfile(ctx context.Context) error {
	ws := l.Brain.Workspace()
	profile := ws.ForPrompt(UserFile)
	if profile == "" {
		return nil
	}
	resp, err := l.Provider.Stream(ctx, &llm.Request{
		Background: true,
		Model:      l.model(),
		System:     []llm.SystemBlock{{Text: fmt.Sprintf(condenseSystem, profileTargetChars), Cache: true}},
		Messages:   []llm.Message{llm.UserText(fmt.Sprintf("<profile chars=\"%d\">\n%s\n</profile>\n\nReturn the JSON object now.", len(profile), profile))},
		MaxTokens:  8000,
		Effort:     llm.EffortLow,
	}, nil)
	if err != nil {
		return err
	}
	var out struct {
		Profile []struct {
			Section string `json:"section"`
			Content string `json:"content"`
		} `json:"profile"`
		Memories []struct {
			Kind    string `json:"kind"`
			Content string `json:"content"`
		} `json:"memories"`
	}
	if err := decodeJSONObject(resp.Message.TextContent(), &out); err != nil {
		return fmt.Errorf("parse condensed profile: %w", err)
	}
	// Sections left out stay as they are, so measure the result, not the reply.
	doc := parseMarkdown(stripComments(ws.Read(UserFile)))
	for _, p := range out.Profile {
		if i := doc.find(strings.TrimSpace(strings.TrimLeft(p.Section, "# "))); i >= 0 && strings.TrimSpace(p.Content) != "" {
			doc.sections[i].body = strings.TrimSpace(p.Content)
		}
	}
	if after := len(doc.String()); after >= len(ws.Read(UserFile)) {
		return fmt.Errorf("condensed profile is not shorter (%d → %d characters)", len(ws.Read(UserFile)), after)
	}

	moved := 0
	for _, m := range out.Memories {
		kind := m.Kind
		if !validKind(kind) || kind == store.KindLesson {
			kind = store.KindNote
		}
		if strings.TrimSpace(m.Content) == "" || l.isDuplicate(ctx, kind, m.Content) {
			continue
		}
		if _, err := l.Store.AddMemory(ctx, store.Memory{Kind: kind, Content: m.Content, Confidence: 0.8, Source: "profile-condense"}); err == nil {
			moved++
		}
	}
	changed := 0
	for _, p := range out.Profile {
		if strings.TrimSpace(p.Section) == "" || strings.TrimSpace(p.Content) == "" {
			continue // never blank a section here
		}
		if _, err := ws.EditSection(SectionEdit{File: UserFile, Section: p.Section, Mode: EditReplace, Content: p.Content}); err == nil {
			changed++
		}
	}
	l.Log.Info("condensed the owner profile", "from_chars", len(profile), "to_chars", len(ws.ForPrompt(UserFile)),
		"sections", changed, "moved_to_memory", moved)
	return nil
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
	prompt := "<profile>\n" + profile + "\n</profile>\n\n<memories>\n" + sb.String() + "</memories>\n\n"
	if len(profile) > MaxProfileChars/2 {
		prompt += fmt.Sprintf("The profile is %d characters; it must stay well under %d. Don't let it grow: "+
			"tighten the sections you change, and leave details in memories.\n\n", len(profile), MaxProfileChars)
	}
	prompt += "Return the JSON object now."

	resp, err := l.Provider.Stream(ctx, &llm.Request{
		Background: true,
		Model:      l.model(),
		System:     []llm.SystemBlock{{Text: consolidateSystem, Cache: true}},
		Messages:   []llm.Message{llm.UserText(prompt)},
		MaxTokens:  8000,
		Effort:     llm.EffortLow,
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
	n := l.applyProfile(ctx, out.Profile)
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
