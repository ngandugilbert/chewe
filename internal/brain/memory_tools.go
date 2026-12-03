package brain

import (
	"context"
	"fmt"
	"strings"

	"github.com/chewe-ai/chewe/internal/store"
	"github.com/chewe-ai/chewe/internal/tools"
)

// Tools returns the memory tools. They are owner-only: other people talking to
// the agent can neither read nor change what it knows about its owner.
func (b *Brain) Tools() []tools.Tool {
	type saveArgs struct {
		Content    string  `json:"content"`
		Kind       string  `json:"kind"`
		Confidence float64 `json:"confidence"`
	}
	type searchArgs struct {
		Query string `json:"query"`
		Limit int    `json:"limit"`
	}
	type updateArgs struct {
		ID      int64  `json:"id"`
		Content string `json:"content"`
	}
	type forgetArgs struct {
		ID int64 `json:"id"`
	}
	kinds := `"enum":["fact","preference","lesson","note"]`

	type profileArgs struct {
		File    string `json:"file"`
		Section string `json:"section"`
		Mode    string `json:"mode"`
		Content string `json:"content"`
	}
	return []tools.Tool{
		tools.New("profile_update",
			"Edit one section of an identity file. file: \"user\" (USER.md, the owner profile: sections Basics, Work, People, Preferences), "+
				"\"soul\" (your persona; only when the owner asks you to change), \"agents\" (the owner's standing instructions; only when they ask), "+
				"\"heartbeat\" (what to check on each heartbeat). mode: append (add lines; existing lines are skipped), "+
				"replace (the section becomes content: use it to correct or condense), remove (delete lines containing content; empty content deletes the section). "+
				"Write short markdown bullet lines (\"- Lives in Lusaka, Zambia (CAT, UTC+2)\"). Returns the section as it now reads. Previous versions are kept in .history/.",
			`{"type":"object","properties":{"file":{"type":"string","enum":["user","soul","agents","heartbeat"]},"section":{"type":"string"},"mode":{"type":"string","enum":["append","replace","remove"]},"content":{"type":"string"}},"required":["file","section","mode"]}`,
			tools.RiskOwner,
			func(_ context.Context, _ tools.Caller, a profileArgs) (string, error) {
				file, ok := ProfileFile(a.File)
				if !ok {
					return "", fmt.Errorf("file must be user, soul, agents or heartbeat")
				}
				out, err := b.ws.EditSection(SectionEdit{File: file, Section: a.Section, Mode: a.Mode, Content: a.Content})
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("%s updated. ## %s now reads:\n%s", file, strings.TrimLeft(strings.TrimSpace(a.Section), "# "), out), nil
			}),
		tools.New("memory_save",
			"Save a specific detail worth remembering long-term: project or client details, facts about people, events and dates, decisions, follow-ups. "+
				"Essentials about the owner (name, location, timezone, roles, key people, standing preferences) go in their profile with profile_update instead, not here. "+
				"kind: fact (true things), preference (a narrow preference not worth the profile), lesson (guidance for yourself from a mistake or feedback: \"When X, do Y\"), note (anything else). Write one self-contained sentence.",
			`{"type":"object","properties":{"content":{"type":"string"},"kind":{"type":"string",`+kinds+`},"confidence":{"type":"number","description":"0-1, default 0.8"}},"required":["content","kind"]}`,
			tools.RiskOwner,
			func(ctx context.Context, c tools.Caller, a saveArgs) (string, error) {
				if strings.TrimSpace(a.Content) == "" {
					return "", fmt.Errorf("content is empty")
				}
				if a.Confidence <= 0 || a.Confidence > 1 {
					a.Confidence = 0.8
				}
				if a.Kind != store.KindLesson {
					if line, ok := b.inProfile(a.Content); ok {
						return fmt.Sprintf("not saved: the owner profile already says %q. Edit the profile with profile_update if it changed.", line), nil
					}
				}
				// Avoid near-duplicates: update the closest match instead.
				if similar, _ := b.st.SearchMemories(ctx, a.Content, 3); len(similar) > 0 {
					for _, m := range similar {
						if m.Kind == a.Kind && Similarity(m.Content, a.Content) >= 0.75 {
							if err := b.st.UpdateMemory(ctx, m.ID, a.Content, max(m.Confidence, a.Confidence)); err != nil {
								return "", err
							}
							return fmt.Sprintf("updated existing memory #%d", m.ID), nil
						}
					}
				}
				id, err := b.st.AddMemory(ctx, store.Memory{Kind: a.Kind, Content: a.Content, Confidence: a.Confidence, Source: "agent:" + c.Channel})
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("saved memory #%d", id), nil
			}),
		tools.New("memory_search",
			"Search long-term memory by keywords. Returns matching memories with their ids.",
			`{"type":"object","properties":{"query":{"type":"string"},"limit":{"type":"integer"}},"required":["query"]}`,
			tools.RiskOwner,
			func(ctx context.Context, _ tools.Caller, a searchArgs) (string, error) {
				if a.Limit <= 0 || a.Limit > 50 {
					a.Limit = 10
				}
				ms, err := b.st.SearchMemories(ctx, a.Query, a.Limit)
				if err != nil {
					return "", err
				}
				if len(ms) == 0 {
					return "no matching memories", nil
				}
				var sb strings.Builder
				for _, m := range ms {
					fmt.Fprintf(&sb, "#%d [%s, conf %.1f, %s] %s\n", m.ID, m.Kind, m.Confidence, m.UpdatedAt.Format("2006-01-02"), m.Content)
				}
				return sb.String(), nil
			}),
		tools.New("memory_update",
			"Replace the content of a memory that is outdated or wrong.",
			`{"type":"object","properties":{"id":{"type":"integer"},"content":{"type":"string"}},"required":["id","content"]}`,
			tools.RiskOwner,
			func(ctx context.Context, _ tools.Caller, a updateArgs) (string, error) {
				if err := b.st.UpdateMemory(ctx, a.ID, a.Content, 0.9); err != nil {
					return "", err
				}
				return fmt.Sprintf("updated memory #%d", a.ID), nil
			}),
		tools.New("memory_forget",
			"Forget a memory (it is archived and no longer recalled).",
			`{"type":"object","properties":{"id":{"type":"integer"}},"required":["id"]}`,
			tools.RiskOwner,
			func(ctx context.Context, _ tools.Caller, a forgetArgs) (string, error) {
				if err := b.st.ArchiveMemory(ctx, a.ID); err != nil {
					return "", err
				}
				return fmt.Sprintf("forgot memory #%d", a.ID), nil
			}),
	}
}

// Similarity is the Jaccard overlap of the two texts' word sets (0..1).
func Similarity(a, b string) float64 {
	wa, wb := wordSet(a), wordSet(b)
	if len(wa) == 0 || len(wb) == 0 {
		return 0
	}
	inter := 0
	for w := range wa {
		if wb[w] {
			inter++
		}
	}
	return float64(inter) / float64(len(wa)+len(wb)-inter)
}

func wordSet(s string) map[string]bool {
	out := map[string]bool{}
	for w := range strings.FieldsSeq(strings.ToLower(s)) {
		w = strings.Trim(w, ".,;:!?\"'()[]")
		if w != "" {
			out[w] = true
		}
	}
	return out
}

// inProfile reports whether the owner profile already records content,
// returning the matching line.
func (b *Brain) inProfile(content string) (string, bool) {
	for _, l := range b.ws.Lines(UserFile) {
		if Similarity(l, content) >= 0.6 {
			return l, true
		}
	}
	return "", false
}
