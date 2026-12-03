// Package app assembles the layers from configuration:
//
//	providers -> router            (model provider layer)
//	store, tools, runner, lanes    (harness layer)
//	brain, memory, learner         (AI layer)
//	channels -> gateway            (channel layer)
package app

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/chewe-ai/chewe/internal/brain"
	"github.com/chewe-ai/chewe/internal/channel"
	"github.com/chewe-ai/chewe/internal/channel/cli"
	"github.com/chewe-ai/chewe/internal/channel/discord"
	"github.com/chewe-ai/chewe/internal/channel/slack"
	"github.com/chewe-ai/chewe/internal/channel/tui"
	"github.com/chewe-ai/chewe/internal/config"
	"github.com/chewe-ai/chewe/internal/gateway"
	"github.com/chewe-ai/chewe/internal/harness"
	"github.com/chewe-ai/chewe/internal/llm"
	"github.com/chewe-ai/chewe/internal/oauth"
	"github.com/chewe-ai/chewe/internal/permissions"
	"github.com/chewe-ai/chewe/internal/plugins"
	"github.com/chewe-ai/chewe/internal/provider/anthropic"
	"github.com/chewe-ai/chewe/internal/provider/copilot"
	"github.com/chewe-ai/chewe/internal/provider/openai"
	"github.com/chewe-ai/chewe/internal/store"
	"github.com/chewe-ai/chewe/internal/tools"
	"github.com/chewe-ai/chewe/internal/tools/builtin"
)

// Options select which channels run.
type Options struct {
	Terminal bool   // run the terminal channel
	TUI      bool   // use the full-screen interface for the terminal channel
	Remote   bool   // run Slack/Discord when enabled in config
	Version  string // shown in the interface
}

// App is a fully wired assistant.
type App struct {
	Config  *config.Config
	Store   *store.Store
	Router  *llm.Router
	Brain   *brain.Brain
	Runner  *harness.Runner
	Gateway *gateway.Gateway
	Learner *brain.Learner
	// Processes tracks what the shell tool left running (nil when shell is off).
	Processes *builtin.Processes
	// Plugins manages plugins and gathers every skill source.
	Plugins     *plugins.Manager
	Permissions *permissions.Policy
	// Auth runs browser sign-ins.
	Auth *oauth.Broker
	log  *slog.Logger
	opts Options
}

// New builds the app.
func New(cfg *config.Config, opts Options, log *slog.Logger) (*App, error) {
	if opts.Version != "" {
		userAgent = "chewe/" + opts.Version
	}
	// Model provider layer. Providers and the default model can also be set
	// up later from the terminal interface, so none are required here.
	var provs []llm.Provider
	for name, pc := range cfg.Providers {
		local := strings.Contains(pc.BaseURL, "localhost") || strings.Contains(pc.BaseURL, "127.0.0.1")
		if pc.APIKey == "" && pc.BaseURL != "" && !local {
			log.Warn("provider has no API key; requests will fail until it is set", "provider", name)
		}
		provs = append(provs, buildProvider(name, pc))
	}
	router := llm.NewRouter(llm.RouterConfig{Aliases: cfg.Models.Aliases, Fallbacks: cfg.Models.Fallbacks, MaxRetries: cfg.Models.Retries}, log, provs...)
	for _, ref := range []string{cfg.Agent.Model, cfg.Agent.BackgroundModel} {
		if ref == "" {
			continue
		}
		if _, err := router.Chain(ref); err != nil {
			if !opts.TUI {
				return nil, fmt.Errorf("model %q: %w", ref, err)
			}
			log.Warn("model not usable yet", "model", ref, "err", err)
		}
	}

	st, err := store.Open(filepath.Join(cfg.DataDir, "chewe.db"))
	if err != nil {
		return nil, err
	}

	// AI layer.
	br, err := brain.New(brain.Config{Name: cfg.Agent.Name, Location: cfg.Location()}, &brain.Workspace{Root: cfg.Workspace}, st, log)
	if err != nil {
		_ = st.Close()
		return nil, err
	}

	// Harness layer.
	reg := tools.NewRegistry(tools.Policy{Disabled: cfg.Tools.Disabled, AllowDangerous: cfg.Tools.AllowDangerous})
	reg.Register(builtin.Time(), builtin.WebFetch(cfg.Tools.WebFetchAllowLAN))
	reg.Register(builtin.Files(cfg.Workspace)...)
	reg.Register(br.Tools()...)
	// Sign-ins (MCP servers, provider logins) share one broker, so /auth
	// can finish any of them with a pasted link.
	broker := &oauth.Broker{Log: log}
	if opts.Terminal {
		broker.OpenBrowser = oauth.OpenBrowser
	}
	mcpAuth := &oauth.MCP{Store: &oauth.Store{Path: filepath.Join(cfg.DataDir, "oauth.json")}, Broker: broker, ClientName: cmp.Or(cfg.Agent.Name, "chewe")}
	exts, err := plugins.New(plugins.Config{
		Dir: cfg.Plugins.Dir, Workspace: cfg.Workspace, SharedSkills: cfg.SharedSkills(), SkillDirs: cfg.Skills.Dirs,
		Registry: reg, Servers: cfg.PluginServers(), Version: opts.Version, Log: log, Auth: mcpAuth,
	})
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("plugins: %w", err)
	}
	br.SetSkills(exts)
	var procs *builtin.Processes
	if cfg.Tools.AllowDangerous {
		procs = builtin.NewProcesses(cmp.Or(cfg.Tools.ShellWorkdir, cfg.Workspace))
		reg.Register(builtin.Shell(procs, 0)...)
	}
	policy, err := permissions.New(permissions.Settings{
		Mode: permissions.Mode(cfg.Permissions.Mode), Allow: cfg.Permissions.Allow, Ask: cfg.Permissions.Ask, Deny: cfg.Permissions.Deny,
	})
	if err != nil {
		_ = st.Close()
		return nil, fmt.Errorf("permissions: %w", err)
	}
	policy.Log = log
	if cfg.Path != "" {
		policy.Save = savePermissions(&config.Editor{Path: cfg.Path})
	}
	reg.Register(permissions.AskUser())
	runner := harness.New(harness.Config{
		Model:        cfg.Agent.Model,
		CompactModel: cfg.Agent.BackgroundModel,
		MaxSteps:     cfg.Agent.MaxSteps,
		MaxTokens:    cfg.Agent.MaxTokens,
		Effort:       llm.Effort(cfg.Agent.Effort),
		ToolTimeout:  time.Duration(cfg.Tools.TimeoutSeconds) * time.Second,
		Memory:       memoryConfig(cfg),
		Gate:         policy,
	}, router, st, reg, br, log)
	policy.Classifier = &permissions.ModelClassifier{Provider: router, Model: runner.BackgroundModel}

	// Channel layer.
	// Policies cover every configured channel, running or not, so background
	// work (learning, schedules) always knows who the owner is.
	policies := map[string]gateway.ChannelPolicy{
		"cli":     {Owners: []string{cli.UserID}, DMPolicy: gateway.PolicyOwner},
		"slack":   policyOf(cfg.Channels.Slack.AccessConfig),
		"discord": policyOf(cfg.Channels.Discord.AccessConfig),
	}
	var chans []channel.Channel
	var ui *tui.Adapter
	switch {
	case opts.Terminal && opts.TUI:
		mems, _ := st.ListMemories(context.Background(), "", 100000)
		ui = tui.New(tui.Info{
			Name: cfg.Agent.Name, Version: opts.Version,
			Memory: fmt.Sprintf("%d memories", len(mems)), Workspace: cfg.Workspace,
			Theme:       cmp.Or(os.Getenv("CHEWE_THEME"), cfg.UI.Theme),
			CheckUpdate: updateChecker(cfg, opts.Version),
		})
		chans = append(chans, ui)
	case opts.Terminal:
		chans = append(chans, cli.New())
	}
	if opts.Remote && cfg.Channels.Slack.Enabled {
		a, err := slack.New(slack.Config{BotToken: cfg.Channels.Slack.BotToken, AppToken: cfg.Channels.Slack.AppToken}, log)
		if err != nil {
			_ = st.Close()
			return nil, err
		}
		chans = append(chans, a)
	}
	if opts.Remote && cfg.Channels.Discord.Enabled {
		a, err := discord.New(discord.Config{Token: cfg.Channels.Discord.Token}, log)
		if err != nil {
			_ = st.Close()
			return nil, err
		}
		chans = append(chans, a)
	}

	var hb gateway.HeartbeatConfig
	if cfg.Heartbeat.Every != "" {
		hb.Every, _ = time.ParseDuration(cfg.Heartbeat.Every)
		hb.Channel, hb.ChatID = cfg.Heartbeat.Channel, cfg.Heartbeat.ChatID
		hb.StartHour, hb.EndHour = cfg.Heartbeat.StartHour, cfg.Heartbeat.EndHour
	}
	gw := gateway.New(gateway.Config{
		Channels: policies, Concurrency: cfg.Agent.Concurrency, StreamEdits: cfg.StreamEdits(), Heartbeat: hb,
	}, runner, router, st, br, log, chans...)
	gw.Location = cfg.Location()
	if procs != nil {
		gw.Processes = procs
	}
	gw.Extensions = exts
	gw.Permissions = policy
	gw.Auth = broker
	reg.Register(gw.ScheduleTools(cfg.Location())...)
	reg.Register(gw.FileTools()...)

	a := &App{Config: cfg, Store: st, Router: router, Brain: br, Runner: runner, Gateway: gw, Processes: procs, Plugins: exts, Permissions: policy, Auth: broker, log: log, opts: opts}
	if ui != nil {
		ui.SetControl(newControl(a))
	}
	// The learner always runs, paused when learning is off, so /memory can
	// switch it on and off without a restart.
	a.Learner = &brain.Learner{
		Brain: br, Store: st, Provider: router, ModelFunc: runner.BackgroundModel,
		IdleAfter:      time.Duration(cfg.Learning.IdleMinutes) * time.Minute,
		IsOwnerSession: gw.IsOwnerSession,
		DisableSkills:  !cfg.LearnSkills(),
		Paused:         !cfg.LearningEnabled(),
		Log:            log,
	}
	return a, nil
}

// buildProvider creates a provider adapter from its config.
// userAgent identifies chewe to providers that ask (GitHub Copilot).
var userAgent = "chewe"

func buildProvider(name string, pc config.ProviderConfig) llm.Provider {
	if pc.Type == "copilot" {
		return copilot.New(copilot.Config{Name: name, Token: pc.APIKey, BaseURL: pc.BaseURL, UserAgent: userAgent})
	}
	if pc.Type == "anthropic" {
		return anthropic.New(anthropic.Config{Name: name, APIKey: pc.APIKey, BaseURL: pc.BaseURL, ServerFallbacks: pc.ServerFallbacks})
	}
	return openai.New(openai.Config{Name: name, BaseURL: pc.BaseURL, APIKey: pc.APIKey, Headers: pc.Headers, ReasoningEffort: pc.ReasoningEffort,
		MaxTokensParam: pc.MaxTokensParam, ExtraBody: pc.ExtraBody})
}

// displayModel shows an alias with what it resolves to, e.g. "smart → nvidia/…".
func displayModel(r *llm.Router, ref string) string {
	res, err := r.Resolve(ref)
	if err != nil || res == ref {
		return ref
	}
	return ref + " → " + res
}

func policyOf(a config.AccessConfig) gateway.ChannelPolicy {
	return gateway.ChannelPolicy{Owners: a.Owners, DMPolicy: a.DMPolicy, GroupPolicy: a.GroupPolicy}
}

// Run blocks until ctx ends.
func (a *App) Run(ctx context.Context) error {
	if a.opts.Remote && !a.opts.TUI { // chewe serve; the terminal shows its own notice
		if check := updateChecker(a.Config, a.opts.Version); check != nil {
			go logUpdates(ctx, check, a.log)
		}
	}
	if a.Config.HealthAddr != "" && a.opts.Remote && !a.opts.TUI { // chewe serve, not chat
		if err := serveHealth(ctx, a.Config.HealthAddr, HealthHandler(a.opts.Version, a.Gateway.Health), a.log); err != nil {
			return fmt.Errorf("health_addr: %w", err)
		}
	}
	var wg sync.WaitGroup
	if a.Learner != nil {
		wg.Go(func() { a.Learner.Run(ctx) })
	}
	if a.Plugins != nil {
		a.Plugins.Start(ctx) // plugins' MCP servers connect in the background
	}
	err := a.Gateway.Run(ctx)
	wg.Wait()
	a.Runner.WaitBackground() // let in-flight observations finish before the store closes
	return err
}

func memoryConfig(cfg *config.Config) harness.MemoryConfig {
	observeAt, reflectAt := cfg.MemoryLimits()
	return harness.MemoryConfig{
		ObserveAtTokens:   observeAt,
		BufferEveryTokens: cfg.Memory.BufferEveryTokens,
		KeepRecentTokens:  cfg.Memory.KeepRecentTokens,
		ReflectAtTokens:   reflectAt,
		Location:          cfg.Location(),
	}
}

// Close releases resources, stopping any background processes the shell
// tool started so dev servers do not outlive the assistant.
func (a *App) Close() error {
	if a.Plugins != nil {
		a.Plugins.Close()
	}
	if a.Processes != nil {
		if n := a.Processes.StopAll(); n > 0 {
			a.log.Info("stopped background processes", "count", n)
		}
	}
	return a.Store.Close()
}

// savePermissions writes changed permission settings back to the config.
func savePermissions(ed *config.Editor) func(permissions.Settings) error {
	return func(s permissions.Settings) error {
		if err := ed.Set("permissions.mode", string(s.Mode)); err != nil {
			return err
		}
		for key, list := range map[string][]string{"allow": s.Allow, "ask": s.Ask, "deny": s.Deny} {
			var err error
			if len(list) == 0 {
				err = ed.Delete("permissions." + key)
			} else {
				err = ed.Set("permissions."+key, list)
			}
			if err != nil {
				return err
			}
		}
		return nil
	}
}
