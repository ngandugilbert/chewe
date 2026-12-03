package tui

import (
	"context"
	"strconv"
	"strings"
	"sync/atomic"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/chewe-ai/chewe/internal/channel"
	"github.com/chewe-ai/chewe/internal/tools"
)

var askIDs atomic.Int64

// askMsg opens a question from the assistant (or a permission prompt).
type askMsg struct {
	id    int64
	q     tools.Question
	reply chan string // receives the answer; "" = dismissed
}

// askCancelMsg withdraws a question (the reply was stopped or timed out).
type askCancelMsg struct{ id int64 }

// Ask implements channel.Asker: the question opens as a dialog over the
// input, and waits there even if another dialog is open.
func (a *Adapter) Ask(ctx context.Context, _ channel.Target, q tools.Question) (string, error) {
	if a.closed.Load() || a.program.Load() == nil {
		return "", tools.ErrNoAnswer
	}
	msg := askMsg{id: askIDs.Add(1), q: q, reply: make(chan string, 1)}
	a.send(msg)
	select {
	case ans := <-msg.reply:
		if strings.TrimSpace(ans) == "" {
			return "", tools.ErrNoAnswer
		}
		return ans, nil
	case <-ctx.Done():
		a.send(askCancelMsg{id: msg.id})
		return "", ctx.Err()
	}
}

// askDialog shows a question with its options and a box to type an answer.
type askDialog struct {
	msg   askMsg
	sel   int
	input textinput.Model
}

func newAskDialog(msg askMsg) *askDialog {
	d := &askDialog{msg: msg, input: newInput("or type your answer", false)}
	if len(msg.q.Options) == 0 {
		d.input.Placeholder = "type your answer"
	}
	d.input.Focus()
	return d
}

// answer sends the reply once and notes it in the transcript.
func (d *askDialog) answer(m *model, ans string) {
	select {
	case d.msg.reply <- ans:
	default:
	}
	if ans == "" {
		m.note(toneInfo, "Dismissed: "+d.msg.q.Text)
		return
	}
	m.note(toneInfo, d.msg.q.Text+" → "+ans)
}

func (d *askDialog) update(m *model, msg tea.Msg) (tea.Cmd, bool) {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		var cmd tea.Cmd
		d.input, cmd = d.input.Update(msg)
		return cmd, false
	}
	opts := d.msg.q.Options
	typed := strings.TrimSpace(d.input.Value())
	switch key.String() {
	case "esc":
		d.answer(m, "")
		return nil, true
	case "up", "ctrl+p":
		d.sel = max(0, d.sel-1)
		return nil, false
	case "down", "ctrl+n":
		d.sel = min(max(0, len(opts)-1), d.sel+1)
		return nil, false
	case "enter":
		switch {
		case typed != "":
			d.answer(m, typed)
		case len(opts) > 0:
			d.answer(m, opts[d.sel].Label)
		default:
			return nil, false
		}
		return nil, true
	}
	// With nothing typed, a digit picks that option.
	if n, err := strconv.Atoi(key.String()); err == nil && typed == "" && n >= 1 && n <= len(opts) {
		d.answer(m, opts[n-1].Label)
		return nil, true
	}
	var cmd tea.Cmd
	d.input, cmd = d.input.Update(msg)
	return cmd, false
}

func (d *askDialog) view(_ *model, w, h int) string {
	q := d.msg.q
	var lines []string
	title := "❓ Question"
	if q.Approval {
		title = "🔐 Permission needed"
	}
	lines = append(lines, styleStatus.Render(title), "")
	wrap := func(s string, st lipgloss.Style) {
		for l := range strings.SplitSeq(lipgloss.NewStyle().Width(w).Render(s), "\n") {
			lines = append(lines, st.Render(l))
		}
	}
	wrap(q.Text, lipgloss.NewStyle().Foreground(colText).Bold(true))
	if q.Detail != "" {
		lines = append(lines, "")
		detail := q.Detail
		if dl := strings.Split(detail, "\n"); len(dl) > 8 {
			detail = strings.Join(append(dl[:8], "…"), "\n")
		}
		box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(colBorder).Padding(0, 1).Width(w)
		lines = append(lines, strings.Split(box.Render(styleMuted.Render(detail)), "\n")...)
	}
	if len(q.Options) > 0 {
		lines = append(lines, "")
		for i, o := range q.Options {
			marker := "  "
			label := styleMuted.Render(strconv.Itoa(i+1) + ". " + o.Label)
			if i == d.sel {
				marker = styleKey.Render("❯ ")
				label = styleKey.Render(strconv.Itoa(i+1) + ". " + o.Label)
			}
			line := marker + label
			if o.Description != "" {
				line += styleFaint.Render("  " + o.Description)
			}
			lines = append(lines, ansi.Truncate(line, w, "…"))
		}
	}
	lines = append(lines, "")
	in := d.input
	in.SetWidth(max(10, w-6))
	box := lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(colAccent).Padding(0, 1).Width(w)
	lines = append(lines, strings.Split(box.Render(in.View()), "\n")...)
	if len(lines) > h {
		// Keep the end (options and input); the question's top can go.
		lines = lines[len(lines)-h:]
	}
	for len(lines) < h {
		lines = append(lines, "")
	}
	return strings.Join(lines, "\n")
}

func (d *askDialog) hints() [][2]string {
	if len(d.msg.q.Options) == 0 {
		return [][2]string{{"enter", "answer"}, {"esc", "dismiss"}}
	}
	return [][2]string{{"↑/↓ or 1-9", "choose"}, {"enter", "answer"}, {"type", "your own answer"}, {"esc", "dismiss"}}
}

// openAsk shows a question now, or after the dialog that is open closes.
func (m *model) openAsk(msg askMsg) {
	if m.dlg == nil {
		m.dlg = newAskDialog(msg)
		m.layout()
		return
	}
	m.askQueue = append(m.askQueue, msg)
}

// cancelAsk withdraws a question wherever it is.
func (m *model) cancelAsk(id int64) {
	if d, ok := m.dlg.(*askDialog); ok && d.msg.id == id {
		m.dlg = nil
		m.nextAsk()
		m.layout()
		return
	}
	for i, q := range m.askQueue {
		if q.id == id {
			m.askQueue = append(m.askQueue[:i], m.askQueue[i+1:]...)
			return
		}
	}
}

// nextAsk opens the next waiting question once no dialog is open.
func (m *model) nextAsk() {
	if m.dlg != nil || len(m.askQueue) == 0 {
		return
	}
	next := m.askQueue[0]
	m.askQueue = m.askQueue[1:]
	m.dlg = newAskDialog(next)
}
