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

	return []tools.Tool{
		tools.New("memory_save",
			"Save something worth remembering long-term about the owner or their world. kind: fact (true things: people, projects, places, routines), preference (how they like things done), lesson (guidance for yourself learned from a mistake or feedback), note (anything else). Write it as a self-contained sentence.",
			`{"type":"object","properties":{"content":{"type":"string"},"kind":{"type":"string",`+kinds+`},"confidence":{"type":"number","description":"0-1, default 0.8"}},"required":["content","kind"]}`,
			tools.RiskOwner,
			func(ctx context.Context, c tools.Caller, a saveArgs) (string, error) {
				if strings.TrimSpace(a.Content) == "" {
					return "", fmt.Errorf("content is empty")
				}
				if a.Confidence <= 0 || a.Confidence > 1 {
					a.Confidence = 0.8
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
	for _, w := range strings.Fields(strings.ToLower(s)) {
		w = strings.Trim(w, ".,;:!?\"'()[]")
		if w != "" {
			out[w] = true
		}
	}
	return out
}
