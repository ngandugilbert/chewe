package tui

import (
	"fmt"
	"image/color"
	"strings"

	"charm.land/glamour/v2/ansi"
	"charm.land/glamour/v2/styles"
	"charm.land/lipgloss/v2"
)

// Theme is a complete colour scheme for the interface: chrome, transcript,
// dialogs, the banner gradient and rendered markdown.
type Theme struct {
	ID, Name string
	Dark     bool

	// Bg and Fg repaint the terminal itself while the app runs (restored on
	// exit). Nil keeps the terminal's own colours.
	Bg, Fg color.Color

	Accent  color.Color // titles, selection, spinner; banner gradient start
	Accent2 color.Color // banner gradient end, links
	Input   color.Color // input box border
	Warn    color.Color // running tools, queue
	OK      color.Color
	Err     color.Color
	Text    color.Color
	Muted   color.Color
	Faint   color.Color
	Border  color.Color // dialog boxes
	UserBg  color.Color // your messages
	ChipBg  color.Color // attachment chips, inline code

	markdown string // glamour base style: dark, light, dracula, tokyo-night
}

func hex(s string) color.Color { return lipgloss.Color(s) }

// autoTheme follows the terminal: chewe on dark backgrounds, chewe-light on light ones.
const autoTheme = "auto"

// themes are the built-in schemes, in the order the picker shows them.
var themes = []Theme{
	{
		ID: "chewe", Name: "Chewe", Dark: true, markdown: styles.DarkStyle,
		Accent: hex("#8B5CF6"), Accent2: hex("#14B8A6"), Input: hex("#6366F1"),
		Warn: hex("#F59E0B"), OK: hex("#22C55E"), Err: hex("#EF4444"),
		Text: hex("#E5E7EB"), Muted: hex("#9CA3AF"), Faint: hex("#6B7280"),
		Border: hex("#4B5563"), UserBg: hex("#2D2A4A"), ChipBg: hex("#374151"),
	},
	{
		ID: "chewe-light", Name: "Chewe Light", markdown: styles.LightStyle,
		Accent: hex("#7C3AED"), Accent2: hex("#0D9488"), Input: hex("#4F46E5"),
		Warn: hex("#B45309"), OK: hex("#15803D"), Err: hex("#DC2626"),
		Text: hex("#1F2937"), Muted: hex("#4B5563"), Faint: hex("#6B7280"),
		Border: hex("#C4C8D0"), UserBg: hex("#EDE9FE"), ChipBg: hex("#E5E7EB"),
	},
	{
		ID: "midnight", Name: "Midnight", Dark: true, markdown: styles.DarkStyle,
		Bg: hex("#0B1020"), Fg: hex("#DCE3F2"),
		Accent: hex("#60A5FA"), Accent2: hex("#F472B6"), Input: hex("#3B82F6"),
		Warn: hex("#FBBF24"), OK: hex("#34D399"), Err: hex("#F87171"),
		Text: hex("#DCE3F2"), Muted: hex("#94A3B8"), Faint: hex("#5B6785"),
		Border: hex("#2A3552"), UserBg: hex("#17213D"), ChipBg: hex("#1E2A47"),
	},
	{
		ID: "dracula", Name: "Dracula", Dark: true, markdown: styles.DraculaStyle,
		Bg: hex("#282A36"), Fg: hex("#F8F8F2"),
		Accent: hex("#BD93F9"), Accent2: hex("#FF79C6"), Input: hex("#6272A4"),
		Warn: hex("#FFB86C"), OK: hex("#50FA7B"), Err: hex("#FF5555"),
		Text: hex("#F8F8F2"), Muted: hex("#BFC3D6"), Faint: hex("#6272A4"),
		Border: hex("#44475A"), UserBg: hex("#44475A"), ChipBg: hex("#363948"),
	},
	{
		ID: "nord", Name: "Nord", Dark: true, markdown: styles.DarkStyle,
		Bg: hex("#2E3440"), Fg: hex("#ECEFF4"),
		Accent: hex("#88C0D0"), Accent2: hex("#B48EAD"), Input: hex("#5E81AC"),
		Warn: hex("#EBCB8B"), OK: hex("#A3BE8C"), Err: hex("#BF616A"),
		Text: hex("#ECEFF4"), Muted: hex("#D8DEE9"), Faint: hex("#7B88A1"),
		Border: hex("#4C566A"), UserBg: hex("#3B4252"), ChipBg: hex("#434C5E"),
	},
	{
		ID: "gruvbox", Name: "Gruvbox", Dark: true, markdown: styles.DarkStyle,
		Bg: hex("#282828"), Fg: hex("#EBDBB2"),
		Accent: hex("#FE8019"), Accent2: hex("#FABD2F"), Input: hex("#83A598"),
		Warn: hex("#FABD2F"), OK: hex("#B8BB26"), Err: hex("#FB4934"),
		Text: hex("#EBDBB2"), Muted: hex("#BDAE93"), Faint: hex("#928374"),
		Border: hex("#665C54"), UserBg: hex("#3C3836"), ChipBg: hex("#504945"),
	},
	{
		ID: "tokyo-night", Name: "Tokyo Night", Dark: true, markdown: styles.TokyoNightStyle,
		Bg: hex("#1A1B26"), Fg: hex("#C0CAF5"),
		Accent: hex("#7AA2F7"), Accent2: hex("#BB9AF7"), Input: hex("#7DCFFF"),
		Warn: hex("#E0AF68"), OK: hex("#9ECE6A"), Err: hex("#F7768E"),
		Text: hex("#C0CAF5"), Muted: hex("#A9B1D6"), Faint: hex("#565F89"),
		Border: hex("#3B4261"), UserBg: hex("#292E42"), ChipBg: hex("#2F334D"),
	},
	{
		ID: "catppuccin", Name: "Catppuccin Mocha", Dark: true, markdown: styles.DarkStyle,
		Bg: hex("#1E1E2E"), Fg: hex("#CDD6F4"),
		Accent: hex("#CBA6F7"), Accent2: hex("#89DCEB"), Input: hex("#89B4FA"),
		Warn: hex("#F9E2AF"), OK: hex("#A6E3A1"), Err: hex("#F38BA8"),
		Text: hex("#CDD6F4"), Muted: hex("#A6ADC8"), Faint: hex("#6C7086"),
		Border: hex("#45475A"), UserBg: hex("#313244"), ChipBg: hex("#45475A"),
	},
	{
		ID: "rose-pine", Name: "Rosé Pine", Dark: true, markdown: styles.DarkStyle,
		Bg: hex("#191724"), Fg: hex("#E0DEF4"),
		Accent: hex("#C4A7E7"), Accent2: hex("#EBBCBA"), Input: hex("#31748F"),
		Warn: hex("#F6C177"), OK: hex("#9CCFD8"), Err: hex("#EB6F92"),
		Text: hex("#E0DEF4"), Muted: hex("#908CAA"), Faint: hex("#6E6A86"),
		Border: hex("#403D52"), UserBg: hex("#26233A"), ChipBg: hex("#393552"),
	},
	{
		ID: "solarized-light", Name: "Solarized Light", markdown: styles.LightStyle,
		Bg: hex("#FDF6E3"), Fg: hex("#586E75"),
		Accent: hex("#6C71C4"), Accent2: hex("#2AA198"), Input: hex("#268BD2"),
		Warn: hex("#B58900"), OK: hex("#859900"), Err: hex("#DC322F"),
		Text: hex("#073642"), Muted: hex("#586E75"), Faint: hex("#839496"),
		Border: hex("#C9C2AE"), UserBg: hex("#EEE8D5"), ChipBg: hex("#EEE8D5"),
	},
	{
		ID: "paper", Name: "Paper", markdown: styles.LightStyle,
		Bg: hex("#FAFAF7"), Fg: hex("#24292F"),
		Accent: hex("#CF222E"), Accent2: hex("#0969DA"), Input: hex("#57606A"),
		Warn: hex("#9A6700"), OK: hex("#1A7F37"), Err: hex("#CF222E"),
		Text: hex("#24292F"), Muted: hex("#57606A"), Faint: hex("#8C959F"),
		Border: hex("#D0D7DE"), UserBg: hex("#EEF1F4"), ChipBg: hex("#EAEEF2"),
	},
	{
		ID: "mono", Name: "Monochrome", Dark: true, markdown: styles.DarkStyle,
		Accent: hex("#FFFFFF"), Accent2: hex("#9E9E9E"), Input: hex("#808080"),
		Warn: hex("#D4D4D4"), OK: hex("#D4D4D4"), Err: hex("#FFFFFF"),
		Text: hex("#E5E5E5"), Muted: hex("#A3A3A3"), Faint: hex("#737373"),
		Border: hex("#525252"), UserBg: hex("#262626"), ChipBg: hex("#303030"),
	},
}

// findTheme looks a theme up by id or name (case-insensitive).
func findTheme(id string) (Theme, bool) {
	id = strings.ToLower(strings.TrimSpace(id))
	for _, t := range themes {
		if t.ID == id || strings.ToLower(t.Name) == id {
			return t, true
		}
	}
	return Theme{}, false
}

// resolveTheme turns a setting ("auto", an id, or "") into a theme, given
// whether the terminal background is dark.
func resolveTheme(setting string, darkTerminal bool) Theme {
	if t, ok := findTheme(setting); ok {
		return t
	}
	if darkTerminal {
		return themes[0]
	}
	t, _ := findTheme("chewe-light")
	return t
}

// The active palette and styles. They are package state because a terminal
// runs one interface at a time; applyTheme swaps them all at once.
var (
	theme Theme

	colAccent, colAccent2, colInput color.Color
	colWarn, colOK, colErr          color.Color
	colText, colMuted, colFaint     color.Color
	colBorder, colUserBg, colChipBg color.Color

	styleUserBody, styleLive, styleSys       lipgloss.Style
	styleToolRun, styleToolOK, styleToolFail lipgloss.Style
	styleMuted, styleFaint, styleThinking    lipgloss.Style
	styleStatus, styleKey, styleError        lipgloss.Style
	styleQueue, styleInputBox, styleChip     lipgloss.Style
)

func init() { applyTheme(themes[0]) }

// applyTheme makes t the active theme for everything rendered from now on.
func applyTheme(t Theme) {
	theme = t
	colAccent, colAccent2, colInput = t.Accent, t.Accent2, t.Input
	colWarn, colOK, colErr = t.Warn, t.OK, t.Err
	colText, colMuted, colFaint = t.Text, t.Muted, t.Faint
	colBorder, colUserBg, colChipBg = t.Border, t.UserBg, t.ChipBg

	styleUserBody = lipgloss.NewStyle().Foreground(colText).Background(colUserBg).Padding(1, 1)
	styleLive = lipgloss.NewStyle().Foreground(colText).PaddingLeft(2)
	styleSys = lipgloss.NewStyle().Foreground(colMuted).
		Border(lipgloss.NormalBorder(), false, false, false, true).
		BorderForeground(colFaint).PaddingLeft(1)
	styleToolRun = lipgloss.NewStyle().Foreground(colWarn)
	styleToolOK = lipgloss.NewStyle().Foreground(colOK)
	styleToolFail = lipgloss.NewStyle().Foreground(colErr)
	styleMuted = lipgloss.NewStyle().Foreground(colMuted)
	styleFaint = lipgloss.NewStyle().Foreground(colFaint)
	styleThinking = lipgloss.NewStyle().Foreground(colFaint).Italic(true)
	styleStatus = lipgloss.NewStyle().Foreground(colAccent).Bold(true)
	styleKey = lipgloss.NewStyle().Foreground(colText).Bold(true)
	styleError = lipgloss.NewStyle().Foreground(colErr)
	styleQueue = lipgloss.NewStyle().Foreground(colWarn).Bold(true)
	styleInputBox = lipgloss.NewStyle().Border(lipgloss.NormalBorder(), true, false, true, false).BorderForeground(colInput).Padding(0, 1)
	styleChip = lipgloss.NewStyle().Foreground(colText).Background(colChipBg).Padding(0, 1)
}

// markdownStyle is the theme's base markdown style recoloured to match:
// headings, links, inline code, quotes and rules use the palette, while
// code blocks keep the base style's syntax highlighting.
func markdownStyle(t Theme) ansi.StyleConfig {
	base := styles.DarkStyleConfig
	if s, ok := styles.DefaultStyles[t.markdown]; ok {
		base = *s
	}
	c := func(col color.Color) *string { s := hexOf(col); return &s }
	yes := true

	base.Document.Color = c(t.Text)
	base.Document.BackgroundColor = nil
	base.Heading.Color = c(t.Accent)
	base.H1.Color = c(t.Bg0())
	base.H1.BackgroundColor = c(t.Accent)
	base.H1.Bold = &yes
	base.Link.Color = c(t.Accent2)
	base.LinkText.Color = c(t.Accent2)
	base.LinkText.Bold = &yes
	base.Code.Color = c(t.Warn)
	base.Code.BackgroundColor = c(t.ChipBg)
	base.BlockQuote.Color = c(t.Muted)
	base.HorizontalRule.Color = c(t.Faint)
	base.Item.Color = c(t.Text)
	base.Enumeration.Color = c(t.Accent)
	base.Strong.Color = c(t.Text)
	base.Emph.Color = c(t.Text)
	base.Table.Color = c(t.Text)
	return base
}

// Bg0 is the colour text on an accent background uses: the theme background,
// or black/white when the theme keeps the terminal's own.
func (t Theme) Bg0() color.Color {
	if t.Bg != nil {
		return t.Bg
	}
	if t.Dark {
		return hex("#111111")
	}
	return hex("#FFFFFF")
}

func hexOf(c color.Color) string {
	r, g, b, _ := c.RGBA()
	return fmt.Sprintf("#%02X%02X%02X", r>>8, g>>8, b>>8)
}

// themePreview is a one-line swatch of a theme for the picker.
func themePreview(t Theme) string {
	sw := func(c color.Color) string { return lipgloss.NewStyle().Foreground(c).Render("●") }
	return sw(t.Accent) + sw(t.Accent2) + sw(t.Input) + sw(t.OK) + sw(t.Warn) + sw(t.Err)
}

// banner is "CHEWE" in a block font.
var banner = []string{
	` ██████╗██╗  ██╗███████╗██╗    ██╗███████╗`,
	`██╔════╝██║  ██║██╔════╝██║    ██║██╔════╝`,
	`██║     ███████║█████╗  ██║ █╗ ██║█████╗  `,
	`██║     ██╔══██║██╔══╝  ██║███╗██║██╔══╝  `,
	`╚██████╗██║  ██║███████╗╚███╔███╔╝███████╗`,
	` ╚═════╝╚═╝  ╚═╝╚══════╝ ╚══╝╚══╝ ╚══════╝`,
}

// renderBanner draws the banner with a horizontal gradient in the theme's
// accents, plus a tagline and session facts. Narrow terminals get a compact
// wordmark.
func renderBanner(info Info, model string, width int) string {
	var b strings.Builder
	bannerWidth := lipgloss.Width(banner[0])
	if width >= bannerWidth+4 {
		for _, line := range banner {
			fmt.Fprintf(&b, "  %s\n", gradient(line, colAccent, colAccent2))
		}
	} else {
		fmt.Fprintf(&b, "  %s\n", gradient("◆ CHEWE", colAccent, colAccent2))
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
