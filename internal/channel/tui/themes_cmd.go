package tui

import (
	"image/color"
	"strings"

	"charm.land/lipgloss/v2"

	tea "charm.land/bubbletea/v2"
)

// cmdTheme opens the theme picker (with live preview), or switches directly
// with /theme <name>.
func cmdTheme(m *model, args string) tea.Cmd {
	if args != "" {
		setting := strings.ToLower(strings.TrimSpace(args))
		if setting != autoTheme {
			t, ok := findTheme(setting)
			if !ok {
				m.note(toneErr, "Unknown theme "+args+". Type /theme to choose from the list.")
				return nil
			}
			setting = t.ID
		}
		m.chooseTheme(setting)
		return nil
	}

	saved := m.themeSetting
	light, _ := findTheme("chewe-light")
	dot := func(c color.Color) string { return lipgloss.NewStyle().Foreground(c).Render("●") }
	autoSwatch := dot(themes[0].Accent) + dot(themes[0].Accent2) + dot(themes[0].Input) +
		dot(light.Accent) + dot(light.Accent2) + dot(light.Input)
	items := []pickItem{{title: "Auto", value: autoTheme, swatch: autoSwatch, detail: "follow the terminal: Chewe on dark, Chewe Light on light"}}
	for _, t := range themes {
		detail := "dark"
		if !t.Dark {
			detail = "light"
		}
		if t.Bg == nil {
			detail += " · uses your terminal background"
		}
		items = append(items, pickItem{title: t.Name, value: t.ID, swatch: themePreview(t), detail: detail})
	}
	for i := range items {
		if items[i].value == normTheme(saved) {
			items[i].badge = "current"
		}
	}
	pk := newPicker("Theme", "Move to preview, enter to keep it, esc to go back.", nil, func(m *model, it pickItem) tea.Cmd {
		m.dlg = nil
		m.chooseTheme(it.value)
		return nil
	})
	pk.initialPick = normTheme(saved)
	pk.setItems(items)
	pk.onMove = func(m *model, it pickItem) { m.previewTheme(it.value) }
	pk.onCancel = func(m *model) { m.previewTheme(saved) }
	m.dlg = pk
	return nil
}

func normTheme(setting string) string {
	if t, ok := findTheme(setting); ok {
		return t.ID
	}
	return autoTheme
}

// previewTheme shows a theme without saving it.
func (m *model) previewTheme(setting string) {
	m.useTheme(resolveTheme(setting, m.darkTerm))
}

// chooseTheme switches to a theme and saves it for next time.
func (m *model) chooseTheme(setting string) {
	m.themeSetting = setting
	t := resolveTheme(setting, m.darkTerm)
	m.useTheme(t)
	name := t.Name
	if setting == autoTheme {
		name = "Auto (" + t.Name + " for this terminal)"
	}
	if m.ctl != nil {
		if err := m.ctl.SetTheme(setting); err != nil {
			m.note(toneErr, "Theme is "+name+" for now, but it couldn't be saved: "+err.Error())
			return
		}
	}
	m.note(toneOK, "Theme: "+name+".")
}
