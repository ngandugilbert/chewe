package tui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/glamour/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// Messages delivered from the gateway into the UI loop.
type (
	deltaMsg     string
	thinkingMsg  string
	resetMsg     struct{}
	toolStartMsg string
	toolEndMsg   struct {
		name string
		err  error
	}
	replyMsg   string
	doneMsg    struct{}
	stoppedMsg struct{}
)

type entryKind int

const (
	kindUser entryKind = iota
	kindAgent
	kindSystem
	kindTool
	kindStopped // a reply cut short by stop or "send now"
	kindFile    // a file the assistant sent
)

type tone int

const (
	toneInfo tone = iota
	toneOK
	toneErr
)

type toolState int

const (
	toolRunning toolState = iota
	toolOK
	toolFailed
)

type entry struct {
	kind  entryKind
	text  string
	files []string // attachments (user messages) or the file's path (kindFile)
	tone  tone
	state toolState
	err   string

	// rendered output cached per width (markdown rendering is costly)
	cache      string
	cacheW     int
	cacheLabel bool
}

const (
	paletteRows = 8
)

type model struct {
	info   Info
	ctl    Control // nil when setup isn't available
	ctx    context.Context
	submit func(text string, files []string, interrupt bool)

	vp viewport.Model
	ta textarea.Model
	sp spinner.Model
	md *glamour.TermRenderer

	width, height int
	ready         bool

	dlg dialog // open picker or form, if any
	// askQueue holds the assistant's questions waiting for the open dialog to close.
	askQueue []askMsg
	// loginByKey skips the browser-or-key choice when building a login form.
	loginByKey bool
	palSel     int // selected row in the /command palette

	entries  []entry
	live     strings.Builder // assistant text streaming in right now
	thinking string          // tail of the current reasoning stream
	activity string          // what the agent is doing, for the status line
	pending  int             // messages sent and not yet finished
	since    time.Time       // when the current wait began
	lastCmd  bool            // last submission was a command

	// queue holds follow-ups typed while the assistant is replying. They are
	// sent together when the reply finishes, or at once with "send now".
	queue        []outgoing
	interrupting bool // a "send now" is cutting the current reply short

	pastes map[int]string // large pastes folded into placeholders, by number
	pasteN int            // last paste number handed out

	files   []string // attachments for the next message
	lastDir string   // where the file browser opens

	convTitle   string // the active conversation's title
	dropStopped bool   // a conversation switch stopped the reply: don't show it

	themeSetting string // saved setting: a theme id or "auto"
	darkTerm     bool   // the terminal's own background is dark
}

func newModel(ctx context.Context, info Info, ctl Control, submit func(text string, files []string, interrupt bool)) *model {
	ta := textarea.New()
	ta.Placeholder = "Message " + info.Name + "…"
	ta.ShowLineNumbers = false
	ta.Prompt = "› "
	ta.CharLimit = 0
	ta.DynamicHeight = true
	ta.MinHeight = 1
	ta.MaxHeight = maxInputLines
	ta.MaxContentHeight = 1 << 20 // don't cap typing at the visible height
	ta.SetHeight(1)
	ta.KeyMap.InsertNewline = key.NewBinding(key.WithKeys("shift+enter", "alt+enter", "ctrl+j"))
	ta.Focus()

	sp := spinner.New(spinner.WithSpinner(spinner.MiniDot))
	if ctx == nil {
		ctx = context.Background()
	}
	m := &model{ctx: ctx, info: info, ctl: ctl, submit: submit, ta: ta, sp: sp, vp: viewport.New(),
		themeSetting: info.Theme, darkTerm: true}
	m.useTheme(resolveTheme(m.themeSetting, m.darkTerm))
	return m
}

// useTheme switches the whole interface to t: palette, widgets, markdown
// and every rendered message.
func (m *model) useTheme(t Theme) {
	applyTheme(t)
	st := textarea.DefaultStyles(t.Dark)
	st.Focused.CursorLine = lipgloss.NewStyle()
	st.Focused.Base = lipgloss.NewStyle()
	st.Focused.Text = lipgloss.NewStyle().Foreground(colText)
	st.Focused.Placeholder = styleFaint
	st.Focused.Prompt = lipgloss.NewStyle().Foreground(colAccent).Bold(true)
	st.Blurred = st.Focused
	m.ta.SetStyles(st)
	m.sp.Style = lipgloss.NewStyle().Foreground(colAccent)
	m.md = nil
	if m.width > 0 {
		m.resize(m.width, m.height)
	}
}

func (m *model) Init() tea.Cmd {
	return tea.Batch(textarea.Blink, m.sp.Tick, m.onboard(), tea.RequestBackgroundColor, m.loadConversation(), m.checkUpdate(false))
}

// onboard guides a first run: connect a provider, then pick a model.
func (m *model) onboard() tea.Cmd {
	if m.ctl == nil {
		return nil
	}
	connected := 0
	for _, p := range m.ctl.Providers() {
		if p.Connected {
			connected++
		}
	}
	switch {
	case connected == 0:
		m.note(toneInfo, "Welcome! Let's connect an AI provider so I can think. Pick one below — "+
			"you'll need an API key, or a local model server such as Ollama.\nSettings are saved to "+m.ctl.ConfigPath()+".")
		return cmdLogin(m, "")
	case m.ctl.Model() == "":
		m.note(toneInfo, "Pick the model I should use. You can change it any time with /model.")
		return m.openModelPicker("", "Choose a model")
	}
	return nil
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.resize(msg.Width, msg.Height)
		return m, nil

	case tea.KeyPressMsg:
		if msg.String() == "ctrl+c" {
			return m, tea.Quit
		}
		if m.dlg != nil {
			return m, m.updateDialog(msg)
		}
		return m, m.handleKey(msg)

	case tea.PasteMsg:
		if m.dlg != nil {
			return m, m.updateDialog(msg)
		}
		// Dragging files onto the terminal pastes their paths: attach them.
		if paths, ok := pastedPaths(msg.Content); ok {
			m.attachPaths(paths)
			return m, nil
		}
		return m, m.pasteText(msg.Content)

	case askMsg:
		m.openAsk(msg)
		m.refresh()
		return m, nil

	case askCancelMsg:
		m.cancelAsk(msg.id)
		m.refresh()
		return m, nil

	case callMsg:
		cmd := msg.fn(m)
		m.refresh()
		return m, cmd

	case itemsMsg, opDoneMsg:
		if m.dlg != nil {
			return m, m.updateDialog(msg)
		}
		if d, ok := msg.(opDoneMsg); ok && d.then != nil && d.err == nil {
			return m, d.then(m)
		}
		return m, nil

	case tea.MouseWheelMsg:
		var cmd tea.Cmd
		m.vp, cmd = m.vp.Update(msg)
		return m, cmd

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.sp, cmd = m.sp.Update(msg)
		return m, cmd

	case deltaMsg:
		m.activity = "writing"
		m.thinking = ""
		m.live.WriteString(string(msg))
		m.refresh()

	case thinkingMsg:
		m.activity = "thinking"
		t := strings.Join(strings.Fields(m.thinking+string(msg)), " ")
		if r := []rune(t); len(r) > 300 {
			t = string(r[len(r)-300:])
		}
		m.thinking = t

	case resetMsg:
		m.live.Reset()
		m.activity = "retrying"
		m.refresh()

	case toolStartMsg:
		m.flushLive()
		m.entries = append(m.entries, entry{kind: kindTool, text: string(msg)})
		m.activity = "using " + string(msg)
		m.thinking = ""
		m.refresh()

	case toolEndMsg:
		for i := len(m.entries) - 1; i >= 0; i-- {
			e := &m.entries[i]
			if e.kind == kindTool && e.text == msg.name && e.state == toolRunning {
				e.state, e.cache = toolOK, ""
				if msg.err != nil {
					e.state, e.err = toolFailed, msg.err.Error()
				}
				break
			}
		}
		m.activity = "thinking"
		m.refresh()

	case replyMsg:
		text := strings.TrimSpace(string(msg))
		kind := kindAgent
		if m.lastCmd && m.live.Len() == 0 {
			kind = kindSystem
		}
		m.live.Reset()
		m.thinking = ""
		if text != "" {
			m.entries = append(m.entries, entry{kind: kind, text: text})
		}
		m.refresh()

	case tea.BackgroundColorMsg:
		// "auto" follows the terminal's light or dark background.
		m.darkTerm = msg.IsDark()
		if _, fixed := findTheme(m.themeSetting); !fixed {
			m.useTheme(resolveTheme(m.themeSetting, m.darkTerm))
		}

	case attachedMsg:
		if msg.err != nil {
			m.note(toneErr, "Nothing to paste: "+msg.err.Error()+". Copy a screenshot or files first, or use /attach.")
		} else {
			m.attachPaths(msg.paths)
		}

	case fileMsg:
		m.flushLive()
		text := msg.file.Name
		if msg.caption != "" {
			text = msg.caption
		}
		m.entries = append(m.entries, entry{kind: kindFile, text: text, files: []string{msg.file.Path}})
		m.refresh()

	case convLoadedMsg:
		return m, m.onConvLoaded(msg)

	case updateMsg:
		m.onUpdate(msg)

	case convTitleMsg:
		m.convTitle = string(msg)

	case stoppedMsg:
		if m.dropStopped {
			// The reply belonged to the conversation we just left.
			m.dropStopped, m.interrupting = false, false
			m.live.Reset()
			m.thinking = ""
			m.refresh()
			break
		}
		m.flushLive()
		m.thinking = ""
		text := "stopped"
		if m.interrupting {
			text = "interrupted — answering your new message"
			m.interrupting = false
		}
		m.entries = append(m.entries, entry{kind: kindStopped, text: text})
		m.refresh()

	case doneMsg:
		if m.pending > 0 {
			m.pending--
		}
		if m.pending == 0 {
			m.activity, m.thinking = "", ""
			m.flushLive()
			if len(m.queue) > 0 {
				// The reply is finished: the follow-ups go out together.
				out := merge(m.queue)
				m.queue = nil
				m.layout()
				return m, m.sendUser(out, false)
			}
			m.dropStopped = false
			m.refresh()
			// A new conversation gets its title from the first exchange.
			return m, tea.Batch(m.refreshTitle(0), m.refreshTitle(15*time.Second))
		}
		m.refresh()
	}
	return m, nil
}

// busy reports whether the assistant is working on something.
func (m *model) busy() bool { return m.pending > 0 }

// sendNow sends the input together with any queued follow-ups at once,
// interrupting the reply in progress.
func (m *model) sendNow() tea.Cmd {
	items := append([]outgoing{}, m.queue...)
	text := strings.TrimSpace(m.ta.Value())
	if strings.HasPrefix(text, "/") && len(items) == 0 && len(m.files) == 0 {
		m.ta.Reset()
		m.layout()
		return m.runCommand(text)
	}
	if text != "" || len(m.files) > 0 {
		items = append(items, outgoing{text: text, files: m.files})
	}
	if len(items) == 0 {
		return nil
	}
	m.queue, m.files = nil, nil
	m.ta.Reset()
	m.layout()
	return m.sendUser(merge(items), m.busy())
}

// outgoing is a message with its attachments.
type outgoing struct {
	text  string
	files []string
}

// merge joins queued messages into one.
func merge(items []outgoing) outgoing {
	var out outgoing
	var texts []string
	for _, it := range items {
		if it.text != "" {
			texts = append(texts, it.text)
		}
		out.files = append(out.files, it.files...)
	}
	out.text = strings.Join(texts, "\n\n")
	return out
}

func (m *model) updateDialog(msg tea.Msg) tea.Cmd {
	d := m.dlg
	cmd, closed := d.update(m, msg)
	if closed && m.dlg == d {
		m.dlg = nil
	}
	m.nextAsk()
	m.layout()
	m.refresh()
	return cmd
}

func (m *model) handleKey(msg tea.KeyPressMsg) tea.Cmd {
	matches := m.paletteMatches(m.ta.Value())
	if len(matches) > 0 {
		switch msg.String() {
		case "up", "ctrl+p":
			m.palSel = max(0, m.palSel-1)
			return nil
		case "down", "ctrl+n":
			m.palSel = min(len(matches)-1, m.palSel+1)
			return nil
		case "tab":
			c := matches[min(m.palSel, len(matches)-1)]
			m.ta.SetValue("/" + c.name + " ")
			m.palSel = 0
			m.layout()
			return nil
		case "esc":
			m.ta.Reset()
			m.layout()
			return nil
		case "enter":
			typed := strings.TrimPrefix(m.ta.Value(), "/")
			name := typed
			if _, exact := m.findCommand(typed); !exact {
				name = matches[min(m.palSel, len(matches)-1)].name
			}
			m.ta.Reset()
			m.palSel = 0
			m.layout()
			return m.runCommand("/" + name)
		}
	}

	switch msg.String() {
	case "esc":
		if !m.busy() {
			return nil
		}
		// Stop everything. Queued follow-ups go back into the input so
		// nothing typed is lost, and nothing is sent without asking.
		if len(m.queue) > 0 {
			back := merge(append(m.queue, outgoing{text: strings.TrimSpace(m.ta.Value()), files: m.files}))
			m.ta.SetValue(back.text)
			m.files = back.files
			m.queue = nil
			m.layout()
		}
		m.lastCmd = true
		m.pending++
		m.refresh()
		return m.send("!stop", false)
	case "ctrl+s", "ctrl+enter":
		return m.sendNow()
	case "up":
		// With an empty input, ↑ takes the last queued follow-up back to edit.
		if len(m.queue) > 0 && m.ta.Value() == "" && len(m.files) == 0 {
			last := m.queue[len(m.queue)-1]
			m.ta.SetValue(last.text)
			m.files = last.files
			m.queue = m.queue[:len(m.queue)-1]
			m.layout()
			return nil
		}
	case "alt+v", "ctrl+shift+v":
		// Paste a screenshot (or copied files) from the clipboard.
		return m.pasteClipboard()
	case "backspace":
		if m.ta.Value() == "" && len(m.files) > 0 {
			m.files = m.files[:len(m.files)-1]
			m.layout()
			return nil
		}
		if m.deletePasteRef() {
			return nil
		}
	case "enter":
		text := strings.TrimSpace(m.ta.Value())
		if text == "" && len(m.files) == 0 {
			return nil
		}
		if strings.HasPrefix(text, "/") && len(m.files) == 0 {
			m.ta.Reset()
			m.layout()
			return m.runCommand(text)
		}
		out := outgoing{text: text, files: m.files}
		m.ta.Reset()
		m.files = nil
		m.layout()
		if m.busy() {
			// A follow-up: queued until the reply finishes (or ctrl+s).
			m.queue = append(m.queue, out)
			m.layout()
			m.refresh()
			return nil
		}
		return m.sendUser(out, false)
	case "ctrl+l":
		m.entries = nil
		m.refresh()
		return nil
	case "pgup", "pgdown", "ctrl+u", "ctrl+d", "home", "end":
		var cmd tea.Cmd
		switch msg.String() {
		case "home":
			m.vp.GotoTop()
		case "end":
			m.vp.GotoBottom()
		default:
			m.vp, cmd = m.vp.Update(msg)
		}
		return cmd
	}
	before := m.ta.Value()
	var cmd tea.Cmd
	m.ta, cmd = m.ta.Update(msg)
	if m.ta.Value() != before {
		m.palSel = 0
		m.layout()
	}
	return cmd
}

// sendUser shows a message in the transcript and hands it to the assistant.
// With interrupt, the reply in progress is cut short to answer it now.
func (m *model) sendUser(out outgoing, interrupt bool) tea.Cmd {
	text := out.text
	if interrupt {
		m.interrupting = true
		m.flushLive() // what was written so far stays above the new message
	}
	// The transcript keeps paste placeholders short; the assistant gets the full text.
	m.entries = append(m.entries, entry{kind: kindUser, text: text, files: out.files})
	m.lastCmd = strings.HasPrefix(text, "!") || strings.HasPrefix(text, "/")
	text = m.expandPastes(text)
	if m.pending == 0 || interrupt {
		m.since = time.Now()
		m.activity = "thinking"
		if m.lastCmd {
			m.activity = "working"
		}
	}
	m.pending++
	m.vp.GotoBottom()
	m.refresh()
	files := out.files
	return func() tea.Msg {
		m.submit(text, files, interrupt)
		return nil
	}
}

// note adds an interface message (setup results, help, errors).
func (m *model) note(t tone, text string) {
	m.entries = append(m.entries, entry{kind: kindSystem, text: text, tone: t})
	m.vp.GotoBottom()
	m.refresh()
}

// send hands text to the gateway off the UI goroutine (the gateway may call
// back into the program synchronously, which would deadlock the loop).
func (m *model) send(text string, interrupt bool) tea.Cmd {
	return func() tea.Msg {
		m.submit(text, nil, interrupt)
		return nil
	}
}

// flushLive turns streamed text into a finished assistant entry.
func (m *model) flushLive() {
	if s := strings.TrimSpace(m.live.String()); s != "" {
		m.entries = append(m.entries, entry{kind: kindAgent, text: s})
	}
	m.live.Reset()
}

func (m *model) resize(w, h int) {
	m.width, m.height = w, h
	m.ta.MaxHeight = inputHeight(h)
	m.ta.SetWidth(max(10, w-2))
	m.vp.SetWidth(w)
	if r, err := glamour.NewTermRenderer(glamour.WithStyles(markdownStyle(theme)), glamour.WithWordWrap(max(20, w-6))); err == nil {
		m.md = r
	}
	for i := range m.entries {
		m.entries[i].cache = ""
	}
	m.ready = true
	m.layout()
	m.refresh()
	m.vp.GotoBottom()
}

// layout sizes the transcript around the input box and command palette.
func (m *model) layout() {
	used := m.ta.Height() + 4 // input box (lines + border) + status + footer
	if n := len(m.paletteMatches(m.ta.Value())); n > 0 {
		used += min(n, paletteRows)
	}
	if tray := m.queueTray(); tray != "" {
		used += strings.Count(tray, "\n") + 1
	}
	if len(m.files) > 0 {
		used++ // attachment chips
	}
	m.vp.SetHeight(max(3, m.height-used))
}

// modelLabel describes the current default model.
func (m *model) modelLabel() string {
	if m.ctl != nil {
		if s := m.ctl.Model(); s != "" {
			return s
		}
		return "no model — /model"
	}
	return m.info.Model
}

// refresh re-renders the transcript into the viewport, following the bottom
// unless the user has scrolled up to read.
func (m *model) refresh() {
	if !m.ready {
		return
	}
	follow := m.vp.AtBottom()
	var b strings.Builder
	b.WriteString(renderBanner(m.info, m.width))
	// Within one agent turn (text, tools, more text) the name label is shown
	// once, and consecutive tool lines sit together.
	inTurn := func(i int) bool {
		return i >= 0 && (m.entries[i].kind == kindAgent || m.entries[i].kind == kindTool)
	}
	for i := range m.entries {
		e := &m.entries[i]
		if !(e.kind == kindTool && i > 0 && m.entries[i-1].kind == kindTool) {
			b.WriteString("\n")
		}
		b.WriteString(m.render(e, !inTurn(i-1)))
	}
	if s := m.live.String(); s != "" {
		b.WriteString("\n")
		fmt.Fprintln(&b, styleLive.Width(max(20, m.width-2)).Render(s+"▍"))
	}
	m.vp.SetContent(b.String())
	if follow {
		m.vp.GotoBottom()
	}
}

func (m *model) render(e *entry, label bool) string {
	if e.cache != "" && e.cacheW == m.width && e.cacheLabel == label {
		return e.cache
	}
	w := max(20, m.width-2)
	var out string
	switch e.kind {
	case kindUser:
		if e.text != "" {
			out = styleUserBody.Width(w).Render(e.text) + "\n"
		}
		if len(e.files) > 0 {
			var chips []string
			for _, f := range e.files {
				chips = append(chips, chip(f))
			}
			out += ansi.Truncate(strings.Join(chips, " "), w, "…") + "\n"
		}
	case kindAgent:
		body := e.text
		if m.md != nil {
			if r, err := m.md.Render(e.text); err == nil {
				body = strings.Trim(r, "\n")
			}
		}
		out = body + "\n"
	case kindFile:
		path := e.files[0]
		out = "  " + chip(path) + "\n" + styleFaint.Render("  "+path) + "\n"
		if e.text != filepath.Base(path) {
			out = styleLive.Width(w).Render(e.text) + "\n" + out
		}
	case kindStopped:
		out = styleFaint.Render("  ⏹ "+e.text) + "\n"
	case kindSystem:
		st := styleSys
		switch e.tone {
		case toneOK:
			st = st.BorderForeground(colOK).Foreground(colText)
		case toneErr:
			st = st.BorderForeground(colErr).Foreground(colErr)
		}
		out = st.Width(w).Render(e.text) + "\n"
	case kindTool:
		switch e.state {
		case toolRunning:
			out = styleToolRun.Render("  ⚙ "+e.text) + styleFaint.Render(" running…")
		case toolOK:
			out = styleToolOK.Render("  ✓ ") + styleMuted.Render(e.text)
		case toolFailed:
			msg := e.err
			if r := []rune(msg); len(r) > 120 {
				msg = string(r[:120]) + "…"
			}
			out = styleToolFail.Render("  ✗ "+e.text) + styleFaint.Render(" — "+msg)
		}
		out += "\n"
		if e.state == toolRunning {
			return out // don't cache: it will change
		}
	}
	e.cache, e.cacheW, e.cacheLabel = out, m.width, label
	return out
}

func (m *model) View() tea.View {
	var v tea.View
	v.AltScreen = true
	v.MouseMode = tea.MouseModeCellMotion
	v.WindowTitle = m.info.Name
	// Themes with their own background repaint the terminal (restored on exit).
	v.BackgroundColor, v.ForegroundColor = theme.Bg, theme.Fg
	if !m.ready {
		v.SetContent("\n  starting…")
		return v
	}

	if m.dlg != nil {
		h := m.height - 2 // status + footer
		frame := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(colAccent).Padding(0, 1)
		body := m.dlg.view(m, max(10, m.width-4), max(3, h-2))
		v.SetContent(lipgloss.JoinVertical(lipgloss.Left,
			frame.Width(m.width).Render(body), m.statusLine(), m.footerWith(m.dlg.hints())))
		return v
	}

	box := styleInputBox
	m.ta.Placeholder = "Message " + m.info.Name + "…"
	if m.busy() {
		m.ta.Placeholder = "Type a follow-up…"
	}
	parts := []string{m.vp.View()}
	if pal := m.palette(); pal != "" {
		parts = append(parts, pal)
	}
	if tray := m.queueTray(); tray != "" {
		parts = append(parts, tray)
	}
	if chips := m.fileChips(); chips != "" {
		parts = append(parts, chips)
	}
	parts = append(parts, m.statusLine(), box.Width(m.width).Render(m.ta.View()), m.footer())
	v.SetContent(lipgloss.JoinVertical(lipgloss.Left, parts...))
	return v
}

// palette lists matching /commands above the input while one is typed.
func (m *model) palette() string {
	matches := m.paletteMatches(m.ta.Value())
	if len(matches) == 0 {
		return ""
	}
	m.palSel = min(m.palSel, len(matches)-1)
	start := 0
	if m.palSel >= paletteRows {
		start = m.palSel - paletteRows + 1
	}
	// Names only: what a command needs is explained by /help <command>.
	col := 0
	for _, c := range matches {
		col = max(col, len(c.name)+3)
	}
	var lines []string
	for i := start; i < len(matches) && i < start+paletteRows; i++ {
		c := matches[i]
		name := "/" + c.name
		var line string
		if i == m.palSel {
			line = styleStatus.Render(" ▸ "+padRight(name, col)) + lipgloss.NewStyle().Foreground(colText).Render(c.desc)
		} else {
			line = "   " + styleKey.Render(padRight(name, col)) + styleFaint.Render(c.desc)
		}
		lines = append(lines, ansi.Truncate(line, m.width, "…"))
	}
	return strings.Join(lines, "\n")
}

func (m *model) statusLine() string {
	if m.pending == 0 {
		return ""
	}
	elapsed := time.Since(m.since).Round(time.Second)
	line := " " + m.sp.View() + " " + styleStatus.Render(m.activity+"…") + styleFaint.Render(fmt.Sprintf(" %s", elapsed))
	if m.pending > 1 {
		line += styleFaint.Render(fmt.Sprintf(" · %d queued", m.pending-1))
	}
	if m.thinking != "" {
		room := m.width - lipgloss.Width(line) - 4
		if room > 10 {
			t := []rune(m.thinking)
			if len(t) > room {
				t = append([]rune("…"), t[len(t)-room+1:]...)
			}
			line += "  " + styleThinking.Render(string(t))
		}
	}
	return ansi.Truncate(line, m.width, "…")
}

// footer shows only the keys that matter right now; the full list is in /help.
func (m *model) footer() string {
	switch {
	case len(m.paletteMatches(m.ta.Value())) > 0:
		return m.footerWith([][2]string{{"↑↓", "choose"}, {"tab", "complete"}, {"enter", "run"}, {"esc", "close"}})
	case m.busy():
		return m.footerWith([][2]string{{"enter", "queue"}, {"ctrl+s", "send now"}, {"esc", "stop"}})
	}
	return m.footerWith(nil)
}

func (m *model) footerWith(hints [][2]string) string {
	var parts []string
	for _, h := range hints {
		parts = append(parts, styleKey.Render(h[0])+" "+styleFaint.Render(h[1]))
	}
	sep := styleFaint.Render(" · ")
	right := styleFaint.Render(m.modelLabel() + " ")
	for len(parts) > 1 && lipgloss.Width(" "+strings.Join(parts, sep))+lipgloss.Width(right)+1 > m.width {
		if lipgloss.Width(right) > 0 && lipgloss.Width(" "+strings.Join(parts, sep))+1 <= m.width {
			right = "" // drop the model name before dropping hints
			break
		}
		parts = parts[:len(parts)-1]
	}
	left := " " + strings.Join(parts, sep)
	gap := m.width - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		return ansi.Truncate(left, m.width, "")
	}
	return left + strings.Repeat(" ", gap) + right
}

const trayRows = 3

// queueTray shows follow-ups waiting to be sent, above the input.
func (m *model) queueTray() string {
	if len(m.queue) == 0 {
		return ""
	}
	head := styleQueue.Render(fmt.Sprintf(" ⏳ %d queued", len(m.queue))) +
		styleFaint.Render(" · sent when this reply finishes · ") +
		styleKey.Render("ctrl+s") + styleFaint.Render(" send now · ") +
		styleKey.Render("↑") + styleFaint.Render(" edit")
	lines := []string{ansi.Truncate(head, m.width, "…")}
	start := max(0, len(m.queue)-trayRows)
	if start > 0 {
		lines = append(lines, styleFaint.Render(fmt.Sprintf("   … %d earlier", start)))
	}
	for _, q := range m.queue[start:] {
		one := strings.Join(strings.Fields(q.text), " ")
		if n := len(q.files); n > 0 {
			one = strings.TrimSpace(one + fmt.Sprintf("  📎 %d file(s)", n))
		}
		lines = append(lines, ansi.Truncate(styleFaint.Render("   › ")+styleMuted.Render(one), m.width, "…"))
	}
	return strings.Join(lines, "\n")
}
