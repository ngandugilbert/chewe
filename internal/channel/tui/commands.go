package tui

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
)

// command is a /command. Local commands run in the interface; the rest are
// forwarded to the assistant's gateway (they work in Slack and Discord too).
type command struct {
	name, args, desc string
	group            string
	run              func(m *model, args string) tea.Cmd // nil = forward to the gateway
}

const (
	groupSetup = "Setup"
	groupChat  = "Conversation"
	groupMem   = "Memory & tasks"
	groupApp   = "Interface"
)

func commands() []command {
	return []command{
		{name: "login", args: "[provider]", desc: "connect an AI provider (NVIDIA, Anthropic, OpenAI, local…)", group: groupSetup, run: cmdLogin},
		{name: "model", args: "[provider/model]", desc: "choose the model, from the providers' own lists", group: groupSetup, run: cmdModel},
		{name: "providers", desc: "show providers and which are connected", group: groupSetup, run: cmdProviders},
		{name: "logout", args: "[provider]", desc: "disconnect a provider and forget its key", group: groupSetup, run: cmdLogout},
		{name: "connect", args: "[slack|discord]", desc: "connect a messaging channel", group: groupSetup, run: cmdConnect},
		{name: "channels", desc: "show messaging channels and their status", group: groupSetup, run: cmdChannels},
		{name: "disconnect", args: "[slack|discord]", desc: "stop a messaging channel", group: groupSetup, run: cmdDisconnect},
		{name: "pending", desc: "people waiting for access", group: groupSetup},
		{name: "approve", args: "<code>", desc: "let someone who asked talk to your assistant", group: groupSetup},

		{name: "new", desc: "start a fresh conversation", group: groupChat},
		{name: "stop", desc: "stop the reply in progress (or press esc)", group: groupChat},
		{name: "status", desc: "model, usage and uptime", group: groupChat},

		{name: "memories", desc: "what your assistant has learned about you", group: groupMem},
		{name: "remember", args: "<fact>", desc: "save something to memory", group: groupMem},
		{name: "forget", args: "<id>", desc: "delete a memory", group: groupMem},
		{name: "jobs", desc: "scheduled tasks and reminders", group: groupMem},
		{name: "cancel", args: "<id>", desc: "cancel a scheduled task", group: groupMem},

		{name: "attach", args: "[path]", desc: "attach files (or drag them onto the window)", group: groupChat, run: cmdAttach},
		{name: "paste", desc: "attach a screenshot or copied files from the clipboard (alt+v)", group: groupChat, run: cmdPaste},

		{name: "help", desc: "list commands", group: groupApp, run: cmdHelp},
		{name: "clear", desc: "clear the screen (ctrl+l)", group: groupApp, run: func(m *model, _ string) tea.Cmd { m.entries = nil; return nil }},
		{name: "quit", desc: "exit (ctrl+c)", group: groupApp, run: func(*model, string) tea.Cmd { return tea.Quit }},
	}
}

func findCommand(name string) (command, bool) {
	name = strings.ToLower(name)
	if name == "exit" {
		name = "quit"
	}
	for _, c := range commands() {
		if c.name == name {
			return c, true
		}
	}
	return command{}, false
}

// paletteMatches lists commands for the text being typed ("/mo" → model…).
func paletteMatches(text string) []command {
	if !strings.HasPrefix(text, "/") || strings.ContainsAny(text, " \n") {
		return nil
	}
	q := strings.ToLower(strings.TrimPrefix(text, "/"))
	var prefix, inner []command
	for _, c := range commands() {
		switch {
		case strings.HasPrefix(c.name, q):
			prefix = append(prefix, c)
		case q != "" && (strings.Contains(c.name, q) || strings.Contains(strings.ToLower(c.desc), q)):
			inner = append(inner, c)
		}
	}
	return append(prefix, inner...)
}

// runCommand executes a typed /command line.
func (m *model) runCommand(line string) tea.Cmd {
	name, args, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(line), "/"), " ")
	args = strings.TrimSpace(args)
	c, ok := findCommand(name)
	if !ok {
		m.note(toneErr, "Unknown command /"+name+". Type / to see them all.")
		return nil
	}
	if c.run != nil {
		m.entries = append(m.entries, entry{kind: kindUser, text: "/" + c.name + " " + args})
		cmd := c.run(m, args)
		m.refresh()
		return cmd
	}
	return m.sendUser(outgoing{text: "/" + c.name + strings.TrimRight(" "+args, " ")}, false)
}

func (m *model) noControl() bool {
	if m.ctl == nil {
		m.note(toneErr, "Setup commands aren't available in this mode.")
		return true
	}
	return false
}

// background runs fn off the UI loop with a timeout, as a tea.Cmd.
func (m *model) background(timeout time.Duration, fn func(ctx context.Context) tea.Msg) tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(m.ctx, timeout)
		defer cancel()
		return fn(ctx)
	}
}

// ---- providers ----

func cmdLogin(m *model, args string) tea.Cmd {
	if m.noControl() {
		return nil
	}
	if args != "" {
		for _, p := range m.ctl.Providers() {
			if strings.EqualFold(p.ID, args) {
				return m.loginForm(p)
			}
		}
		m.note(toneErr, "Unknown provider "+args+". Type /login to pick from the list.")
		return nil
	}
	var items []pickItem
	for _, p := range m.ctl.Providers() {
		it := pickItem{title: p.Name, detail: p.Description, value: p.ID}
		if p.Connected {
			it.badge = "connected"
		}
		items = append(items, it)
	}
	pk := newPicker("Connect an AI provider", "Pick where your assistant's models come from. You can connect several.", items,
		func(m *model, it pickItem) tea.Cmd {
			for _, p := range m.ctl.Providers() {
				if p.ID == it.value {
					m.dlg = nil
					return m.loginForm(p)
				}
			}
			return nil
		})
	m.dlg = pk
	return nil
}

func (m *model) loginForm(p ProviderInfo) tea.Cmd {
	var fields []Field
	var help string
	switch {
	case p.Custom:
		help = "Any server with an OpenAI-compatible API (vLLM, llama.cpp, LiteLLM, a company gateway…)."
		fields = []Field{
			{Key: "name", Label: "Name", Hint: "a short id used in model names, e.g. myserver"},
			{Key: "base_url", Label: "Base URL", Hint: "https://host/v1"},
			{Key: "api_key", Label: "API key", Secret: true, Optional: true},
		}
	case !p.NeedsKey:
		help = p.Name + " runs on this computer and needs no key. Make sure it is running, then press enter."
		fields = []Field{{Key: "base_url", Label: "Address", Default: p.BaseURL}}
	default:
		help = "Paste your " + p.Name + " API key. It is checked, then stored in the .env file next to your config — never in the config itself."
		if p.KeyURL != "" {
			help += "\nNo key yet? Create one at " + p.KeyURL
		}
		fields = []Field{{Key: "api_key", Label: "API key", Secret: true}}
	}
	f := newForm("Connect "+p.Name, help, fields, func(v map[string]string) tea.Cmd {
		return m.background(45*time.Second, func(ctx context.Context) tea.Msg {
			res, err := m.ctl.Login(ctx, LoginRequest{Preset: p.ID, Name: v["name"], BaseURL: v["base_url"], APIKey: v["api_key"]})
			if err != nil {
				return opDoneMsg{err: err}
			}
			return opDoneMsg{then: func(m *model) tea.Cmd {
				msg := "Connected " + p.Name + "."
				if res.Models > 0 {
					msg = fmt.Sprintf("Connected %s — %d models available.", p.Name, res.Models)
				}
				m.note(toneOK, msg)
				return m.openModelPicker(res.Provider, "Now choose a model from "+p.Name)
			}}
		})
	})
	f.submitText = "checking the connection…"
	m.dlg = f
	return nil
}

func cmdProviders(m *model, _ string) tea.Cmd {
	if m.noControl() {
		return nil
	}
	var b strings.Builder
	b.WriteString("Providers\n")
	any := false
	for _, p := range m.ctl.Providers() {
		if p.Connected {
			any = true
			fmt.Fprintf(&b, "  ✓ %-22s connected\n", p.Name)
		}
	}
	if !any {
		b.WriteString("  none connected yet\n")
	}
	b.WriteString("\n/login connects one · /logout disconnects · /model picks the model")
	m.note(toneInfo, b.String())
	return nil
}

func cmdLogout(m *model, args string) tea.Cmd {
	if m.noControl() {
		return nil
	}
	do := func(m *model, id string) tea.Cmd {
		if err := m.ctl.Logout(id); err != nil {
			m.note(toneErr, err.Error())
			return nil
		}
		m.note(toneOK, "Disconnected "+id+" and removed its key.")
		return nil
	}
	if args != "" {
		return do(m, args)
	}
	var items []pickItem
	for _, p := range m.ctl.Providers() {
		if p.Connected {
			items = append(items, pickItem{title: p.Name, value: p.ID})
		}
	}
	if len(items) == 0 {
		m.note(toneInfo, "No providers are connected.")
		return nil
	}
	m.dlg = newPicker("Disconnect a provider", "Its key is removed from .env and its settings from the config.", items,
		func(m *model, it pickItem) tea.Cmd { m.dlg = nil; return do(m, it.value) })
	return nil
}

// ---- models ----

func cmdModel(m *model, args string) tea.Cmd {
	if m.noControl() {
		return nil
	}
	if args != "" {
		if err := m.ctl.SetModel(args); err != nil {
			m.note(toneErr, "Can't use "+args+": "+err.Error())
			return nil
		}
		m.note(toneOK, "Default model is now "+m.ctl.Model()+".")
		return nil
	}
	return m.openModelPicker("", "Choose a model")
}

func (m *model) openModelPicker(provider, title string) tea.Cmd {
	hint := "Fetched live from your providers. Type to search, e.g. “llama 70b” or “claude”."
	pk := newPicker(title, hint, nil, func(m *model, it pickItem) tea.Cmd {
		if err := m.ctl.SetModel(it.value); err != nil {
			return func() tea.Msg { return opDoneMsg{err: err} }
		}
		return func() tea.Msg {
			return opDoneMsg{then: func(m *model) tea.Cmd {
				m.note(toneOK, "Default model is now "+m.ctl.Model()+". Say hello!")
				return nil
			}}
		}
	})
	pk.loading = "fetching models…"
	if provider != "" {
		pk.loading = "fetching models from " + provider + "…"
	}
	pk.emptyText = "no models listed"
	cur := m.ctl.Model()
	if i := strings.Index(cur, " → "); i >= 0 {
		cur = cur[i+len(" → "):]
	}
	pk.initialPick = cur
	pk.custom = func(text string) (pickItem, bool) {
		if !strings.Contains(text, "/") {
			if provider == "" {
				return pickItem{}, false
			}
			text = provider + "/" + text
		}
		return pickItem{title: text, value: text}, true
	}
	m.dlg = pk
	return m.background(45*time.Second, func(ctx context.Context) tea.Msg {
		list, err := m.ctl.Models(ctx, provider)
		items := make([]pickItem, 0, len(list))
		for _, o := range list {
			it := pickItem{title: o.Ref, detail: strings.TrimSpace(o.Name + "  " + o.Detail), value: o.Ref}
			if o.Ref == cur {
				it.badge = "current"
			}
			items = append(items, it)
		}
		sort.SliceStable(items, func(i, j int) bool { return items[i].title < items[j].title })
		return itemsMsg{items: items, err: err}
	})
}

// ---- channels ----

func cmdChannels(m *model, _ string) tea.Cmd {
	if m.noControl() {
		return nil
	}
	var b strings.Builder
	b.WriteString("Channels\n")
	b.WriteString("  ✓ Terminal              this window\n")
	for _, c := range m.ctl.Channels() {
		state := "not connected — /connect " + c.ID
		mark := "·"
		if c.Connected {
			state, mark = "connected", "✓"
		}
		fmt.Fprintf(&b, "  %s %-20s %s\n", mark, c.Name, state)
	}
	m.note(toneInfo, strings.TrimRight(b.String(), "\n"))
	return nil
}

func cmdConnect(m *model, args string) tea.Cmd {
	if m.noControl() {
		return nil
	}
	chans := m.ctl.Channels()
	if args != "" {
		for _, c := range chans {
			if strings.EqualFold(c.ID, args) {
				return m.connectForm(c)
			}
		}
		m.note(toneErr, "Unknown channel "+args+". Try /connect slack or /connect discord.")
		return nil
	}
	var items []pickItem
	for _, c := range chans {
		it := pickItem{title: c.Name, detail: c.Description, value: c.ID}
		if c.Connected {
			it.badge = "connected"
		}
		items = append(items, it)
	}
	m.dlg = newPicker("Connect a messaging channel", "Talk to your assistant from your phone or with your team.", items,
		func(m *model, it pickItem) tea.Cmd {
			for _, c := range chans {
				if c.ID == it.value {
					m.dlg = nil
					return m.connectForm(c)
				}
			}
			return nil
		})
	return nil
}

func (m *model) connectForm(c ChannelInfo) tea.Cmd {
	f := newForm("Connect "+c.Name, c.Help, c.Fields, func(v map[string]string) tea.Cmd {
		return m.background(45*time.Second, func(ctx context.Context) tea.Msg {
			desc, err := m.ctl.ConnectChannel(ctx, c.ID, v)
			if err != nil {
				return opDoneMsg{err: err}
			}
			return opDoneMsg{then: func(m *model) tea.Cmd {
				msg := c.Name + " connected"
				if desc != "" {
					msg += " as " + desc
				}
				msg += ". Send it a direct message or @mention it."
				if v["owner"] == "" {
					msg += " The first time, it replies with a pairing code: approve yourself here with /pending and /approve."
				}
				m.note(toneOK, msg)
				return nil
			}}
		})
	})
	f.submitText = "checking the token…"
	m.dlg = f
	return nil
}

func cmdDisconnect(m *model, args string) tea.Cmd {
	if m.noControl() {
		return nil
	}
	do := func(m *model, id string) tea.Cmd {
		if err := m.ctl.DisconnectChannel(id); err != nil {
			m.note(toneErr, err.Error())
		} else {
			m.note(toneOK, "Disconnected "+id+". /connect "+id+" turns it back on.")
		}
		return nil
	}
	if args != "" {
		return do(m, strings.ToLower(args))
	}
	var items []pickItem
	for _, c := range m.ctl.Channels() {
		if c.Connected {
			items = append(items, pickItem{title: c.Name, value: c.ID})
		}
	}
	if len(items) == 0 {
		m.note(toneInfo, "No messaging channels are connected. /connect adds one.")
		return nil
	}
	m.dlg = newPicker("Disconnect a channel", "", items, func(m *model, it pickItem) tea.Cmd { m.dlg = nil; return do(m, it.value) })
	return nil
}

// ---- help ----

func cmdHelp(m *model, _ string) tea.Cmd {
	var b strings.Builder
	group := ""
	for _, c := range commands() {
		if c.group != group {
			if group != "" {
				b.WriteString("\n")
			}
			group = c.group
			fmt.Fprintln(&b, group)
		}
		name := "/" + c.name
		if c.args != "" {
			name += " " + c.args
		}
		fmt.Fprintf(&b, "  %-26s %s\n", name, c.desc)
	}
	b.WriteString("\nKeys: enter send · shift+enter newline · esc stop · pgup/pgdn scroll · ctrl+c quit")
	m.note(toneInfo, b.String())
	return nil
}
