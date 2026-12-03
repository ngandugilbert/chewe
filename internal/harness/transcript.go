package harness

import (
	"fmt"
	"strings"

	"github.com/chewe-ai/chewe/internal/llm"
	"github.com/chewe-ai/chewe/internal/store"
)

// isTurnStart reports whether m begins a user turn (typed input, not tool results).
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
