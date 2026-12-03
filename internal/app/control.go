package app

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chewe-ai/chewe/internal/channel"
	"github.com/chewe-ai/chewe/internal/channel/cli"
	"github.com/chewe-ai/chewe/internal/channel/discord"
	"github.com/chewe-ai/chewe/internal/channel/slack"
	"github.com/chewe-ai/chewe/internal/channel/tui"
	"github.com/chewe-ai/chewe/internal/config"
	"github.com/chewe-ai/chewe/internal/gateway"
	"github.com/chewe-ai/chewe/internal/oauth"

	"github.com/chewe-ai/chewe/internal/llm"
)

// control implements tui.Control on top of the running app.
type control struct {
	a      *App
	editor *config.Editor

	mu     sync.Mutex
	models map[string]cachedModels
	ext    []tui.ExtensionCommand // skill and plugin commands, as of extAt
	extAt  time.Time
}

type cachedModels struct {
	at   time.Time
	list []llm.ModelInfo
}

var _ tui.Control = (*control)(nil)

func newControl(a *App) *control {
	return &control{a: a, editor: &config.Editor{Path: a.Config.Path}, models: map[string]cachedModels{}}
}

func (c *control) ConfigPath() string { return c.a.Config.Path }

// ---- conversations (the terminal's chat) ----

var terminal = gateway.Slot{Channel: "cli", ChatID: "terminal", UserID: cli.UserID}

func (c *control) Conversations(ctx context.Context) ([]tui.ConversationInfo, error) {
	list, err := c.a.Gateway.Conversations(ctx, terminal)
	if err != nil {
		return nil, err
	}
	out := make([]tui.ConversationInfo, len(list))
	for i, v := range list {
		out[i] = tui.ConversationInfo{ID: v.ID, Short: v.Short, Title: v.Title, Preview: v.Preview,
			Prompts: v.Prompts, Updated: v.Updated, Active: v.Active, Forked: v.ParentID != ""}
	}
	return out, nil
}

func (c *control) Conversation(ctx context.Context) (string, []tui.TranscriptMessage, error) {
	sess, err := c.a.Gateway.ActiveConversation(ctx, terminal)
	if err != nil {
		return "", nil, err
	}
	msgs, err := c.a.Gateway.Transcript(ctx, terminal, "")
	if err != nil {
		return "", nil, err
	}
	out := make([]tui.TranscriptMessage, len(msgs))
	for i, m := range msgs {
		out[i] = tui.TranscriptMessage{ID: m.ID, Message: m.Message, At: m.At}
	}
	return sess.Title, out, nil
}

func (c *control) NewConversation(ctx context.Context) error {
	_, err := c.a.Gateway.NewConversation(ctx, terminal)
	return err
}

func (c *control) ResumeConversation(ctx context.Context, id string) error {
	_, err := c.a.Gateway.ResumeConversation(ctx, terminal, id)
	return err
}

func (c *control) ForkConversation(ctx context.Context, before int64) (string, error) {
	_, resend, err := c.a.Gateway.ForkConversation(ctx, terminal, "", before)
	return resend, err
}

func (c *control) RenameConversation(ctx context.Context, id, title string) error {
	return c.a.Gateway.RenameConversation(ctx, terminal, id, title)
}

func (c *control) DeleteConversation(ctx context.Context, id string) error {
	return c.a.Gateway.DeleteConversation(ctx, terminal, id)
}

// SetTheme saves the interface theme.
func (c *control) SetTheme(id string) error {
	if err := c.editor.Set("ui.theme", id); err != nil {
		return err
	}
	c.a.Config.UI.Theme = id
	return nil
}

// ExtensionCommands lists skill and plugin commands for the palette. It is
// asked on every keystroke while a /command is typed, so the list (which
// means reading skill folders) is kept for a few seconds.
func (c *control) ExtensionCommands() []tui.ExtensionCommand {
	if c.a.Plugins == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.extAt) < 5*time.Second {
		return c.ext
	}
	var list []tui.ExtensionCommand // a new slice: callers may still hold the old one
	for _, e := range c.a.Plugins.Invocables() {
		list = append(list, tui.ExtensionCommand{Name: e.Name, Args: e.Args, Desc: e.Desc})
	}
	c.ext = list
	c.extAt = time.Now()
	return c.ext
}

// ---- providers ----

func (c *control) Providers() []tui.ProviderInfo {
	connected := map[string]bool{}
	for _, n := range c.a.Router.Providers() {
		connected[n] = true
	}
	var out []tui.ProviderInfo
	for _, p := range config.Presets {
		out = append(out, tui.ProviderInfo{
			ID: p.ID, Name: p.Name, Description: p.Description, KeyURL: p.KeyURL, BaseURL: p.BaseURL,
			NeedsKey: p.EnvVar != "" || p.Custom, Custom: p.Custom, Connected: connected[p.ID],
			BrowserLogin: hasBrowserLogin(p.ID) && c.a.Auth != nil,
			GitHubLogin:  p.Type == "copilot",
			DeviceReady:  p.Type == "copilot" && oauth.GitHubClient(c.a.Config.Providers[p.ID].ClientID) != "",
		})
		delete(connected, p.ID)
	}
	// Providers configured by hand that match no preset.
	var extra []string
	for n := range connected {
		extra = append(extra, n)
	}
	sort.Strings(extra)
	for _, n := range extra {
		out = append(out, tui.ProviderInfo{ID: n, Name: n, Description: c.a.Config.Providers[n].BaseURL, Connected: true})
	}
	return out
}

var providerName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

func (c *control) Login(ctx context.Context, req tui.LoginRequest) (tui.LoginResult, error) {
	preset, ok := config.PresetByID(req.Preset)
	if !ok {
		// Re-entering a key for a provider configured by hand.
		pc, exists := c.a.Config.Providers[req.Preset]
		if !exists {
			return tui.LoginResult{}, fmt.Errorf("unknown provider %q", req.Preset)
		}
		preset = config.Preset{ID: req.Preset, Name: req.Preset, Type: pc.Type, BaseURL: pc.BaseURL,
			EnvVar: envVarFor(req.Preset), MaxTokensParam: pc.MaxTokensParam}
	}
	name := preset.ID
	baseURL := preset.BaseURL
	envVar := preset.EnvVar
	if preset.Custom {
		name = strings.ToLower(strings.TrimSpace(req.Name))
		if !providerName.MatchString(name) {
			return tui.LoginResult{}, errors.New("name must be lowercase letters, digits, - or _ (e.g. myserver)")
		}
		envVar = envVarFor(name)
	}
	if u := strings.TrimRight(strings.TrimSpace(req.BaseURL), "/"); u != "" {
		if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
			return tui.LoginResult{}, errors.New("base URL must start with http:// or https://")
		}
		baseURL = u
	}
	if preset.Type == "openai" && baseURL == "" {
		return tui.LoginResult{}, errors.New("a base URL is required")
	}
	key := strings.TrimSpace(req.APIKey)
	if envVar != "" && key == "" && !preset.Custom {
		return tui.LoginResult{}, errors.New("an API key is required")
	}

	pc := config.ProviderConfig{Type: preset.Type, BaseURL: baseURL, APIKey: key, MaxTokensParam: preset.MaxTokensParam, ReasoningEffort: preset.ReasoningEffort}
	if old, ok := c.a.Config.Providers[name]; ok {
		// Keep hand-tuned settings (headers, extra_body…) when re-logging in.
		old.APIKey, old.BaseURL = key, baseURL
		pc = old
	}
	prov := buildProvider(name, pc)

	// Prove the credentials work before saving anything.
	lctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var models []llm.ModelInfo
	if l, ok := prov.(llm.ModelLister); ok {
		var err error
		models, err = l.ListModels(lctx)
		if err != nil {
			var le *llm.Error
			switch {
			case errors.As(err, &le) && le.Kind == llm.ErrAuth:
				return tui.LoginResult{}, fmt.Errorf("%s rejected that key — check it and try again", preset.Name)
			case errors.As(err, &le) && (le.Kind == llm.ErrNotFound || le.Kind == llm.ErrInvalidRequest):
				// The server works but can't list models; the user can type a model name.
			case preset.Local:
				return tui.LoginResult{}, fmt.Errorf("couldn't reach %s at %s — is it running? (%v)", preset.Name, baseURL, err)
			default:
				return tui.LoginResult{}, fmt.Errorf("couldn't verify the key: %v", err)
			}
		}
	}

	// Some servers list models without checking the key: prove it with a
	// one-token request against a model they offer.
	if kc, ok := prov.(interface {
		CheckKey(context.Context, string) error
	}); ok && key != "" && len(models) > 0 {
		if err := kc.CheckKey(lctx, probeModel(models)); err != nil {
			var le *llm.Error
			if errors.As(err, &le) && le.Kind == llm.ErrAuth {
				return tui.LoginResult{}, fmt.Errorf("%s rejected that key — check it and try again", preset.Name)
			}
			return tui.LoginResult{}, fmt.Errorf("couldn't verify the key: %v", err)
		}
	}

	// Save: the key in .env, the provider in chewe.yaml referencing it.
	saved := map[string]any{"type": pc.Type}
	if pc.BaseURL != "" && (preset.Type != "anthropic" || req.BaseURL != "") {
		saved["base_url"] = pc.BaseURL
	}
	if envVar != "" && key != "" {
		if err := c.editor.SetSecret(envVar, key); err != nil {
			return tui.LoginResult{}, err
		}
		saved["api_key"] = "${" + envVar + "}"
	}
	if pc.MaxTokensParam != "" {
		saved["max_tokens_param"] = pc.MaxTokensParam
	}
	if pc.ReasoningEffort {
		saved["reasoning_effort"] = true
	}
	if _, existed := c.a.Config.Providers[name]; existed {
		// Only refresh the parts we own; leave other keys as the user wrote them.
		for k, v := range saved {
			if err := c.editor.Set("providers."+name+"."+k, v); err != nil {
				return tui.LoginResult{}, err
			}
		}
	} else if err := c.editor.Set("providers."+name, saved); err != nil {
		return tui.LoginResult{}, err
	}

	if c.a.Config.Providers == nil {
		c.a.Config.Providers = map[string]config.ProviderConfig{}
	}
	c.a.Config.Providers[name] = pc
	c.a.Router.SetProvider(prov)
	c.mu.Lock()
	if models != nil {
		c.models[name] = cachedModels{at: time.Now(), list: models}
	} else {
		delete(c.models, name)
	}
	c.mu.Unlock()
	return tui.LoginResult{Provider: name, Models: len(models)}, nil
}

func envVarFor(name string) string {
	return strings.ToUpper(regexp.MustCompile(`[^A-Za-z0-9]+`).ReplaceAllString(name, "_")) + "_API_KEY"
}

func (c *control) Logout(name string) error {
	if _, ok := c.a.Router.Provider(name); !ok {
		return fmt.Errorf("%s is not connected", name)
	}
	c.a.Router.RemoveProvider(name)
	if err := c.editor.Delete("providers." + name); err != nil {
		return err
	}
	env := envVarFor(name)
	if p, ok := config.PresetByID(name); ok && p.EnvVar != "" {
		env = p.EnvVar
	}
	if _, set := os.LookupEnv(env); set {
		_ = c.editor.SetSecret(env, "")
	}
	delete(c.a.Config.Providers, name)
	c.mu.Lock()
	delete(c.models, name)
	c.mu.Unlock()
	return nil
}

// ---- models ----

func (c *control) Models(ctx context.Context, provider string) ([]tui.ModelOption, error) {
	names := c.a.Router.Providers()
	if provider != "" {
		names = []string{provider}
	}
	if len(names) == 0 {
		return nil, errors.New("no provider is connected yet — use /login first")
	}
	type result struct {
		name string
		list []llm.ModelInfo
		err  error
	}
	results := make([]result, len(names))
	var wg sync.WaitGroup
	for i, n := range names {
		wg.Go(func() {
			list, err := c.listModels(ctx, n)
			results[i] = result{n, list, err}
		})
	}
	wg.Wait()

	var out []tui.ModelOption
	var errs []string
	for _, r := range results {
		if r.err != nil {
			errs = append(errs, r.name+": "+r.err.Error())
			continue
		}
		for _, m := range r.list {
			var detail []string
			if m.ContextWindow > 0 {
				detail = append(detail, fmt.Sprintf("%dk context", m.ContextWindow/1000))
			}
			if m.OwnedBy != "" && m.OwnedBy != r.name && m.OwnedBy != "system" {
				detail = append(detail, m.OwnedBy)
			}
			name := m.Name
			if name == m.ID {
				name = ""
			}
			out = append(out, tui.ModelOption{Ref: r.name + "/" + m.ID, Name: name, Detail: strings.Join(detail, " · ")})
		}
	}
	if len(out) == 0 && len(errs) > 0 {
		return nil, errors.New(strings.Join(errs, "; "))
	}
	return out, nil
}

func (c *control) listModels(ctx context.Context, name string) ([]llm.ModelInfo, error) {
	c.mu.Lock()
	if m, ok := c.models[name]; ok && time.Since(m.at) < 10*time.Minute {
		c.mu.Unlock()
		return m.list, nil
	}
	c.mu.Unlock()
	p, ok := c.a.Router.Provider(name)
	if !ok {
		return nil, fmt.Errorf("not connected")
	}
	l, ok := p.(llm.ModelLister)
	if !ok {
		return nil, fmt.Errorf("can't list models")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	list, err := l.ListModels(ctx)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.models[name] = cachedModels{at: time.Now(), list: list}
	c.mu.Unlock()
	return list, nil
}

func (c *control) Model() string {
	chat, _ := c.a.Runner.Models()
	if chat == "" {
		return ""
	}
	return displayModel(c.a.Router, chat)
}

func (c *control) SetModel(ref string) error {
	ref = strings.TrimSpace(ref)
	if _, err := c.a.Router.Chain(ref); err != nil {
		return err
	}
	if err := c.editor.Set("agent.model", ref); err != nil {
		return err
	}
	_, bg := c.a.Runner.Models()
	c.a.Runner.SetModels(ref, bg)
	c.a.Config.Agent.Model = ref
	// The terminal conversation follows the default from now on.
	return c.a.Store.ClearSessionModels(context.Background(), "cli")
}

// ---- channels ----

func (c *control) Channels() []tui.ChannelInfo {
	return []tui.ChannelInfo{
		{
			ID: "slack", Name: "Slack", Connected: c.a.Gateway.HasChannel("slack"),
			Description: "DMs and @mentions in your workspace",
			Help: "Create an app at https://api.slack.com/apps → enable Socket Mode (gives the xapp- app token,\n" +
				"scope connections:write) → OAuth scopes: app_mentions:read, chat:write, im:history, im:read,\n" +
				"im:write, reactions:read, users:read, files:read, files:write → Event subscriptions: app_mention, message.im,\n" +
				"reaction_added → install to workspace (gives the xoxb- bot token).",
			Fields: []tui.Field{
				{Key: "bot_token", Label: "Bot token", Hint: "xoxb-…", Secret: true},
				{Key: "app_token", Label: "App token", Hint: "xapp-…", Secret: true},
				{Key: "owner", Label: "Your Slack member ID", Hint: "U0123ABCD (profile → ⋮ → Copy member ID); blank = approve yourself with /pending", Optional: true},
			},
		},
		{
			ID: "discord", Name: "Discord", Connected: c.a.Gateway.HasChannel("discord"),
			Description: "DMs and @mentions in your servers",
			Help: "Create an application at https://discord.com/developers/applications → Bot → Reset Token,\n" +
				"and turn on the Message Content intent → OAuth2 URL generator: scope bot, permissions\n" +
				"Send Messages, Read Message History, Add Reactions → open the URL to invite it.",
			Fields: []tui.Field{
				{Key: "token", Label: "Bot token", Secret: true},
				{Key: "owner", Label: "Your Discord user ID", Hint: "Settings → Advanced → Developer Mode, then right-click yourself → Copy User ID; blank = approve yourself with /pending", Optional: true},
			},
		},
	}
}

type checker interface {
	Check(ctx context.Context) (string, error)
}

func (c *control) ConnectChannel(ctx context.Context, id string, f map[string]string) (string, error) {
	for k, v := range f {
		f[k] = strings.TrimSpace(v)
	}
	var (
		ch      channel.Channel
		secrets = map[string]string{}
		fields  = map[string]string{}
		err     error
	)
	switch id {
	case "slack":
		if !strings.HasPrefix(f["bot_token"], "xoxb-") {
			return "", errors.New("the bot token starts with xoxb-")
		}
		if !strings.HasPrefix(f["app_token"], "xapp-") {
			return "", errors.New("the app token starts with xapp- (enable Socket Mode to get one)")
		}
		ch, err = slack.New(slack.Config{BotToken: f["bot_token"], AppToken: f["app_token"]}, c.a.log)
		// #nosec G101 -- environment variable names, not credentials
		secrets = map[string]string{"SLACK_BOT_TOKEN": f["bot_token"], "SLACK_APP_TOKEN": f["app_token"]}
		// #nosec G101 -- references to environment variables
		fields = map[string]string{"bot_token": "${SLACK_BOT_TOKEN}", "app_token": "${SLACK_APP_TOKEN}"}
	case "discord":
		ch, err = discord.New(discord.Config{Token: f["token"]}, c.a.log)
		// #nosec G101 -- environment variable name, not a credential
		secrets = map[string]string{"DISCORD_TOKEN": f["token"]}
		// #nosec G101 -- reference to an environment variable
		fields = map[string]string{"token": "${DISCORD_TOKEN}"}
	default:
		return "", fmt.Errorf("unknown channel %q", id)
	}
	if err != nil {
		return "", err
	}
	desc := ""
	if ck, ok := ch.(checker); ok {
		cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if desc, err = ck.Check(cctx); err != nil {
			return "", err
		}
	}

	for k, v := range secrets {
		if err := c.editor.SetSecret(k, v); err != nil {
			return "", err
		}
	}
	for k, v := range fields {
		if err := c.editor.Set("channels."+id+"."+k, v); err != nil {
			return "", err
		}
	}
	if err := c.editor.Set("channels."+id+".enabled", true); err != nil {
		return "", err
	}

	acc := &c.a.Config.Channels.Slack.AccessConfig
	if id == "discord" {
		acc = &c.a.Config.Channels.Discord.AccessConfig
		c.a.Config.Channels.Discord.Enabled = true
	} else {
		c.a.Config.Channels.Slack.Enabled = true
	}
	if o := f["owner"]; o != "" && !containsStr(acc.Owners, o) {
		acc.Owners = append(acc.Owners, o)
		if err := c.editor.Set("channels."+id+".owners", acc.Owners); err != nil {
			return "", err
		}
	}
	c.a.Gateway.SetPolicy(id, policyOf(*acc))
	c.a.Gateway.AddChannel(ch)
	return desc, nil
}

func (c *control) DisconnectChannel(id string) error {
	if !c.a.Gateway.HasChannel(id) {
		return fmt.Errorf("%s is not connected", id)
	}
	c.a.Gateway.RemoveChannel(id)
	switch id {
	case "slack":
		c.a.Config.Channels.Slack.Enabled = false
	case "discord":
		c.a.Config.Channels.Discord.Enabled = false
	}
	return c.editor.Set("channels."+id+".enabled", false)
}

func containsStr(list []string, s string) bool {
	return slices.Contains(list, s)
}

// probeModel picks a chat model to test a key against.
func probeModel(models []llm.ModelInfo) string {
	for _, m := range models {
		id := strings.ToLower(m.ID)
		if strings.Contains(id, "instruct") || strings.Contains(id, "chat") {
			return m.ID
		}
	}
	return models[0].ID
}

func hasBrowserLogin(id string) bool { _, ok := oauth.ProviderLogins[id]; return ok }

// StartBrowserLogin begins a provider's browser sign-in; the key it yields
// is checked and saved like a pasted one.
func (c *control) StartBrowserLogin(_ context.Context, id string) (tui.BrowserLogin, error) {
	pl, ok := oauth.ProviderLogins[id]
	if !ok || c.a.Auth == nil {
		return tui.BrowserLogin{}, fmt.Errorf("%s has no browser sign-in; paste an API key instead", id)
	}
	var res tui.LoginResult
	p, err := pl.Start(c.a.Auth, func(ctx context.Context, key string) error {
		r, err := c.Login(ctx, tui.LoginRequest{Preset: id, APIKey: key})
		res = r
		return err
	})
	if err != nil {
		return tui.BrowserLogin{}, err
	}
	return tui.BrowserLogin{URL: p.URL, Listening: p.Listening, Wait: func(ctx context.Context) (tui.LoginResult, error) {
		if err := p.Wait(ctx); err != nil {
			return tui.LoginResult{}, err
		}
		return res, nil
	}}, nil
}

// CompleteSignIn finishes a waiting sign-in from a pasted address.
func (c *control) CompleteSignIn(ctx context.Context, pasted string) error {
	if c.a.Auth == nil {
		return errors.New("no sign-in is waiting")
	}
	_, err := c.a.Auth.Complete(ctx, pasted)
	return err
}

// StartGitHubLogin connects GitHub Copilot: through GitHub's device
// sign-in, the GitHub CLI's login, or a pasted token. Each checks the
// account's Copilot access and finds its Copilot API before saving.
func (c *control) StartGitHubLogin(ctx context.Context, req tui.GitHubLoginRequest) (tui.GitHubLogin, error) {
	domain := oauth.NormalizeGitHubDomain(req.Domain)
	connect := func(ctx context.Context, token string) (tui.LoginResult, error) {
		acc, err := oauth.CheckCopilot(ctx, token, domain)
		if err != nil {
			return tui.LoginResult{}, err
		}
		endpoint := cmp.Or(acc.Endpoint, oauth.CopilotEndpoint(domain))
		return c.Login(ctx, tui.LoginRequest{Preset: req.Provider, APIKey: token, BaseURL: endpoint})
	}
	switch req.Method {
	case "gh":
		return tui.GitHubLogin{Wait: func(ctx context.Context) (tui.LoginResult, error) {
			token, err := oauth.GitHubCLIToken(ctx, domain)
			if err != nil {
				return tui.LoginResult{}, err
			}
			return connect(ctx, token)
		}}, nil
	case "token":
		token := strings.TrimSpace(req.Token)
		if token == "" {
			return tui.GitHubLogin{}, errors.New("a token is required")
		}
		return tui.GitHubLogin{Wait: func(ctx context.Context) (tui.LoginResult, error) { return connect(ctx, token) }}, nil
	}
	clientID := strings.TrimSpace(req.ClientID)
	if clientID == "" {
		clientID = oauth.GitHubClient(c.a.Config.Providers[req.Provider].ClientID)
	}
	dev, err := oauth.StartGitHubDevice(ctx, clientID, domain)
	if err != nil {
		return tui.GitHubLogin{}, err
	}
	if c.a.Auth != nil && c.a.Auth.OpenBrowser != nil {
		_ = c.a.Auth.OpenBrowser(dev.URL)
	}
	return tui.GitHubLogin{Code: dev.Code, URL: dev.URL, Wait: func(ctx context.Context) (tui.LoginResult, error) {
		token, err := dev.Wait(ctx)
		if err != nil {
			return tui.LoginResult{}, err
		}
		res, err := connect(ctx, token)
		if err == nil && strings.TrimSpace(req.ClientID) != "" {
			// Remember the app for the next sign-in.
			if err := c.editor.Set("providers."+req.Provider+".client_id", clientID); err == nil {
				pc := c.a.Config.Providers[req.Provider]
				pc.ClientID = clientID
				c.a.Config.Providers[req.Provider] = pc
			}
		}
		return res, err
	}}, nil
}
