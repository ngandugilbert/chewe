package tui

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func bigPaste(n int) string {
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "line %d\r\n", i)
	}
	return b.String()
}

func TestLargePasteIsFoldedAndExpandedOnSend(t *testing.T) {
	m, sent := drive(t, 80, 30)
	m.Update(tea.PasteMsg{Content: bigPaste(61)})
	if got := m.ta.Value(); got != "[Pasted text #1 +61 lines]" {
		t.Fatalf("input = %q, want placeholder", got)
	}
	checkFits(t, "folded paste", frame(m), 80, 30)

	if cmd := type_(m, " explain this"); cmd != nil {
		cmd()
	}
	if len(*sent) != 1 {
		t.Fatalf("sent %d messages, want 1", len(*sent))
	}
	want := strings.ReplaceAll(bigPaste(61), "\r\n", "\n") + " explain this"
	if (*sent)[0] != want {
		t.Fatalf("sent %q, want expanded paste", (*sent)[0])
	}
	if last := m.entries[len(m.entries)-1]; !strings.Contains(last.text, "[Pasted text #1 +61 lines]") {
		t.Fatalf("transcript should keep the placeholder, got %q", last.text)
	}
}

func TestSmallPasteIsInsertedAsIs(t *testing.T) {
	m, _ := drive(t, 80, 30)
	m.Update(tea.PasteMsg{Content: "one\r\ntwo"})
	if got := m.ta.Value(); got != "one\ntwo" {
		t.Fatalf("input = %q", got)
	}
}

func TestLongSingleLinePasteIsFolded(t *testing.T) {
	m, _ := drive(t, 80, 30)
	m.Update(tea.PasteMsg{Content: strings.Repeat("x", 900)})
	if got := m.ta.Value(); got != "[Pasted text #1 +900 chars]" {
		t.Fatalf("input = %q", got)
	}
}

func TestBackspaceDeletesWholePlaceholder(t *testing.T) {
	m, _ := drive(t, 80, 30)
	for _, r := range "hi " {
		m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	m.Update(tea.PasteMsg{Content: bigPaste(20)})
	m.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	if got := m.ta.Value(); got != "hi " {
		t.Fatalf("input = %q, want placeholder removed", got)
	}
	m.Update(tea.KeyPressMsg{Code: tea.KeyBackspace})
	if got := m.ta.Value(); got != "hi" {
		t.Fatalf("input = %q, want one char removed", got)
	}
}

func TestInputGrowsThenScrolls(t *testing.T) {
	for _, size := range [][2]int{{80, 40}, {60, 20}} {
		w, h := size[0], size[1]
		m, _ := drive(t, w, h)
		if m.ta.Height() != 1 {
			t.Fatalf("empty input height = %d", m.ta.Height())
		}
		for range 4 {
			for _, r := range "some words" {
				m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
			}
			m.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift})
		}
		if m.ta.Height() < 4 {
			t.Fatalf("%dx%d: input height = %d after 5 lines, want it to grow", w, h, m.ta.Height())
		}
		checkFits(t, "grown input", frame(m), w, h)

		// Typing a lot: the box stops growing and the frame still fits.
		for range 30 {
			m.Update(tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModShift})
			for _, r := range strings.Repeat("long text ", 12) {
				m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
			}
		}
		if got, limit := m.ta.Height(), inputHeight(h); got != limit {
			t.Fatalf("%dx%d: input height = %d, want capped at %d", w, h, got, limit)
		}
		if n := strings.Count(m.ta.Value(), "\n"); n < 30 {
			t.Fatalf("typing was cut off at %d lines", n)
		}
		checkFits(t, "capped input", frame(m), w, h)

		// Sending shrinks it back.
		m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
		if m.ta.Height() != 1 {
			t.Fatalf("input height after send = %d", m.ta.Height())
		}
		checkFits(t, "after send", frame(m), w, h)
	}
}
