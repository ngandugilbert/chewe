package tui

import (
	"fmt"
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"
)

// Palette: a deep violet → teal gradient with warm accents, chosen to read
// well on dark terminals and still be legible on light ones.
var (
	colViolet = lipgloss.Color("#8B5CF6")
	colIndigo = lipgloss.Color("#6366F1")
	colTeal   = lipgloss.Color("#14B8A6")
	colPink   = lipgloss.Color("#F472B6")
	colAmber  = lipgloss.Color("#F59E0B")
	colGreen  = lipgloss.Color("#22C55E")
	colRed    = lipgloss.Color("#EF4444")
	colText   = lipgloss.Color("#E5E7EB")
	colMuted  = lipgloss.Color("#9CA3AF")
	colFaint  = lipgloss.Color("#6B7280")
	colBorder = lipgloss.Color("#4B5563")
)

var (
	styleUserLabel  = lipgloss.NewStyle().Foreground(colPink).Bold(true)
	styleAgentLabel = lipgloss.NewStyle().Foreground(colTeal).Bold(true)
	styleUserBody   = lipgloss.NewStyle().Foreground(colText).
			Border(lipgloss.ThickBorder(), false, false, false, true).
			BorderForeground(colPink).PaddingLeft(1)
	styleLive = lipgloss.NewStyle().Foreground(colText).PaddingLeft(2)
	styleSys  = lipgloss.NewStyle().Foreground(colMuted).
			Border(lipgloss.NormalBorder(), false, false, false, true).
			BorderForeground(colFaint).PaddingLeft(1)
	styleToolRun  = lipgloss.NewStyle().Foreground(colAmber)
	styleToolOK   = lipgloss.NewStyle().Foreground(colGreen)
	styleToolFail = lipgloss.NewStyle().Foreground(colRed)
	styleMuted    = lipgloss.NewStyle().Foreground(colMuted)
	styleFaint    = lipgloss.NewStyle().Foreground(colFaint)
	styleThinking = lipgloss.NewStyle().Foreground(colFaint).Italic(true)
	styleStatus   = lipgloss.NewStyle().Foreground(colViolet).Bold(true)
	styleKey      = lipgloss.NewStyle().Foreground(colText).Bold(true)
	styleError    = lipgloss.NewStyle().Foreground(colRed)
	styleInputBox = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(colIndigo).Padding(0, 1)
	styleInputDim = styleInputBox.BorderForeground(colBorder)
)

// banner is "CHEWE" in a block font.
var banner = []string{
	` ██████╗██╗  ██╗███████╗██╗    ██╗███████╗`,
	`██╔════╝██║  ██║██╔════╝██║    ██║██╔════╝`,
	`██║     ███████║█████╗  ██║ █╗ ██║█████╗  `,
	`██║     ██╔══██║██╔══╝  ██║███╗██║██╔══╝  `,
	`╚██████╗██║  ██║███████╗╚███╔███╔╝███████╗`,
	` ╚═════╝╚═╝  ╚═╝╚══════╝ ╚══╝╚══╝ ╚══════╝`,
}

// renderBanner draws the banner with a horizontal violet→teal gradient, plus
// a tagline and session facts. Narrow terminals get a compact wordmark.
func renderBanner(info Info, model string, width int) string {
	var b strings.Builder
	bannerWidth := lipgloss.Width(banner[0])
	if width >= bannerWidth+4 {
		for _, line := range banner {
			fmt.Fprintf(&b, "  %s\n", gradient(line, colViolet, colTeal))
		}
	} else {
		fmt.Fprintf(&b, "  %s\n", gradient("◆ CHEWE", colViolet, colTeal))
	}
	b.WriteString("\n")
	tagline := lipgloss.NewStyle().Foreground(colText).Bold(true).Render("  your personal assistant")
	fmt.Fprintf(&b, "%s%s\n\n", tagline, styleFaint.Render("  ·  v"+info.Version))

	facts := []struct{ k, v string }{
		{"model", model},
		{"memory", info.Memory},
		{"workspace", info.Workspace},
	}
	for _, f := range facts {
		if f.v == "" {
			continue
		}
		fmt.Fprintf(&b, "  %s%s\n", styleFaint.Render(padRight(f.k, 10)), styleMuted.Render(f.v))
	}
	fmt.Fprintf(&b, "\n  %s%s%s\n", styleFaint.Render("Ask anything. Type "), styleKey.Render("/"), styleFaint.Render(" for commands."))
	return b.String()
}

// gradient colours each rune of s along a linear gradient from a to b.
func gradient(s string, a, b color.Color) string {
	runes := []rune(s)
	n := len(runes)
	if n == 0 {
		return ""
	}
	var out strings.Builder
	for i, r := range runes {
		if r == ' ' {
			out.WriteRune(r)
			continue
		}
		t := 0.0
		if n > 1 {
			t = float64(i) / float64(n-1)
		}
		out.WriteString(lipgloss.NewStyle().Foreground(lerp(a, b, t)).Render(string(r)))
	}
	return out.String()
}

func lerp(a, b color.Color, t float64) color.Color {
	ar, ag, ab, _ := a.RGBA()
	br, bg, bb, _ := b.RGBA()
	mix := func(x, y uint32) uint8 {
		return uint8((float64(x>>8)*(1-t) + float64(y>>8)*t) + 0.5)
	}
	return color.RGBA{R: mix(ar, br), G: mix(ag, bg), B: mix(ab, bb), A: 255}
}

func padRight(s string, n int) string {
	if len(s) >= n {
		return s
	}
	return s + strings.Repeat(" ", n-len(s))
}
