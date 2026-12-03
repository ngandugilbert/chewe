package harness

import (
	"context"
	"fmt"
	"strings"

	"github.com/chewe-ai/chewe/internal/llm"
	"github.com/chewe-ai/chewe/internal/store"
)

const compactPrompt = `You maintain the running memory of a conversation between an AI assistant and its owner.
Merge the previous summary (if any) and the new transcript into one updated summary.
Keep: decisions, facts learned, open tasks and promises, the user's current goals, names, numbers, file paths, and anything the assistant must not forget.
Drop: pleasantries, repeated content, raw tool output that no longer matters.
Write compact bullet points grouped under short headings. No preamble.`

// maybeCompact summarises older history when it grows past the budget. The
// cut is always placed at the start of a real user turn so tool calls and
// their results are never separated.
func (r *Runner) maybeCompact(ctx context.Context, sess *store.Session, history []llm.Message) ([]llm.Message, error) {
	if EstimateTokens(history) < r.cfg.CompactAtTokens {
		return history, nil
	}
	stored, err := r.store.History(ctx, sess.ID)
	if err != nil {
		return history, err
	}
	if len(stored) != len(history) {
		return history, nil // in-memory history diverged from storage; compact next turn
	}

	cut := -1
	for i := len(stored) - r.cfg.KeepRecentMessages; i > 0; i-- {
		if isTurnStart(stored[i].Message) {
			cut = i
			break
		}
	}
	if cut <= 0 {
		return history, nil
	}

	transcript := Transcript(messagesOf(stored[:cut]), 400_000)
	var prompt strings.Builder
	if sess.Summary != "" {
		fmt.Fprintf(&prompt, "<previous_summary>\n%s\n</previous_summary>\n\n", sess.Summary)
	}
	fmt.Fprintf(&prompt, "<transcript>\n%s\n</transcript>", transcript)

	resp, err := r.provider.Stream(ctx, &llm.Request{
		Model:     r.BackgroundModel(),
		System:    []llm.SystemBlock{{Text: compactPrompt}},
		Messages:  []llm.Message{llm.UserText(prompt.String())},
		MaxTokens: 8000,
		Effort:    llm.EffortLow,
	}, nil)
	if err != nil {
		return history, err
	}
	summary := strings.TrimSpace(resp.Message.TextContent())
	if summary == "" {
		return history, fmt.Errorf("empty summary")
	}
	if err := r.store.Compact(ctx, sess.ID, stored[cut-1].ID, summary); err != nil {
		return history, err
	}
	sess.Summary = summary
	r.log.Info("compacted session", "session", sess.ID, "messages", cut, "summary_chars", len(summary))
	return messagesOf(stored[cut:]), nil
}

func isTurnStart(m llm.Message) bool {
	if m.Role != llm.RoleUser {
		return false
	}
	for _, p := range m.Parts {
		if p.Kind == llm.PartToolResult {
			return false
		}
	}
	return true
}

func messagesOf(stored []store.StoredMessage) []llm.Message {
	out := make([]llm.Message, len(stored))
	for i, s := range stored {
		out[i] = s.Message
	}
	return out
}

// Transcript renders messages as plain text for summarisation and reflection,
// dropping per-turn context blocks and reasoning, and clipping tool output.
func Transcript(msgs []llm.Message, maxChars int) string {
	var b strings.Builder
	for _, m := range msgs {
		for _, p := range m.Parts {
			switch p.Kind {
			case llm.PartText:
				text := StripContext(p.Text)
				if text == "" {
					continue
				}
				who := "User"
				if m.Role == llm.RoleAssistant {
					who = "Assistant"
				}
				fmt.Fprintf(&b, "%s: %s\n", who, text)
			case llm.PartToolCall:
				fmt.Fprintf(&b, "Assistant called %s(%s)\n", p.ToolName, clip(string(p.Args), 300))
			case llm.PartToolResult:
				status := "result"
				if p.IsError {
					status = "error"
				}
				fmt.Fprintf(&b, "Tool %s %s: %s\n", p.ToolName, status, clip(p.Text, 600))
			case llm.PartImage:
				fmt.Fprintf(&b, "User sent an image %s\n", p.Name)
			case llm.PartDocument:
				fmt.Fprintf(&b, "User sent a document %s\n", p.Name)
			}
		}
	}
	s := b.String()
	if len(s) > maxChars {
		s = "…" + s[len(s)-maxChars:]
	}
	return s
}

func clip(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
