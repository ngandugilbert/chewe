package channel

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestChunkRespectsLimitAndFences(t *testing.T) {
	var b strings.Builder
	b.WriteString("Intro paragraph.\n\n```go\n")
	for i := 0; i < 80; i++ {
		b.WriteString("fmt.Println(\"line of code number something\")\n")
	}
	b.WriteString("```\n\nOutro ünïcödé text.")
	chunks := Chunk(b.String(), 500)
	if len(chunks) < 3 {
		t.Fatalf("expected several chunks, got %d", len(chunks))
	}
	for i, c := range chunks {
		if n := utf8.RuneCountInString(c); n > 500 {
			t.Errorf("chunk %d has %d runes", i, n)
		}
		if strings.Count(c, "```")%2 != 0 {
			t.Errorf("chunk %d has an unbalanced code fence:\n%s", i, c)
		}
	}
	if !strings.HasSuffix(chunks[len(chunks)-1], "Outro ünïcödé text.") {
		t.Error("lost the tail")
	}
}

func TestChunkShortText(t *testing.T) {
	if got := Chunk("  hi  ", 2000); len(got) != 1 || got[0] != "hi" {
		t.Fatalf("got %q", got)
	}
	if got := Chunk("   ", 2000); got != nil {
		t.Fatalf("got %q", got)
	}
}
