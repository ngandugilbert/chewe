package tui

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

type fakeControl struct {
	connected map[string]bool
	model     string
	logins    []LoginRequest
	github    []GitHubLoginRequest
	githubErr error
	channels  map[string]map[string]string
	theme     string
	convs     []*fakeConv // most recent first
	active    *fakeConv
}

type fakeConv struct {
	id, title string
	msgs      []TranscriptMessage
}

func (f *fakeControl) Conversations(context.Context) ([]ConversationInfo, error) {
	var out []ConversationInfo
	for _, c := range f.convs {
		out = append(out, ConversationInfo{ID: c.id, Title: c.title, Prompts: len(c.msgs), Active: c == f.active, Updated: time.Now()})
	}
	return out, nil
}

func (f *fakeControl) Conversation(context.Context) (string, []TranscriptMessage, error) {
	if f.active == nil {
		return "", nil, nil
	}
	return f.active.title, f.active.msgs, nil
}

func (f *fakeControl) NewConversation(context.Context) error {
	f.active = &fakeConv{id: "new"}
	f.convs = append([]*fakeConv{f.active}, f.convs...)
	return nil
}

func (f *fakeControl) ResumeConversation(_ context.Context, id string) error {
	for _, c := range f.convs {
		if c.id == id {
			f.active = c
			return nil
		}
	}
	return errors.New("no such conversation")
}

func (f *fakeControl) ForkConversation(_ context.Context, before int64) (string, error) {
	fork := &fakeConv{id: f.active.id + "-fork", title: f.active.title + " (fork)"}
	resend := ""
	for _, m := range f.active.msgs {
		if before > 0 && m.ID >= before {
			if m.ID == before {
				resend, _ = userContent(m.Message)
			}
			continue
		}
		fork.msgs = append(fork.msgs, m)
	}
	f.convs = append([]*fakeConv{fork}, f.convs...)
	f.active = fork
	return resend, nil
}

func (f *fakeControl) RenameConversation(_ context.Context, _, title string) error {
	f.active.title = title
	return nil
}

func (f *fakeControl) DeleteConversation(_ context.Context, id string) error {
	for i, c := range f.convs {
		if c.id == id {
			f.convs = append(f.convs[:i], f.convs[i+1:]...)
			if c == f.active {
				f.active = &fakeConv{id: "fresh"}
			}
			return nil
		}
	}
	return errors.New("no such conversation")
}

func (f *fakeControl) Providers() []ProviderInfo {
	return []ProviderInfo{
		{ID: "anthropic", Name: "Anthropic (Claude)", NeedsKey: true, Connected: f.connected["anthropic"]},
		{ID: "nvidia", Name: "NVIDIA", NeedsKey: true, KeyURL: "https://build.nvidia.com", Connected: f.connected["nvidia"]},
		{ID: "ollama", Name: "Ollama (local)", BaseURL: "http://localhost:11434/v1", Connected: f.connected["ollama"]},
		{ID: "github-copilot", Name: "GitHub Copilot", NeedsKey: true, GitHubLogin: true, Connected: f.connected["github-copilot"]},
	}
}
func (f *fakeControl) Login(_ context.Context, r LoginRequest) (LoginResult, error) {
	f.logins = append(f.logins, r)
	if r.APIKey == "bad" {
		return LoginResult{}, errors.New("NVIDIA rejected that key")
	}
	f.connected[r.Preset] = true
	return LoginResult{Provider: r.Preset, Models: 3}, nil
}
func (f *fakeControl) Logout(string) error { return nil }
func (f *fakeControl) Models(_ context.Context, p string) ([]ModelOption, error) {
	return []ModelOption{
		{Ref: "nvidia/meta/llama-3.3-70b-instruct", Detail: "128k context"},
		{Ref: "nvidia/nvidia/nemotron-3.5-super-vl-120b-a12b"},
		{Ref: "nvidia/qwen/qwen3-235b"},
	}, nil
}
func (f *fakeControl) Model() string { return f.model }
func (f *fakeControl) SetModel(ref string) error {
	f.model = ref
	return nil
}
func (f *fakeControl) Channels() []ChannelInfo {
	return []ChannelInfo{{ID: "discord", Name: "Discord", Help: "Create a bot.", Fields: []Field{
		{Key: "token", Label: "Bot token", Secret: true}, {Key: "owner", Label: "Your user ID", Optional: true}}}}
}
func (f *fakeControl) ConnectChannel(_ context.Context, id string, v map[string]string) (string, error) {
	f.channels[id] = v
	return "@chewe", nil
}
func (f *fakeControl) DisconnectChannel(string) error { return nil }
func (f *fakeControl) ConfigPath() string             { return "chewe.yaml" }
func (f *fakeControl) SetTheme(id string) error       { f.theme = id; return nil }
func (f *fakeControl) ExtensionCommands() []ExtensionCommand {
	return []ExtensionCommand{{Name: "weekly-review", Desc: "plan the week"}, {Name: "help", Desc: "a skill that must not hide /help"}}
}

// run executes a command and feeds its message (and follow-ups) back in.
func run(m *model, cmd tea.Cmd) {
	for i := 0; cmd != nil && i < 10; i++ {
		// Cursor-blink and spinner commands sleep; skip anything slow.
		ch := make(chan tea.Msg, 1)
		go func(c tea.Cmd) { ch <- c() }(cmd)
		var msg tea.Msg
		select {
		case msg = <-ch:
		case <-time.After(20 * time.Millisecond):
			return
		}
		if msg == nil {
			return
		}
		if b, ok := msg.(tea.BatchMsg); ok {
			for _, c := range b {
				run(m, c)
			}
			return
		}
		_, cmd = m.Update(msg)
	}
}

func press(m *model, s string) {
	var k tea.KeyPressMsg
	switch s {
	case "enter":
		k = tea.KeyPressMsg{Code: tea.KeyEnter}
	case "down":
		k = tea.KeyPressMsg{Code: tea.KeyDown}
	case "up":
		k = tea.KeyPressMsg{Code: tea.KeyUp}
	case "tab":
		k = tea.KeyPressMsg{Code: tea.KeyTab}
	case "esc":
		k = tea.KeyPressMsg{Code: tea.KeyEscape}
	case "backspace":
		k = tea.KeyPressMsg{Code: tea.KeyBackspace}
	default:
		for _, r := range s {
			_, cmd := m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
			run(m, cmd)
		}
		return
	}
	_, cmd := m.Update(k)
	run(m, cmd)
}

func plainFrame(m *model) string { return ansiRe.ReplaceAllString(frame(m), "") }

func TestFirstRunSetupFlow(t *testing.T) {
	ctl := &fakeControl{connected: map[string]bool{}, channels: map[string]map[string]string{}}
	m := newModel(context.Background(), Info{Name: "Chewe", Version: "0.1.0"}, ctl, func(string, []string, bool) {})
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 30})
	m.Init() // onboarding: no provider yet → provider picker
	if _, ok := m.dlg.(*picker); !ok {
		t.Fatalf("expected the provider picker on first run, got %T", m.dlg)
	}
	f := plainFrame(m)
	checkFits(t, "provider picker", frame(m), 90, 30)
	if !strings.Contains(f, "Connect an AI provider") || !strings.Contains(f, "NVIDIA") {
		t.Fatalf("picker frame:\n%s", f)
	}

	press(m, "nvid") // filter
	press(m, "enter")
	fm, ok := m.dlg.(*form)
	if !ok {
		t.Fatalf("expected key form, got %T", m.dlg)
	}
	if !strings.Contains(plainFrame(m), "build.nvidia.com") {
		t.Error("form should say where to get a key")
	}

	press(m, "bad")
	if strings.Contains(plainFrame(m), "bad") {
		t.Error("API key must be masked")
	}
	press(m, "enter")
	if !strings.Contains(plainFrame(m), "rejected") || m.dlg != fm {
		t.Fatalf("bad key should keep the form open with the error:\n%s", plainFrame(m))
	}

	// Fix the key: clear and retype.
	fm.inputs[0].SetValue("")
	press(m, "nvapi-good")
	press(m, "enter")
	if len(ctl.logins) != 2 || ctl.logins[1].APIKey != "nvapi-good" || ctl.logins[1].Preset != "nvidia" {
		t.Fatalf("logins: %+v", ctl.logins)
	}
	pk, ok := m.dlg.(*picker)
	if !ok || len(pk.items) != 3 {
		t.Fatalf("expected the model picker with 3 models, got %T", m.dlg)
	}
	checkFits(t, "model picker", frame(m), 90, 30)
	if os.Getenv("TUI_FRAME_OUT") != "" {
		os.WriteFile(os.Getenv("TUI_FRAME_OUT")+".models.txt", []byte(plainFrame(m)), 0o644)
	}

	press(m, "llama 70")
	if len(pk.shown) != 1 {
		t.Fatalf("filter 'llama 70' matched %d", len(pk.shown))
	}
	press(m, "enter")
	if ctl.model != "nvidia/meta/llama-3.3-70b-instruct" || m.dlg != nil {
		t.Fatalf("model=%q dlg=%T", ctl.model, m.dlg)
	}
	f = plainFrame(m)
	if !strings.Contains(f, "Connected NVIDIA — 3 models available") || !strings.Contains(f, "Default model is now") {
		t.Fatalf("missing notes:\n%s", f)
	}
}

func TestSkillCommandsInPalette(t *testing.T) {
	ctl := &fakeControl{connected: map[string]bool{"nvidia": true}, model: "nvidia/x", channels: map[string]map[string]string{}}
	var sent []string
	m := newModel(context.Background(), Info{Name: "Chewe"}, ctl, func(s string, _ []string, _ bool) { sent = append(sent, s) })
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 28})

	press(m, "/week")
	if !strings.Contains(plainFrame(m), "/weekly-review") {
		t.Fatalf("palette lacks the skill:\n%s", plainFrame(m))
	}
	press(m, "enter")
	if len(sent) != 1 || sent[0] != "/weekly-review" {
		t.Fatalf("skill command not forwarded: %v", sent)
	}
	press(m, "/weekly-review plan monday")
	press(m, "enter")
	if len(sent) != 2 || sent[1] != "/weekly-review plan monday" {
		t.Fatalf("with arguments: %v", sent)
	}
	// A skill named like a built-in never replaces it.
	if c, ok := m.findCommand("help"); !ok || c.run == nil {
		t.Fatal("/help was replaced by a skill")
	}
	if c, ok := m.findCommand("skills"); !ok || c.run != nil {
		t.Fatal("/skills should be forwarded to the gateway")
	}
	press(m, "/help")
	press(m, "enter")
	if f := plainFrame(m); !strings.Contains(f, "Skills & plugin commands") {
		t.Fatalf("help lacks the skills group:\n%s", f)
	}
}

func TestPaletteAndForwarding(t *testing.T) {
	ctl := &fakeControl{connected: map[string]bool{"nvidia": true}, model: "nvidia/x", channels: map[string]map[string]string{}}
	var sent []string
	m := newModel(context.Background(), Info{Name: "Chewe"}, ctl, func(s string, _ []string, _ bool) { sent = append(sent, s) })
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 28})

	press(m, "/")
	if got := len(m.paletteMatches(m.ta.Value())); got < 10 {
		t.Fatalf("palette shows %d commands", got)
	}
	checkFits(t, "palette", frame(m), 80, 28)
	press(m, "mod")
	if !strings.Contains(plainFrame(m), "/model") {
		t.Fatal("palette should offer /model")
	}
	press(m, "enter") // runs /model → model picker
	if _, ok := m.dlg.(*picker); !ok {
		t.Fatalf("expected model picker, got %T", m.dlg)
	}
	press(m, "esc")
	if m.dlg != nil {
		t.Fatal("esc should close the picker")
	}

	// Gateway commands are forwarded.
	press(m, "/memories")
	press(m, "enter")
	if len(sent) != 1 || sent[0] != "/memories" {
		t.Fatalf("forwarded: %v", sent)
	}

	// /connect discord walks through the form.
	press(m, "/connect discord")
	press(m, "enter")
	if _, ok := m.dlg.(*form); !ok {
		t.Fatalf("expected connect form, got %T", m.dlg)
	}
	press(m, "tok123")
	press(m, "enter") // owner is optional → submits
	if ctl.channels["discord"]["token"] != "tok123" {
		t.Fatalf("connect: %+v", ctl.channels)
	}
	if !strings.Contains(plainFrame(m), "Discord connected as @chewe") {
		t.Fatalf("frame:\n%s", plainFrame(m))
	}

	press(m, "/help")
	press(m, "enter")
	if last := m.entries[len(m.entries)-1].text; !strings.Contains(last, "/login") {
		t.Fatal("help should list /login")
	}
	press(m, "/nope")
	press(m, "enter")
	if !strings.Contains(plainFrame(m), "Unknown command /nope") {
		t.Fatal("unknown command should be reported")
	}
}

func (f *fakeControl) StartBrowserLogin(context.Context, string) (BrowserLogin, error) {
	return BrowserLogin{}, errors.New("no browser login")
}
func (f *fakeControl) CompleteSignIn(context.Context, string) error { return nil }
func (f *fakeControl) StartGitHubLogin(_ context.Context, r GitHubLoginRequest) (GitHubLogin, error) {
	f.github = append(f.github, r)
	if f.githubErr != nil {
		err := f.githubErr
		return GitHubLogin{Wait: func(context.Context) (LoginResult, error) { return LoginResult{}, err }}, nil
	}
	if r.Method == "device" {
		return GitHubLogin{Code: "ABCD-1234", URL: "https://github.com/login/device", Wait: func(ctx context.Context) (LoginResult, error) {
			return LoginResult{Provider: r.Provider, Models: 3}, nil
		}}, nil
	}
	return GitHubLogin{Wait: func(context.Context) (LoginResult, error) { return LoginResult{Provider: r.Provider, Models: 3}, nil }}, nil
}

func TestGitHubCopilotLogin(t *testing.T) {
	ctl := &fakeControl{connected: map[string]bool{"nvidia": true}, model: "nvidia/x", channels: map[string]map[string]string{}}
	m := newModel(context.Background(), Info{Name: "Chewe"}, ctl, func(string, []string, bool) {})
	m.Update(tea.WindowSizeMsg{Width: 90, Height: 30})
	press(m, "/login")
	press(m, "enter")
	press(m, "copilot")
	press(m, "enter")
	if !strings.Contains(plainFrame(m), "Sign in with GitHub") {
		t.Fatalf("expected the GitHub Copilot menu (%T):\n%s", m.dlg, plainFrame(m))
	}
	// No GitHub app is set up yet: the device sign-in asks for one first.
	press(m, "enter") // Sign in with GitHub
	if f := plainFrame(m); !strings.Contains(f, "Enable Device Flow") {
		t.Fatalf("expected the app setup form:\n%s", f)
	}
	press(m, "Ov23-test")
	press(m, "enter")
	if len(ctl.github) != 1 || ctl.github[0].Method != "device" || ctl.github[0].ClientID != "Ov23-test" {
		t.Fatalf("github logins: %+v", ctl.github)
	}
	// It connected: the model picker for the provider is open.
	if pk, ok := m.dlg.(*picker); !ok || !strings.Contains(pk.title, "GitHub Copilot") {
		t.Fatalf("expected the model picker after connecting (%T):\n%s", m.dlg, plainFrame(m))
	}
	press(m, "esc")

	// A failure is reported, not swallowed.
	ctl.githubErr = errors.New("the GitHub CLI isn't signed in")
	press(m, "/login github-copilot")
	press(m, "enter")
	press(m, "down")
	press(m, "down")
	press(m, "enter") // Use my GitHub CLI login
	if m.dlg != nil {
		t.Fatalf("dialog still open (%T)", m.dlg)
	}
	if f := plainFrame(m); !strings.Contains(f, "isn't signed in") {
		t.Fatalf("error not shown:\n%s", f)
	}
}
