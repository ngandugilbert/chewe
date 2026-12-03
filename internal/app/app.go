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
	"github.com/chewe-ai/chewe/internal/provider/anthropic"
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
	log     *slog.Logger
}

// New builds the app.
func New(cfg *config.Config, opts Options, log *slog.Logger) (*App, error) {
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
	if cfg.Tools.AllowDangerous {
		wd := cfg.Tools.ShellWorkdir
		if wd == "" {
			wd = cfg.Workspace
		}
		reg.Register(builtin.Shell(wd, 0))
	}
	runner := harness.New(harness.Config{
		Model:        cfg.Agent.Model,
		CompactModel: cfg.Agent.BackgroundModel,
		MaxSteps:     cfg.Agent.MaxSteps,
		MaxTokens:    cfg.Agent.MaxTokens,
		Effort:       llm.Effort(cfg.Agent.Effort),
		ToolTimeout:  time.Duration(cfg.Tools.TimeoutSeconds) * time.Second,
		Memory:       memoryConfig(cfg),
	}, router, st, reg, br, log)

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
			Theme: cmp.Or(os.Getenv("CHEWE_THEME"), cfg.UI.Theme),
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
	reg.Register(gw.ScheduleTools(cfg.Location())...)
	reg.Register(gw.FileTools()...)

	a := &App{Config: cfg, Store: st, Router: router, Brain: br, Runner: runner, Gateway: gw, log: log}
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
func buildProvider(name string, pc config.ProviderConfig) llm.Provider {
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
	var wg sync.WaitGroup
	if a.Learner != nil {
		wg.Go(func() { a.Learner.Run(ctx) })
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

// Close releases resources.
func (a *App) Close() error { return a.Store.Close() }
