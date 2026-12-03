package channel

import (
	"strings"
	"unicode/utf8"
)

// Chunk splits text into pieces of at most limit characters, preferring
// paragraph, then line, then word boundaries, and keeping fenced code blocks
// valid across splits (a fence open at a split is closed and reopened).
func Chunk(text string, limit int) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if limit < 100 {
		limit = 100
	}
	var out []string
	openFence := "" // the fence line (e.g. "```go") open at the start of the rest
	for text != "" {
		prefix := ""
		if openFence != "" {
			prefix = openFence + "\n"
		}
		budget := limit - utf8.RuneCountInString(prefix) - 4 // room for a closing fence
		if utf8.RuneCountInString(text) <= budget {
			out = append(out, prefix+text)
			break
		}
		cut := splitPoint(text, budget)
		piece := strings.TrimRight(text[:cut], " \n")
		text = strings.TrimLeft(text[cut:], " \n")

		fence := fenceStateAfter(openFence, piece)
		chunk := prefix + piece
		if fence != "" {
			chunk += "\n```"
		}
		out = append(out, chunk)
		openFence = fence
	}
	return out
}

// splitPoint returns a byte index <= the rune budget at a natural boundary.
func splitPoint(s string, budget int) int {
	maxByte, n := len(s), 0
	for i := range s {
		if n == budget {
			maxByte = i
			break
		}
		n++
	}
	window := s[:maxByte]
	minUseful := maxByte / 2
	for _, sep := range []string{"\n\n", "\n", ". ", " "} {
		if i := strings.LastIndex(window, sep); i > minUseful {
			return i + len(sep)
		}
	}
	return maxByte
}

// fenceStateAfter tracks ``` fences through piece, starting from open.
func fenceStateAfter(open, piece string) string {
	state := open
	for line := range strings.SplitSeq(piece, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "```") {
			if state == "" {
				state = t
			} else {
				state = ""
			}
		}
	}
	return state
}
