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
	usage            string                              // details for /help <command>
	examples         []string                            // shown by /help <command>
	run              func(m *model, args string) tea.Cmd // nil = forward to the gateway
}

const (
	groupSetup = "Setup"
	groupChat  = "Conversation"
	groupMem   = "Memory & tasks"
	groupApp   = "Interface"
	groupExt   = "Skills & plugin commands"
)

func commands() []command {
	return []command{
		{name: "login", args: "[provider]", desc: "connect an AI provider", group: groupSetup, run: cmdLogin,
			usage:    "Without a provider, a list opens. With one (nvidia, anthropic, openai, openrouter, ollama…) its key form opens directly. The key is checked before it is saved; it goes in .env, never in the config.",
			examples: []string{"/login", "/login nvidia"}},
		{name: "model", args: "[provider/model]", desc: "choose the model", group: groupSetup, run: cmdModel,
			usage:    "Without a model, the providers' live model lists open to search. With one, it becomes the default right away.",
			examples: []string{"/model", "/model nvidia/nvidia/nemotron-3.5-super-vl-120b-a12b"}},
		{name: "providers", desc: "connected providers", group: groupSetup, run: cmdProviders},
		{name: "logout", args: "[provider]", desc: "disconnect a provider", group: groupSetup, run: cmdLogout,
			usage:    "Disconnects a provider and deletes its key. Without a provider, pick one from a list.",
			examples: []string{"/logout openai"}},
		{name: "connect", args: "[slack|discord]", desc: "connect a messaging channel", group: groupSetup, run: cmdConnect,
			usage:    "Opens a guided form with setup steps; the channel starts as soon as the tokens check out.",
			examples: []string{"/connect", "/connect discord"}},
		{name: "channels", desc: "messaging channels", group: groupSetup, run: cmdChannels},
		{name: "disconnect", args: "[slack|discord]", desc: "stop a messaging channel", group: groupSetup, run: cmdDisconnect,
			usage:    "Stops the channel and turns it off in the config. Its tokens stay in .env.",
			examples: []string{"/disconnect slack"}},
		{name: "pending", desc: "people waiting for access", group: groupSetup},
		{name: "approve", args: "<code>", desc: "approve someone's access", group: groupSetup,
			usage:    "People who message your assistant get a pairing code. Approve it to let them talk to it (see /pending).",
			examples: []string{"/approve 4F7KQ2"}},

		{name: "new", desc: "start a fresh conversation", group: groupChat, run: cmdNew,
			usage: "The current conversation is kept: /resume goes back to it. What the assistant has learned about you is shared by all conversations."},
		{name: "resume", args: "[search]", desc: "go back to an earlier conversation", group: groupChat, run: cmdResume,
			usage:    "Opens your conversations, most recent first, with what you last said in each. Type to search.",
			examples: []string{"/resume", "/resume lisbon"}},
		{name: "fork", desc: "branch off a copy of this conversation", group: groupChat, run: cmdFork,
			usage: "Copies the conversation into a new one so you can explore another direction; the original stays as it is. Pick one of your messages to start again from just before it, with that message back in the input to edit."},
		{name: "rename", args: "[title]", desc: "rename this conversation", group: groupChat, run: cmdRename,
			usage:    "Conversations are named automatically from their first message; this changes the name.",
			examples: []string{"/rename", "/rename Trip to Lisbon"}},
		{name: "delete", args: "[search]", desc: "delete a conversation", group: groupChat, run: cmdDelete,
			usage: "Pick a conversation and confirm. Deleting the current one starts a fresh conversation."},
		{name: "stop", desc: "stop the reply", group: groupChat},
		{name: "status", desc: "model, usage and uptime", group: groupChat},
		{name: "attach", args: "[path]", desc: "attach files", group: groupChat, run: cmdAttach,
			usage:    "Without a path, a file browser opens. Files go with your next message; you can also drag them onto the window. Quote paths with spaces.",
			examples: []string{"/attach", "/attach ~/Downloads/report.pdf"}},
		{name: "paste", desc: "attach from the clipboard", group: groupChat, run: cmdPaste,
			usage: "Attaches a copied screenshot, or files copied in your file manager. Same as alt+v."},

		{name: "profile", args: "[user|soul|agents|heartbeat]", desc: "what your assistant knows about you", group: groupMem, run: cmdProfile,
			usage:    "Shows USER.md, the profile your assistant keeps about you and reads with every message. soul is its persona, agents your standing instructions, heartbeat what it checks on each heartbeat. Details live in memory: see /memories.",
			examples: []string{"/profile", "/profile soul"}},
		{name: "memory", args: "[status|model|budget|learning]", desc: "set up memory", group: groupMem, run: cmdMemory,
			usage: "Without arguments, a menu opens. status shows how memory is set up and this conversation's notes. " +
				"model picks the model that writes notes, condenses them and learns about you (like /model; \"chat\" = the same as the chat model). " +
				"budget sets how much of the context window a conversation uses: pick a preset, fit it to your model, or set the numbers. " +
				"learning turns learning on or off and sets when conversations are reviewed. Changes apply right away and are saved to the config.",
			examples: []string{"/memory", "/memory status", "/memory model nvidia/meta/llama-3.3-70b-instruct", "/memory model chat", "/memory budget fit", "/memory budget small", "/memory learning off"}},
		{name: "memories", args: "[query]", desc: "what it has learned about you", group: groupMem,
			usage:    "Lists memories with their ids; add words to search them.",
			examples: []string{"/memories", "/memories coffee"}},
		{name: "remember", args: "<fact>", desc: "save a memory", group: groupMem,
			examples: []string{"/remember I prefer meetings after 10am"}},
		{name: "forget", args: "<id>", desc: "delete a memory", group: groupMem,
			usage:    "The id is shown by /memories.",
			examples: []string{"/forget 12"}},
		{name: "jobs", desc: "scheduled tasks", group: groupMem},
		{name: "cancel", args: "<id>", desc: "cancel a scheduled task", group: groupMem,
			usage:    "The id is shown by /jobs.",
			examples: []string{"/cancel 3"}},
		{name: "processes", desc: "background processes (dev servers, watchers)", group: groupMem,
			usage: "Lists what the assistant left running with the shell tool, with ids and local URLs."},
		{name: "kill", args: "<id|all>", desc: "stop a background process", group: groupMem,
			usage:    "The id is shown by /processes. Everything the process started is stopped too.",
			examples: []string{"/kill 2", "/kill all"}},

		{name: "skills", args: "[show|install|remove|enable|disable] [name]", desc: "skills your assistant can use", group: groupMem,
			usage: "Skills are folders with a SKILL.md (the Agent Skills format other agents use too). Your assistant loads one when a task matches it, " +
				"and you can run one yourself as /<name>. Skills come from your workspace (skills/), ~/.agents/skills, extra folders in the config, and plugins. " +
				"install copies skills from a folder or repository into your workspace; remove deletes one of yours (a copy is kept); disable turns any skill off.",
			examples: []string{"/skills", "/skills show weekly-review", "/skills install anthropics/skills/skills/pdf", "/skills disable pdf"}},
		{name: "plugins", args: "[install|info|update|…] [name]", desc: "add skills, commands and tools", group: groupMem,
			usage: "Plugins bundle skills, slash commands (/<plugin>:<command>) and MCP servers whose tools your assistant can use. " +
				"Plugins made for Claude Code, Codex, Cursor and OpenClaw work as they are. Install from a folder, owner/repo, a git URL, " +
				"or a marketplace: add one with /plugins marketplace add <owner/repo>, see what's in it with /plugins browse, then /plugins install <name>@<marketplace>. " +
				"/plugins help lists every option.",
			examples: []string{"/plugins", "/plugins marketplace add anthropics/claude-plugins-official", "/plugins browse", "/plugins install commit-commands@claude-plugins-official",
				"/plugins install ~/code/my-plugin --link", "/plugins info my-plugin", "/plugins disable my-plugin", "/plugins update"}},
		{name: "permissions", args: "[mode|allow|ask|deny|remove] […]", desc: "what your assistant may do without asking", group: groupSetup,
			usage: "Modes: readonly (only looks things up), ask (asks before writing files, running commands or using plugin tools), " +
				"auto (runs what fits your request and asks when a background check finds a step risky or not asked for; the default), trust (never asks). " +
				"Rules fine-tune it: deny beats ask beats allow. Choosing \"Always allow\" in a prompt adds an allow rule.",
			examples: []string{"/permissions", "/permissions mode ask", "/permissions allow shell(git status)", "/permissions allow shell(npm run *)",
				"/permissions deny shell(git push *)", "/permissions allow web_fetch(domain:github.com)", "/permissions remove shell(git status)"}},
		{name: "auth", args: "[link]", desc: "finish a sign-in by pasting the link", group: groupSetup,
			usage: "When a sign-in's browser page can't reach this computer (a remote machine, a blocked port), copy the address the browser ended on — " +
				"even an error page — and paste it here. Without a link, lists sign-ins that are waiting.",
			examples: []string{"/auth", "/auth http://localhost:47821/callback?code=…&state=…"}},

		{name: "theme", args: "[name]", desc: "colour theme", group: groupApp, run: cmdTheme,
			usage:    "Without a name, a list opens with a live preview. Names: auto, chewe, chewe-light, midnight, dracula, nord, gruvbox, tokyo-night, catppuccin, rose-pine, solarized-light, paper, mono.",
			examples: []string{"/theme", "/theme nord"}},
		{name: "update", desc: "check for a newer version of Chewe", group: groupApp, run: cmdUpdate,
			usage: "Looks for a newer release and shows how to install it: run chewe update in a terminal, then restart the chat. Chewe also checks once a day on its own and tells you when there is one " +
				"(update_check: false in the config turns that off)."},
		{name: "help", args: "[command]", desc: "commands and keys", group: groupApp, run: cmdHelp,
			examples: []string{"/help", "/help attach"}},
		{name: "clear", desc: "clear the screen", group: groupApp, usage: "Only the screen is cleared: the conversation continues. Use /new for a fresh one.", run: func(m *model, _ string) tea.Cmd { m.entries = nil; return nil }},
		{name: "quit", desc: "exit", group: groupApp, run: func(*model, string) tea.Cmd { return tea.Quit }},
	}
}

// commandList is the built-in commands followed by those skills and
// plugins add (forwarded to the gateway, which expands them).
func (m *model) commandList() []command {
	list := commands()
	if m.ctl == nil {
		return list
	}
	builtin := map[string]bool{}
	for _, c := range list {
		builtin[c.name] = true
	}
	for _, e := range m.ctl.ExtensionCommands() {
		if builtin[e.Name] {
			continue // a built-in always wins
		}
		desc := e.Desc
		if len(desc) > 70 {
			desc = desc[:67] + "..."
		}
		list = append(list, command{name: e.Name, args: e.Args, desc: desc, group: groupExt, usage: e.Desc})
	}
	return list
}

func (m *model) findCommand(name string) (command, bool) {
	name = strings.ToLower(name)
	if name == "exit" {
		name = "quit"
	}
	for _, c := range m.commandList() {
		if c.name == name {
			return c, true
		}
	}
	return command{}, false
}

// paletteMatches lists commands for the text being typed ("/mo" → model…).
func (m *model) paletteMatches(text string) []command {
	if !strings.HasPrefix(text, "/") || strings.ContainsAny(text, " \n") {
		return nil
	}
	q := strings.ToLower(strings.TrimPrefix(text, "/"))
	var prefix, inner []command
	for _, c := range m.commandList() {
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
	c, ok := m.findCommand(name)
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
	if p.GitHubLogin {
		return m.githubLoginMenu(p)
	}
	if p.BrowserLogin && !m.loginByKey {
		items := []pickItem{
			{title: "Sign in with the browser", detail: "approve chewe on " + p.Name + "'s site; a key is made for you", value: "browser"},
			{title: "Paste an API key", detail: "one you already have", value: "key"},
		}
		m.dlg = newPicker("Connect "+p.Name, "", items, func(m *model, it pickItem) tea.Cmd {
			m.dlg = nil
			if it.value == "browser" {
				return m.browserLogin(p)
			}
			m.loginByKey = true
			defer func() { m.loginByKey = false }()
			return m.loginForm(p)
		})
		return nil
	}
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

// browserLogin signs in to a provider in the browser. The form waits for
// the browser to come back, and takes the address it ended on when it
// can't.
func (m *model) browserLogin(p ProviderInfo) tea.Cmd {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	bl, err := m.ctl.StartBrowserLogin(ctx, p.ID)
	cancel()
	if err != nil {
		m.note(toneErr, "Couldn't start the sign-in: "+err.Error())
		return nil
	}
	help := "Opening " + p.Name + " in your browser. If it didn't open, visit:\n" + bl.URL + "\n\n"
	if bl.Listening {
		help += "Approve there and this finishes on its own. If the browser can't get back here (chewe runs on another computer), paste the address it ended on below."
	} else {
		help += "Approve there, then paste the address the browser ends on (the page won't load; that's expected)."
	}
	f := newForm("Sign in to "+p.Name, help, []Field{{Key: "link", Label: "Address the browser ended on", Hint: "http://localhost:…/callback?code=…"}},
		func(v map[string]string) tea.Cmd {
			return m.background(time.Minute, func(ctx context.Context) tea.Msg {
				if err := m.ctl.CompleteSignIn(ctx, v["link"]); err != nil {
					return opDoneMsg{err: err}
				}
				return opDoneMsg{} // the waiter below reports the result
			})
		})
	f.submitText = "finishing the sign-in…"
	m.dlg = f
	return m.background(16*time.Minute, func(ctx context.Context) tea.Msg {
		res, err := bl.Wait(ctx)
		return callMsg{fn: func(m *model) tea.Cmd {
			if m.dlg == f {
				m.dlg = nil
				m.layout()
			}
			if err != nil {
				m.note(toneErr, p.Name+" sign-in didn't finish: "+err.Error())
				return nil
			}
			msg := "Signed in to " + p.Name + "."
			if res.Models > 0 {
				msg = fmt.Sprintf("Signed in to %s — %d models available.", p.Name, res.Models)
			}
			m.note(toneOK, msg)
			return m.openModelPicker(res.Provider, "Now choose a model from "+p.Name)
		}}
	})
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
	cur := m.ctl.Model()
	if i := strings.Index(cur, " → "); i >= 0 {
		cur = cur[i+len(" → "):]
	}
	return m.modelPicker(modelPick{provider: provider, title: title, current: cur,
		hint: "Fetched live from your providers. Type to search, e.g. “llama 70b” or “claude”.",
		choose: func(m *model, ref string) tea.Cmd {
			if err := m.ctl.SetModel(ref); err != nil {
				return func() tea.Msg { return opDoneMsg{err: err} }
			}
			return func() tea.Msg {
				return opDoneMsg{then: func(m *model) tea.Cmd {
					m.note(toneOK, "Default model is now "+m.ctl.Model()+". Say hello!")
					return nil
				}}
			}
		}})
}

// modelPick configures a searchable list of the providers' models.
type modelPick struct {
	provider, title, hint, current string
	extra                          []pickItem // shown before the models
	choose                         func(m *model, ref string) tea.Cmd
}

func (m *model) modelPicker(o modelPick) tea.Cmd {
	pk := newPicker(o.title, o.hint, nil, func(m *model, it pickItem) tea.Cmd { return o.choose(m, it.value) })
	pk.loading = "fetching models…"
	if o.provider != "" {
		pk.loading = "fetching models from " + o.provider + "…"
	}
	pk.emptyText = "no models listed"
	pk.initialPick = o.current
	pk.custom = func(text string) (pickItem, bool) {
		if !strings.Contains(text, "/") {
			if o.provider == "" {
				return pickItem{}, false
			}
			text = o.provider + "/" + text
		}
		return pickItem{title: text, value: text}, true
	}
	m.dlg = pk
	return m.background(45*time.Second, func(ctx context.Context) tea.Msg {
		list, err := m.ctl.Models(ctx, o.provider)
		items := make([]pickItem, 0, len(list))
		for _, opt := range list {
			it := pickItem{title: opt.Ref, detail: strings.TrimSpace(opt.Name + "  " + opt.Detail), value: opt.Ref}
			if opt.Ref == o.current {
				it.badge = "current"
			}
			items = append(items, it)
		}
		sort.SliceStable(items, func(i, j int) bool { return items[i].title < items[j].title })
		return itemsMsg{items: append(append([]pickItem(nil), o.extra...), items...), err: err}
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

// keyHelp is every key the interface understands; /help is where they live.
var keyHelp = [][2]string{
	{"enter", "send (queues it while a reply is being written)"},
	{"shift+enter", "new line (also alt+enter, ctrl+j)"},
	{"ctrl+s", "send now, cutting the current reply short"},
	{"esc", "stop the reply"},
	{"↑", "edit the last queued message (empty input)"},
	{"alt+v", "attach a screenshot or copied files"},
	{"backspace", "remove the last attachment (empty input)"},
	{"pgup/pgdn", "scroll (also the mouse wheel)"},
	{"ctrl+l", "clear the screen"},
	{"ctrl+c", "quit"},
}

func cmdHelp(m *model, args string) tea.Cmd {
	if args = strings.TrimPrefix(strings.TrimSpace(args), "/"); args != "" {
		c, ok := m.findCommand(args)
		if !ok {
			m.note(toneErr, "No command /"+args+". Type /help to see them all.")
			return nil
		}
		m.note(toneInfo, commandHelp(c))
		return nil
	}

	var b strings.Builder
	group := ""
	for _, c := range m.commandList() {
		if c.group != group {
			if group != "" {
				b.WriteString("\n")
			}
			group = c.group
			fmt.Fprintln(&b, group)
		}
		fmt.Fprintf(&b, "  %-26s %s\n", usageLine(c), c.desc)
	}
	b.WriteString("\n<…> is required, […] is optional. /help <command> explains one, with examples.\n\nKeys\n")
	for _, k := range keyHelp {
		fmt.Fprintf(&b, "  %-26s %s\n", k[0], k[1])
	}
	m.note(toneInfo, strings.TrimRight(b.String(), "\n"))
	return nil
}

func usageLine(c command) string {
	return strings.TrimSpace("/" + c.name + " " + c.args)
}

// commandHelp explains one command: its usage, what it does and examples.
func commandHelp(c command) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s — %s\n", usageLine(c), c.desc)
	if c.usage != "" {
		fmt.Fprintf(&b, "\n%s\n", c.usage)
	}
	if len(c.examples) > 0 {
		b.WriteString("\nExamples\n")
		for _, e := range c.examples {
			fmt.Fprintf(&b, "  %s\n", e)
		}
	}
	if c.run == nil {
		fmt.Fprintf(&b, "\nAlso works in Slack (as !%s) and Discord.\n", c.name)
	}
	return strings.TrimRight(b.String(), "\n")
}
