package tui

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;:?]*[a-zA-Z]|\x1b\][^\x07]*\x07`)

func frame(m *model) string { return m.View().Content }

func drive(t *testing.T, w, h int) (*model, *[]string) {
	t.Helper()
	var sent []string
	m := newModel(context.Background(), Info{Name: "Chewe", Version: "0.1.0", Model: "smart → nvidia/nemotron", Memory: "3 memories", Workspace: `C:\Users\me\.chewe\workspace`}, nil,
		func(s string, _ []string, _ bool) { sent = append(sent, s) })
	m.Update(tea.WindowSizeMsg{Width: w, Height: h})
	return m, &sent
}

func type_(m *model, s string) tea.Cmd {
	for _, r := range s {
		m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	_, cmd := m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
	return cmd
}

func checkFits(t *testing.T, label, f string, w, h int) {
	t.Helper()
	lines := strings.Split(f, "\n")
	if len(lines) != h {
		t.Errorf("%s: frame has %d lines, want %d", label, len(lines), h)
	}
	for i, l := range lines {
		if lw := lipgloss.Width(l); lw > w {
			t.Errorf("%s: line %d is %d cells wide (max %d): %q", label, i, lw, w, ansiRe.ReplaceAllString(l, ""))
		}
	}
}

func TestConversationFlowAndLayout(t *testing.T) {
	for _, size := range [][2]int{{100, 34}, {60, 24}} {
		w, h := size[0], size[1]
		m, sent := drive(t, w, h)
		checkFits(t, "banner", frame(m), w, h)
		if !strings.Contains(ansiRe.ReplaceAllString(frame(m), ""), "your personal assistant") {
			t.Fatal("banner missing")
		}

		if cmd := type_(m, "find the weather"); cmd != nil {
			cmd() // runs submit
		}
		if len(*sent) != 1 || (*sent)[0] != "find the weather" || m.pending != 1 {
			t.Fatalf("submit: sent=%v pending=%d", *sent, m.pending)
		}
		m.Update(thinkingMsg("The user wants weather. I should fetch a forecast site."))
		if !strings.Contains(ansiRe.ReplaceAllString(m.statusLine(), ""), "thinking") {
			t.Error("status should show thinking")
		}
		m.Update(deltaMsg("Let me look that up."))
		m.Update(toolStartMsg("web_fetch"))
		m.Update(toolEndMsg{name: "web_fetch"})
		m.Update(toolStartMsg("memory_save"))
		m.Update(toolEndMsg{name: "memory_save", err: errors.New("disk full")})
		m.Update(deltaMsg("It's **sunny**, 28°C.\n\n- light wind\n- no rain"))
		m.Update(replyMsg("It's **sunny**, 28°C.\n\n- light wind\n- no rain"))
		m.Update(doneMsg{})
		f := frame(m)
		checkFits(t, "after reply", f, w, h)
		plain := ansiRe.ReplaceAllString(f, "")
		for _, want := range []string{"find the weather", "✓ web_fetch", "✗ memory_save", "sunny"} {
			if !strings.Contains(plain, want) {
				t.Errorf("%dx%d: frame missing %q", w, h, want)
			}
		}
		if strings.Contains(plain, "**sunny**") {
			t.Error("markdown was not rendered")
		}
		if m.pending != 0 {
			t.Errorf("pending=%d after done", m.pending)
		}
		if w == 100 {
			os.WriteFile(os.Getenv("TUI_FRAME_OUT"), []byte(plain), 0o644)
		}
	}
}

func TestCommandRepliesAreSystemNotes(t *testing.T) {
	m, _ := drive(t, 80, 24)
	type_(m, "/status")
	m.Update(replyMsg("Model: smart\nMemories: 3"))
	m.Update(doneMsg{})
	if last := m.entries[len(m.entries)-1]; last.kind != kindSystem {
		t.Fatalf("command reply rendered as %v", last.kind)
	}
}

func TestResizeAndClear(t *testing.T) {
	m, _ := drive(t, 120, 40)
	type_(m, "hello")
	m.Update(replyMsg("hi there"))
	m.Update(doneMsg{})
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 16})
	checkFits(t, "narrow", frame(m), 40, 16)
	m.Update(tea.KeyPressMsg{Code: 'l', Mod: tea.ModCtrl})
	if len(m.entries) != 0 {
		t.Fatal("ctrl+l should clear the transcript")
	}
}
