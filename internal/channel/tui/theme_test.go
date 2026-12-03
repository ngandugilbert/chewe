package tui

import (
	"context"
	"image/color"
	"math"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/glamour/v2"
)

func luminance(c color.Color) float64 {
	r, g, b, _ := c.RGBA()
	ch := func(v uint32) float64 {
		x := float64(v>>8) / 255
		if x <= 0.03928 {
			return x / 12.92
		}
		return math.Pow((x+0.055)/1.055, 2.4)
	}
	return 0.2126*ch(r) + 0.7152*ch(g) + 0.0722*ch(b)
}

func contrast(a, b color.Color) float64 {
	la, lb := luminance(a), luminance(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

// Every theme must stay readable: body text, secondary text and your own
// messages against the background they appear on.
func TestThemesAreReadable(t *testing.T) {
	seen := map[string]bool{}
	for _, th := range themes {
		if seen[th.ID] {
			t.Fatalf("duplicate theme id %s", th.ID)
		}
		seen[th.ID] = true
		bg := th.Bg
		if bg == nil {
			bg = hex("#1E1E1E") // a typical dark terminal
			if !th.Dark {
				bg = hex("#FFFFFF")
			}
		}
		checks := []struct {
			what   string
			fg, bg color.Color
			min    float64
		}{
			{"text", th.Text, bg, 7},
			{"muted", th.Muted, bg, 4.5},
			{"faint", th.Faint, bg, 2.5},
			{"accent", th.Accent, bg, 3},
			{"error", th.Err, bg, 3},
			{"your messages", th.Text, th.UserBg, 7},
			{"chips", th.Text, th.ChipBg, 4.5},
		}
		if th.Dark != (luminance(bg) < 0.2) {
			t.Errorf("%s: Dark=%v doesn't match its background", th.ID, th.Dark)
		}
		for _, c := range checks {
			if got := contrast(c.fg, c.bg); got < c.min {
				t.Errorf("%s: %s contrast %.2f < %.1f", th.ID, c.what, got, c.min)
			}
		}
	}
}

func TestEveryThemeRenders(t *testing.T) {
	defer applyTheme(themes[0])
	for _, th := range themes {
		m, _ := attachModel(t)
		m.useTheme(th)
		m.entries = append(m.entries,
			entry{kind: kindUser, text: "hello"},
			entry{kind: kindAgent, text: "# Title\n\nSome **bold**, a [link](https://x.y) and `code`.\n\n```go\nfunc main() {}\n```"},
			entry{kind: kindSystem, text: "note", tone: toneOK})
		m.refresh()
		checkFits(t, th.ID, frame(m), 90, 30)
		if !strings.Contains(plainFrame(m), "Title") {
			t.Fatalf("%s: markdown missing", th.ID)
		}
		v := m.View()
		if v.BackgroundColor != th.Bg {
			t.Fatalf("%s: terminal background not set", th.ID)
		}
		if _, err := glamour.NewTermRenderer(glamour.WithStyles(markdownStyle(th))); err != nil {
			t.Fatalf("%s: %v", th.ID, err)
		}
	}
}

func TestThemePickerPreviewsAndReverts(t *testing.T) {
	defer applyTheme(themes[0])
	ctl := &fakeControl{connected: map[string]bool{"nvidia": true}, model: "nvidia/x", channels: map[string]map[string]string{}}
	m := newModel(context.Background(), Info{Name: "Chewe", Theme: "chewe"}, ctl, func(string, []string, bool) {})
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 30})

	press(m, "/theme")
	press(m, "enter")
	if _, ok := m.dlg.(*picker); !ok {
		t.Fatalf("no picker: %T", m.dlg)
	}
	checkFits(t, "theme picker", frame(m), 90, 30)
	press(m, "down") // previews the next theme without saving
	if theme.ID == "chewe" || ctl.theme != "" {
		t.Fatalf("preview: active=%s saved=%q", theme.ID, ctl.theme)
	}
	press(m, "esc") // back to what it was
	if theme.ID != "chewe" || ctl.theme != "" {
		t.Fatalf("revert: active=%s saved=%q", theme.ID, ctl.theme)
	}

	press(m, "/theme")
	press(m, "enter")
	press(m, "nord")
	press(m, "enter")
	if theme.ID != "nord" || ctl.theme != "nord" || m.dlg != nil {
		t.Fatalf("pick: active=%s saved=%q dlg=%T", theme.ID, ctl.theme, m.dlg)
	}

	press(m, "/theme dracula")
	press(m, "enter")
	if theme.ID != "dracula" || ctl.theme != "dracula" {
		t.Fatalf("direct: active=%s saved=%q", theme.ID, ctl.theme)
	}
}

func TestAutoThemeFollowsTerminal(t *testing.T) {
	defer applyTheme(themes[0])
	m := newModel(context.Background(), Info{Name: "Chewe", Theme: "auto"}, nil, func(string, []string, bool) {})
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 30})
	m.Update(tea.BackgroundColorMsg{Color: color.White})
	if theme.ID != "chewe-light" {
		t.Fatalf("light terminal got %s", theme.ID)
	}
	m.Update(tea.BackgroundColorMsg{Color: color.Black})
	if theme.ID != "chewe" {
		t.Fatalf("dark terminal got %s", theme.ID)
	}
	// A chosen theme ignores the terminal.
	m2 := newModel(context.Background(), Info{Name: "Chewe", Theme: "gruvbox"}, nil, func(string, []string, bool) {})
	m2.Update(tea.BackgroundColorMsg{Color: color.White})
	if theme.ID != "gruvbox" {
		t.Fatalf("fixed theme got %s", theme.ID)
	}
}
