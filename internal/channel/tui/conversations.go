package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/chewe-ai/chewe/internal/llm"
)

// interruptedMark ends a reply that was cut short (see harness.InterruptedMark).
const interruptedMark = "[interrupted by the user]"

// convLoadedMsg replaces the transcript with a conversation.
type convLoadedMsg struct {
	title   string
	msgs    []TranscriptMessage
	err     error
	note    string // shown after the transcript
	resend  string // put back in the input to edit and send
	startup bool   // the conversation found at launch
}

// convTitleMsg updates the conversation title shown in the footer.
type convTitleMsg string

// switchConversation runs op (which changes the active conversation), then
// shows the conversation that is active afterwards. A reply in progress is
// stopped; queued follow-ups go back into the input.
func (m *model) switchConversation(op func(ctx context.Context) (note, resend string, err error)) tea.Cmd {
	if m.busy() {
		if len(m.queue) > 0 {
			back := merge(append(m.queue, outgoing{text: strings.TrimSpace(m.ta.Value()), files: m.files}))
			m.ta.SetValue(back.text)
			m.files, m.queue = back.files, nil
		}
		m.dropStopped = true
	}
	return m.background(30*time.Second, func(ctx context.Context) tea.Msg {
		note, resend, err := op(ctx)
		if err != nil {
			return convLoadedMsg{err: err}
		}
		title, msgs, err := m.ctl.Conversation(ctx)
		return convLoadedMsg{title: title, msgs: msgs, err: err, note: note, resend: resend}
	})
}

// loadConversation shows the active conversation as the interface starts.
func (m *model) loadConversation() tea.Cmd {
	if m.ctl == nil {
		return nil
	}
	return m.background(15*time.Second, func(ctx context.Context) tea.Msg {
		title, msgs, err := m.ctl.Conversation(ctx)
		return convLoadedMsg{title: title, msgs: msgs, err: err, startup: true}
	})
}

func (m *model) onConvLoaded(msg convLoadedMsg) tea.Cmd {
	if msg.err != nil {
		m.note(toneErr, msg.err.Error())
		return nil
	}
	m.convTitle = msg.title
	loaded := transcriptEntries(msg.msgs)
	if msg.startup {
		if len(loaded) == 0 {
			return nil
		}
		// Keep anything shown before the history arrived (onboarding notes).
		m.entries = append(loaded, m.entries...)
		m.note(toneInfo, "Continuing “"+titleOr(msg.title)+"”. /new starts a fresh conversation, /resume opens an earlier one.")
		return nil
	}
	m.live.Reset()
	m.thinking = ""
	m.entries = loaded
	if msg.resend != "" {
		m.ta.SetValue(msg.resend)
		m.layout()
	}
	if msg.note != "" {
		m.note(toneOK, msg.note)
	}
	m.vp.GotoBottom()
	m.refresh()
	return nil
}

// refreshTitle fetches the title, which the assistant may have just written.
func (m *model) refreshTitle(after time.Duration) tea.Cmd {
	if m.ctl == nil {
		return nil
	}
	return tea.Tick(after, func(time.Time) tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, 5*time.Second)
		defer cancel()
		list, err := m.ctl.Conversations(ctx)
		if err != nil {
			return nil
		}
		for _, c := range list {
			if c.Active {
				return convTitleMsg(c.Title)
			}
		}
		return nil
	})
}

func titleOr(t string) string {
	if strings.TrimSpace(t) == "" {
		return "Untitled"
	}
	return t
}

// ---- commands ----

// forward sends a command to the gateway (used when there is no Control).
func (m *model) forward(name, args string) tea.Cmd {
	return m.sendUser(outgoing{text: strings.TrimSpace("/" + name + " " + args)}, false)
}

func cmdNew(m *model, _ string) tea.Cmd {
	if m.ctl == nil {
		return m.forward("new", "")
	}
	return m.switchConversation(func(ctx context.Context) (string, string, error) {
		return "New conversation. Earlier ones are in /resume.", "", m.ctl.NewConversation(ctx)
	})
}

// conversationItems lists conversations for a picker.
func (m *model) conversationItems(ctx context.Context) itemsMsg {
	list, err := m.ctl.Conversations(ctx)
	if err != nil {
		return itemsMsg{err: err}
	}
	var items []pickItem
	for _, c := range list {
		detail := fmt.Sprintf("%d message%s · %s", c.Prompts, plural(c.Prompts), ago(c.Updated))
		if c.Preview != "" {
			detail += " · “" + oneLine(c.Preview, 60) + "”"
		}
		it := pickItem{title: titleOr(c.Title), value: c.ID, detail: detail}
		if c.Active {
			it.badge = "current"
		}
		items = append(items, it)
	}
	return itemsMsg{items: items}
}

func cmdResume(m *model, args string) tea.Cmd {
	if m.ctl == nil {
		return m.forward("resume", args)
	}
	pk := newPicker("Resume a conversation", "Most recent first. Type to search titles and what you said.", nil,
		func(m *model, it pickItem) tea.Cmd {
			m.dlg = nil
			if it.badge == "current" {
				m.note(toneInfo, "That's the conversation you're in.")
				return nil
			}
			title := it.title
			return m.switchConversation(func(ctx context.Context) (string, string, error) {
				return "Resumed “" + title + "”.", "", m.ctl.ResumeConversation(ctx, it.value)
			})
		})
	pk.loading = "loading conversations…"
	pk.emptyText = "no conversations yet"
	if args != "" {
		pk.filter.SetValue(args)
	}
	m.dlg = pk
	return m.background(15*time.Second, func(ctx context.Context) tea.Msg { return m.conversationItems(ctx) })
}

func cmdFork(m *model, _ string) tea.Cmd {
	if m.ctl == nil {
		return m.forward("fork", "")
	}
	pk := newPicker("Fork this conversation",
		"Copy it into a new conversation and carry on there; the original stays as it is.\nPick a message of yours to start again from just before it (it goes back in the input to edit).", nil,
		func(m *model, it pickItem) tea.Cmd {
			m.dlg = nil
			before, _ := strconv.ParseInt(it.value, 10, 64)
			return m.switchConversation(func(ctx context.Context) (string, string, error) {
				resend, err := m.ctl.ForkConversation(ctx, before)
				note := "Forked. The original is unchanged; /resume goes back to it."
				if before > 0 {
					note = "Forked from before that message. Edit it below and send, or write something new."
				}
				return note, resend, err
			})
		})
	pk.loading = "loading…"
	m.dlg = pk
	return m.background(15*time.Second, func(ctx context.Context) tea.Msg {
		_, msgs, err := m.ctl.Conversation(ctx)
		if err != nil {
			return itemsMsg{err: err}
		}
		var prompts []pickItem
		for _, sm := range msgs {
			if sm.Message.Role != llm.RoleUser || isToolResults(sm.Message) {
				continue
			}
			text, files := userContent(sm.Message)
			if text == "" && len(files) > 0 {
				text = "📎 " + strings.Join(files, ", ")
			}
			prompts = append(prompts, pickItem{title: oneLine(text, 70), value: strconv.FormatInt(sm.ID, 10),
				detail: sm.At.Format("2 Jan 15:04") + " · start again from here"})
		}
		if len(prompts) == 0 {
			return itemsMsg{err: errors.New("nothing to fork yet: say something first")}
		}
		items := []pickItem{{title: "Everything so far", value: "0", detail: "copy the whole conversation"}}
		for _, p := range slices.Backward(prompts) {
			items = append(items, p)
		}
		return itemsMsg{items: items}
	})
}

func cmdRename(m *model, args string) tea.Cmd {
	if m.ctl == nil {
		return m.forward("rename", args)
	}
	rename := func(title string) tea.Cmd {
		return m.background(10*time.Second, func(ctx context.Context) tea.Msg {
			if err := m.ctl.RenameConversation(ctx, "", title); err != nil {
				return opDoneMsg{err: err}
			}
			return opDoneMsg{then: func(m *model) tea.Cmd {
				m.note(toneOK, "Renamed.")
				return m.refreshTitle(0)
			}}
		})
	}
	if args != "" {
		return rename(args)
	}
	m.dlg = newForm("Rename this conversation", "", []Field{{Key: "title", Label: "Title", Default: m.convTitle}},
		func(v map[string]string) tea.Cmd { return rename(v["title"]) })
	return nil
}

func cmdDelete(m *model, args string) tea.Cmd {
	if m.ctl == nil {
		return m.forward("delete", args)
	}
	pk := newPicker("Delete a conversation", "Pick one; you'll be asked to confirm.", nil, func(m *model, it pickItem) tea.Cmd {
		m.dlg = m.confirmDelete(it)
		return nil
	})
	pk.loading = "loading conversations…"
	pk.emptyText = "no conversations yet"
	if args != "" {
		pk.filter.SetValue(args)
	}
	m.dlg = pk
	return m.background(15*time.Second, func(ctx context.Context) tea.Msg { return m.conversationItems(ctx) })
}

func (m *model) confirmDelete(conv pickItem) *picker {
	items := []pickItem{
		{title: "Keep it", value: "no"},
		{title: "Delete “" + conv.title + "”", value: "yes", detail: "this can't be undone"},
	}
	return newPicker("Delete “"+conv.title+"”?", "", items, func(m *model, it pickItem) tea.Cmd {
		m.dlg = nil
		if it.value != "yes" {
			return nil
		}
		if conv.badge != "current" {
			return m.background(10*time.Second, func(ctx context.Context) tea.Msg {
				if err := m.ctl.DeleteConversation(ctx, conv.value); err != nil {
					return opDoneMsg{err: err}
				}
				return opDoneMsg{then: func(m *model) tea.Cmd { m.note(toneOK, "Deleted “"+conv.title+"”."); return nil }}
			})
		}
		return m.switchConversation(func(ctx context.Context) (string, string, error) {
			return "Deleted “" + conv.title + "”. This is a fresh conversation.", "", m.ctl.DeleteConversation(ctx, conv.value)
		})
	})
}

// ---- transcript → entries ----

// transcriptEntries turns stored messages back into what the interface
// showed when they were said.
func transcriptEntries(msgs []TranscriptMessage) []entry {
	var out []entry
	tools := map[string]int{} // tool call id → entry index
	for _, sm := range msgs {
		m := sm.Message
		switch m.Role {
		case llm.RoleUser:
			if isToolResults(m) {
				for _, p := range m.Parts {
					if i, ok := tools[p.ToolCallID]; ok && p.IsError {
						out[i].state, out[i].err = toolFailed, oneLine(p.Text, 80)
					}
				}
				continue
			}
			text, files := userContent(m)
			if text != "" || len(files) > 0 {
				out = append(out, entry{kind: kindUser, text: text, files: files})
			}
		case llm.RoleAssistant:
			var text strings.Builder
			stopped := false
			flush := func() {
				s := strings.TrimSpace(text.String())
				if strings.Contains(s, interruptedMark) {
					s, stopped = strings.TrimSpace(strings.ReplaceAll(s, interruptedMark, "")), true
				}
				if s != "" {
					out = append(out, entry{kind: kindAgent, text: s})
				}
				text.Reset()
			}
			for _, p := range m.Parts {
				switch p.Kind {
				case llm.PartText:
					text.WriteString(p.Text)
				case llm.PartToolCall:
					flush()
					tools[p.ToolCallID] = len(out)
					out = append(out, entry{kind: kindTool, text: p.ToolName, state: toolOK})
				}
			}
			flush()
			if stopped {
				out = append(out, entry{kind: kindStopped, text: "stopped"})
			}
		}
	}
	return out
}

// userContent is what the person typed and the names of files they sent.
func userContent(m llm.Message) (string, []string) {
	var texts, files []string
	for _, p := range m.Parts {
		if p.Kind != llm.PartText || p.Text == "" {
			continue
		}
		if strings.HasPrefix(p.Text, "<turn_context>") {
			continue // added by the harness, not typed
		}
		if name, ok := attachmentName(p.Text); ok {
			files = append(files, name)
			continue
		}
		texts = append(texts, p.Text)
	}
	return strings.TrimSpace(strings.Join(texts, "\n\n")), files
}

// attachmentName reads the file name from an attachment label
// ("[attachment: name — type, size — …]").
func attachmentName(s string) (string, bool) {
	rest, ok := strings.CutPrefix(s, "[attachment: ")
	if !ok {
		if rest, ok = strings.CutPrefix(s, "[attachment "); !ok {
			return "", false
		}
		name, _, _ := strings.Cut(rest, " ")
		return name, true
	}
	name, _, _ := strings.Cut(rest, " — ")
	return name, true
}

func isToolResults(m llm.Message) bool {
	return len(m.Parts) > 0 && m.Parts[0].Kind == llm.PartToolResult
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
	return t.Format("2 Jan 2006")
}
