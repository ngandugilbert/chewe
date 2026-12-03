package tui

import (
	"sort"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// A dialog takes over the input area: pickers (searchable lists) and forms.
type dialog interface {
	// update handles a message; close reports the dialog is finished.
	update(m *model, msg tea.Msg) (cmd tea.Cmd, close bool)
	// view renders the dialog body into w×h cells (inside the frame).
	view(m *model, w, h int) string
	// hints for the footer.
	hints() [][2]string
}

// opDoneMsg completes a long-running action started by a dialog.
type opDoneMsg struct {
	err  error
	then func(m *model) tea.Cmd // runs after the dialog closes on success
}

// callMsg runs fn on the UI loop when background work finishes, whatever
// dialog is open.
type callMsg struct {
	fn func(m *model) tea.Cmd
}

// itemsMsg delivers a picker's asynchronously loaded items.
type itemsMsg struct {
	items []pickItem
	err   error
}

func newInput(placeholder string, secret bool) textinput.Model {
	ti := textinput.New()
	ti.Prompt = ""
	ti.Placeholder = placeholder
	ti.CharLimit = 0
	if secret {
		ti.EchoMode = textinput.EchoPassword
		ti.EchoCharacter = '•'
	}
	st := textinput.DefaultStyles(true)
	st.Focused.Text = lipgloss.NewStyle().Foreground(colText)
	st.Focused.Placeholder = styleFaint
	st.Blurred.Text = styleMuted
	st.Blurred.Placeholder = styleFaint
	ti.SetStyles(st)
	return ti
}

// ---- picker ----

type pickItem struct {
	title  string
	detail string
	badge  string // short status, e.g. "connected"
	swatch string // pre-rendered colour sample shown before the title
	value  string
	search string // lower-cased text matched by the filter
}

type picker struct {
	title, hint string
	items       []pickItem
	filter      textinput.Model
	shown       []int // indexes into items after filtering
	sel, top    int
	loading     string // non-empty while items load
	err         string
	busy        string // non-empty while the chosen action runs
	// custom lets enter accept typed text that matches nothing.
	custom      func(text string) (pickItem, bool)
	onPick      func(m *model, it pickItem) tea.Cmd
	emptyText   string
	initialPick string // value to preselect once loaded
	// onMove runs when the highlighted item changes (live previews);
	// onCancel when the picker is dismissed with esc.
	onMove   func(m *model, it pickItem)
	onCancel func(m *model)
}

// current is the highlighted item, if any.
func (p *picker) current() (pickItem, bool) {
	if p.sel < 0 || p.sel >= len(p.shown) {
		return pickItem{}, false
	}
	return p.items[p.shown[p.sel]], true
}

func newPicker(title, hint string, items []pickItem, onPick func(*model, pickItem) tea.Cmd) *picker {
	p := &picker{title: title, hint: hint, filter: newInput("type to search", false), onPick: onPick}
	p.filter.Focus()
	p.setItems(items)
	return p
}

func (p *picker) setItems(items []pickItem) {
	for i := range items {
		items[i].search = strings.ToLower(items[i].title + " " + items[i].detail + " " + items[i].value)
	}
	p.items = items
	p.refilter()
	if p.initialPick != "" {
		for i, idx := range p.shown {
			if p.items[idx].value == p.initialPick {
				p.sel = i
			}
		}
	}
}

// refilter keeps items containing every typed word, best matches first.
func (p *picker) refilter() {
	q := strings.ToLower(strings.TrimSpace(p.filter.Value()))
	terms := strings.Fields(q)
	type scored struct{ idx, score int }
	var res []scored
	for i, it := range p.items {
		score := 0
		ok := true
		for _, t := range terms {
			pos := strings.Index(it.search, t)
			if pos < 0 {
				ok = false
				break
			}
			score += pos
		}
		if !ok {
			continue
		}
		if q != "" && strings.HasPrefix(strings.ToLower(it.title), q) {
			score -= 1000
		}
		res = append(res, scored{i, score})
	}
	if q != "" {
		sort.SliceStable(res, func(a, b int) bool { return res[a].score < res[b].score })
	}
	p.shown = p.shown[:0]
	for _, r := range res {
		p.shown = append(p.shown, r.idx)
	}
	p.sel, p.top = 0, 0
}

func (p *picker) update(m *model, msg tea.Msg) (tea.Cmd, bool) {
	before, _ := p.current()
	cmd, closed := p.handle(m, msg)
	if !closed && p.onMove != nil && m.dlg == p {
		if now, ok := p.current(); ok && now.value != before.value {
			p.onMove(m, now)
		}
	}
	return cmd, closed
}

func (p *picker) handle(m *model, msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case itemsMsg:
		p.loading = ""
		if msg.err != nil {
			p.err = msg.err.Error()
		}
		p.setItems(msg.items)
		return nil, false
	case opDoneMsg:
		p.busy = ""
		if msg.err != nil {
			p.err = msg.err.Error()
			return nil, false
		}
		m.dlg = nil
		if msg.then != nil {
			return msg.then(m), true
		}
		return nil, true
	case tea.KeyPressMsg:
		if p.busy != "" {
			return nil, false
		}
		switch msg.String() {
		case "esc":
			if p.onCancel != nil {
				p.onCancel(m)
			}
			return nil, true
		case "up", "ctrl+p":
			p.sel = max(0, p.sel-1)
			return nil, false
		case "down", "ctrl+n":
			p.sel = min(max(0, len(p.shown)-1), p.sel+1)
			return nil, false
		case "pgup":
			p.sel = max(0, p.sel-10)
			return nil, false
		case "pgdown":
			p.sel = min(max(0, len(p.shown)-1), p.sel+10)
			return nil, false
		case "enter":
			var it pickItem
			switch {
			case len(p.shown) > 0:
				it = p.items[p.shown[p.sel]]
			case p.custom != nil:
				var ok bool
				if it, ok = p.custom(strings.TrimSpace(p.filter.Value())); !ok {
					return nil, false
				}
			default:
				return nil, false
			}
			p.err = ""
			return p.onPick(m, it), false
		}
	}
	before := p.filter.Value()
	var cmd tea.Cmd
	p.filter, cmd = p.filter.Update(msg)
	if p.filter.Value() != before {
		p.refilter()
	}
	return cmd, false
}

func (p *picker) view(m *model, w, h int) string {
	var lines []string
	title := p.title
	if over := ansi.StringWidth(title) - w; over > 0 {
		// Keep the end: for a folder path that is the part that matters.
		title = "…" + ansi.TruncateLeft(title, over+1, "")
	}
	lines = append(lines, styleStatus.Render(title))
	if p.hint != "" {
		for l := range strings.SplitSeq(p.hint, "\n") {
			lines = append(lines, styleFaint.Render(ansi.Truncate(l, w, "…")))
		}
	}
	lines = append(lines, "")
	p.filter.SetWidth(max(10, w-4))
	lines = append(lines, styleKey.Render("⌕ ")+p.filter.View())
	lines = append(lines, styleFaint.Render(strings.Repeat("─", w)))

	footer := ""
	switch {
	case p.busy != "":
		footer = m.sp.View() + " " + styleStatus.Render(p.busy)
	case p.err != "":
		footer = styleError.Render(ansi.Truncate("✗ "+p.err, w, "…"))
	case p.loading == "" && len(p.items) > 0:
		footer = styleFaint.Render(itoa(len(p.shown)) + " of " + itoa(len(p.items)))
	}

	rows := h - len(lines) - 1
	switch {
	case p.loading != "":
		lines = append(lines, "  "+m.sp.View()+" "+styleMuted.Render(p.loading))
	case len(p.shown) == 0:
		msg := "nothing matches"
		if len(p.items) == 0 && p.emptyText != "" {
			msg = p.emptyText
		}
		if p.custom != nil && strings.TrimSpace(p.filter.Value()) != "" {
			msg += " — press enter to use “" + strings.TrimSpace(p.filter.Value()) + "”"
		}
		lines = append(lines, "  "+styleFaint.Render(ansi.Truncate(msg, w-2, "…")))
	default:
		if p.sel < p.top {
			p.top = p.sel
		}
		if rows > 0 && p.sel >= p.top+rows {
			p.top = p.sel - rows + 1
		}
		for i := p.top; i < len(p.shown) && i < p.top+rows; i++ {
			lines = append(lines, p.row(p.items[p.shown[i]], i == p.sel, w))
		}
	}
	for len(lines) < h-1 {
		lines = append(lines, "")
	}
	lines = append(lines[:h-1], footer)
	return strings.Join(lines, "\n")
}

func (p *picker) row(it pickItem, selected bool, w int) string {
	marker, title := "  ", styleMuted.Render(it.title)
	if selected {
		marker, title = styleStatus.Render("▸ "), lipgloss.NewStyle().Foreground(colText).Bold(true).Render(it.title)
	}
	badge := ""
	if it.badge != "" {
		badge = " " + styleToolOK.Render("● "+it.badge)
	}
	if it.swatch != "" {
		title = it.swatch + " " + title
	}
	line := marker + title + badge
	if it.detail != "" {
		line += styleFaint.Render("  " + it.detail)
	}
	return ansi.Truncate(line, w, "…")
}

func (p *picker) hints() [][2]string {
	return [][2]string{{"↑/↓", "move"}, {"enter", "choose"}, {"type", "search"}, {"esc", "cancel"}}
}

// ---- form ----

type form struct {
	title, help string
	fields      []Field
	inputs      []textinput.Model
	focus       int
	busy        string
	err         string
	submitText  string
	onSubmit    func(vals map[string]string) tea.Cmd // the cmd must yield opDoneMsg
}

func newForm(title, help string, fields []Field, onSubmit func(map[string]string) tea.Cmd) *form {
	f := &form{title: title, help: help, fields: fields, onSubmit: onSubmit, submitText: "checking…"}
	for _, fd := range fields {
		in := newInput(fd.Hint, fd.Secret)
		in.SetValue(fd.Default)
		f.inputs = append(f.inputs, in)
	}
	if len(f.inputs) > 0 {
		f.inputs[0].Focus()
	}
	return f
}

func (f *form) setFocus(i int) {
	f.inputs[f.focus].Blur()
	f.focus = (i + len(f.inputs)) % len(f.inputs)
	f.inputs[f.focus].Focus()
}

func (f *form) update(m *model, msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case opDoneMsg:
		f.busy = ""
		if msg.err != nil {
			f.err = msg.err.Error()
			return nil, false
		}
		m.dlg = nil
		if msg.then != nil {
			return msg.then(m), true
		}
		return nil, true
	case tea.KeyPressMsg:
		if f.busy != "" {
			return nil, false
		}
		switch msg.String() {
		case "esc":
			return nil, true
		case "tab", "down":
			f.setFocus(f.focus + 1)
			return nil, false
		case "shift+tab", "up":
			f.setFocus(f.focus - 1)
			return nil, false
		case "enter":
			// Enter moves on until every required field has a value.
			for i, fd := range f.fields {
				if !fd.Optional && strings.TrimSpace(f.inputs[i].Value()) == "" {
					if i == f.focus {
						f.err = fd.Label + " is required"
					} else {
						f.err = ""
					}
					f.setFocus(i)
					return nil, false
				}
			}
			if f.focus < len(f.inputs)-1 && strings.TrimSpace(f.inputs[f.focus+1].Value()) == "" && !f.fields[f.focus+1].Optional {
				f.setFocus(f.focus + 1)
				return nil, false
			}
			vals := map[string]string{}
			for i, fd := range f.fields {
				vals[fd.Key] = strings.TrimSpace(f.inputs[i].Value())
			}
			f.err, f.busy = "", f.submitText
			return f.onSubmit(vals), false
		}
	}
	if len(f.inputs) == 0 {
		return nil, false
	}
	var cmd tea.Cmd
	f.inputs[f.focus], cmd = f.inputs[f.focus].Update(msg)
	return cmd, false
}

func (f *form) view(m *model, w, h int) string {
	var lines []string
	lines = append(lines, styleStatus.Render(f.title), "")
	if f.help != "" {
		for l := range strings.SplitSeq(lipgloss.NewStyle().Width(w).Render(f.help), "\n") {
			lines = append(lines, styleMuted.Render(l))
		}
		lines = append(lines, "")
	}
	for i, fd := range f.fields {
		label := fd.Label
		if fd.Optional {
			label += styleFaint.Render(" (optional)")
		}
		in := f.inputs[i]
		in.SetWidth(max(10, w-6))
		box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(colBorder).Padding(0, 1).Width(w)
		if i == f.focus {
			box = box.BorderForeground(colAccent)
			label = styleKey.Render(fd.Label) + strings.TrimPrefix(label, fd.Label)
		} else {
			label = styleMuted.Render(fd.Label) + strings.TrimPrefix(label, fd.Label)
		}
		lines = append(lines, label)
		lines = append(lines, strings.Split(box.Render(in.View()), "\n")...)
	}
	lines = append(lines, "")
	switch {
	case f.busy != "":
		lines = append(lines, m.sp.View()+" "+styleStatus.Render(f.busy))
	case f.err != "":
		for l := range strings.SplitSeq(lipgloss.NewStyle().Width(w).Render("✗ "+f.err), "\n") {
			lines = append(lines, styleError.Render(l))
		}
	}
	if len(lines) > h {
		lines = lines[:h]
	}
	for len(lines) < h {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

func (f *form) hints() [][2]string {
	return [][2]string{{"enter", "continue"}, {"tab", "next field"}, {"esc", "cancel"}}
}

func itoa(n int) string { return strconv.Itoa(n) }
