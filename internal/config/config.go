// Package config loads chewe.yaml. Values may reference environment variables
// as ${NAME} or ${NAME:-default}, so secrets never need to live in the file.
package config

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	// The time zone database, built in: Windows has none, and release builds
	// can't rely on Go's copy being on the machine (about 450 KB).
	_ "time/tzdata"

	"gopkg.in/yaml.v3"

	"github.com/chewe-ai/chewe/internal/secrets"
)

// Config is the whole configuration.
type Config struct {
	// DataDir holds the database and workspace. Default ~/.chewe
	DataDir string `yaml:"data_dir"`
	// Workspace overrides the workspace directory. Default <data_dir>/workspace
	Workspace string `yaml:"workspace"`
	// Timezone of the owner (IANA name). Default: system local.
	Timezone string `yaml:"timezone"`
	LogLevel string `yaml:"log_level"`
	// LogFormat is "text" (default) or "json" for log collectors.
	LogFormat string `yaml:"log_format"`
	// HealthAddr, when set (e.g. 127.0.0.1:8080), serves GET /healthz with
	// the version and each channel's state for `chewe serve`.
	HealthAddr string `yaml:"health_addr"`
	// UpdateCheck looks for a newer release once a day and says how to
	// install it (default true; CHEWE_NO_UPDATE_CHECK=1 also turns it off).
	UpdateCheck *bool `yaml:"update_check"`

	// Path is the file this config was loaded from.
	Path string `yaml:"-"`

	Agent     AgentConfig               `yaml:"agent"`
	Models    ModelsConfig              `yaml:"models"`
	Providers map[string]ProviderConfig `yaml:"providers"`
	Channels  ChannelsConfig            `yaml:"channels"`
	Tools     ToolsConfig               `yaml:"tools"`
	Learning  LearningConfig            `yaml:"learning"`
	Memory    MemoryConfig              `yaml:"memory"`
	Heartbeat HeartbeatConfig           `yaml:"heartbeat"`
	UI        UIConfig                  `yaml:"ui"`
	Skills    SkillsConfig              `yaml:"skills"`
	Plugins   PluginsConfig             `yaml:"plugins"`
	// Permissions decide what the assistant does without asking.
	Permissions PermissionsConfig `yaml:"permissions"`
}

// PermissionsConfig sets what runs without asking the owner.
type PermissionsConfig struct {
	// Mode: readonly, ask, auto (default) or trust.
	Mode string `yaml:"mode"`
	// Rules like "shell(git status)", "web_fetch(domain:github.com)",
	// "github__*". Deny wins over ask, which wins over allow.
	Allow []string `yaml:"allow"`
	Ask   []string `yaml:"ask"`
	Deny  []string `yaml:"deny"`
}

// SkillsConfig says where skills are found besides the workspace.
type SkillsConfig struct {
	// Dirs are extra folders searched for skills (each holding <name>/SKILL.md).
	Dirs []string `yaml:"dirs"`
	// Shared also loads ~/.agents/skills, which other agents use (default true).
	Shared *bool `yaml:"shared"`
}

// PluginsConfig controls plugins.
type PluginsConfig struct {
	// Dir holds installed plugins and marketplaces. Default <data_dir>/plugins
	Dir string `yaml:"dir"`
	// MCPServers starts the MCP servers plugins bring (default true).
	MCPServers *bool `yaml:"mcp_servers"`
}

// SharedSkills reports whether ~/.agents/skills is loaded (default true).
func (c *Config) SharedSkills() bool { return c.Skills.Shared == nil || *c.Skills.Shared }

// PluginServers reports whether plugins' MCP servers run (default true).
func (c *Config) PluginServers() bool { return c.Plugins.MCPServers == nil || *c.Plugins.MCPServers }

// AgentConfig tunes the agent.
type AgentConfig struct {
	Name            string `yaml:"name"`
	Model           string `yaml:"model"`            // ref or alias for conversations
	BackgroundModel string `yaml:"background_model"` // ref or alias for memory and learning
	Effort          string `yaml:"effort"`           // low | medium | high | max
	MaxSteps        int    `yaml:"max_steps"`
	MaxTokens       int    `yaml:"max_tokens"`
	CompactAtTokens int    `yaml:"compact_at_tokens"` // deprecated: see MemoryConfig
	Concurrency     int    `yaml:"concurrency"`
}

// ModelsConfig holds aliases and fallbacks.
type ModelsConfig struct {
	Aliases   map[string]string   `yaml:"aliases"`
	Fallbacks map[string][]string `yaml:"fallbacks"`
	Retries   int                 `yaml:"retries"`
}

// ProviderConfig configures one provider. Type is "anthropic" or "openai" (any OpenAI-compatible API).
type ProviderConfig struct {
	Type            string            `yaml:"type"`
	APIKey          string            `yaml:"api_key"`
	BaseURL         string            `yaml:"base_url"`
	Headers         map[string]string `yaml:"headers"`
	ReasoningEffort bool              `yaml:"reasoning_effort"`
	MaxTokensParam  string            `yaml:"max_tokens_param"` // openai type: max_completion_tokens (default) | max_tokens
	ExtraBody       map[string]any    `yaml:"extra_body"`       // openai type: merged into each request
	ServerFallbacks *bool             `yaml:"server_fallbacks"`
	// ClientID is the GitHub OAuth app used for the github-copilot device
	// sign-in (default: chewe's own, or CHEWE_GITHUB_CLIENT_ID).
	ClientID string `yaml:"client_id"`
}

// ChannelsConfig enables messaging platforms.
type ChannelsConfig struct {
	Slack       SlackConfig   `yaml:"slack"`
	Discord     DiscordConfig `yaml:"discord"`
	StreamEdits *bool         `yaml:"stream_edits"`
}

// AccessConfig is shared by all channels.
type AccessConfig struct {
	Owners      []string `yaml:"owners"`
	DMPolicy    string   `yaml:"dm_policy"`    // owner | pairing | open
	GroupPolicy string   `yaml:"group_policy"` // mention | off
}

// SlackConfig enables Slack (Socket Mode).
type SlackConfig struct {
	Enabled      bool   `yaml:"enabled"`
	BotToken     string `yaml:"bot_token"`
	AppToken     string `yaml:"app_token"`
	AccessConfig `yaml:",inline"`
}

// DiscordConfig enables Discord.
type DiscordConfig struct {
	Enabled      bool   `yaml:"enabled"`
	Token        string `yaml:"token"`
	AccessConfig `yaml:",inline"`
}

// ToolsConfig controls tool availability.
type ToolsConfig struct {
	Disabled         []string `yaml:"disabled"`
	AllowDangerous   bool     `yaml:"allow_dangerous"` // enables shell for the owner
	ShellWorkdir     string   `yaml:"shell_workdir"`
	WebFetchAllowLAN bool     `yaml:"web_fetch_allow_lan"`
	TimeoutSeconds   int      `yaml:"timeout_seconds"`
}

// LearningConfig controls the continuous-learning loop.
type LearningConfig struct {
	Enabled     *bool `yaml:"enabled"`
	IdleMinutes int   `yaml:"idle_minutes"`
	LearnSkills *bool `yaml:"learn_skills"`
}

// MemoryConfig tunes observational memory, which keeps long conversations
// within the model's context window. Token counts are estimates; zero
// values use the defaults.
type MemoryConfig struct {
	ObserveAtTokens   int `yaml:"observe_at_tokens"`   // recent messages above this become observations (default 30000)
	BufferEveryTokens int `yaml:"buffer_every_tokens"` // observe in the background every this many new tokens (default observe/5; -1 = off)
	KeepRecentTokens  int `yaml:"keep_recent_tokens"`  // newest messages kept word for word (default observe/5)
	ReflectAtTokens   int `yaml:"reflect_at_tokens"`   // observations above this are condensed (default 40000)
}

// Validate checks that the memory settings make sense together. Zero
// values mean "use the default" and are always fine.
func (m MemoryConfig) Validate() error {
	if m.ObserveAtTokens != 0 && m.ObserveAtTokens < 1000 {
		return fmt.Errorf("observe at must be at least 1000 tokens")
	}
	if m.ReflectAtTokens != 0 && m.ReflectAtTokens < 1000 {
		return fmt.Errorf("reflect at must be at least 1000 tokens")
	}
	observe := cmp.Or(m.ObserveAtTokens, 30_000)
	if b := m.BufferEveryTokens; b != 0 && b != -1 && (b < 100 || b >= observe) {
		return fmt.Errorf("notes every must be between 100 and %d tokens (below observe at), or -1 to write notes only when needed", observe-1)
	}
	if k := m.KeepRecentTokens; k < 0 || k >= observe {
		return fmt.Errorf("keep recent must be below observe at (%d tokens)", observe)
	}
	return nil
}

// MemoryLimits returns the observe and reflect thresholds, honouring the
// older agent.compact_at_tokens (a whole-history budget) when memory isn't set.
func (c *Config) MemoryLimits() (observeAt, reflectAt int) {
	observeAt, reflectAt = c.Memory.ObserveAtTokens, c.Memory.ReflectAtTokens
	if legacy := c.Agent.CompactAtTokens; legacy > 0 {
		if observeAt == 0 {
			observeAt = min(30_000, legacy/2)
		}
		if reflectAt == 0 {
			reflectAt = min(40_000, legacy/2)
		}
	}
	return observeAt, reflectAt
}

// HeartbeatConfig controls proactive check-ins.
// UIConfig is the terminal interface's look.
type UIConfig struct {
	// Theme: "auto" (follow the terminal), or chewe, chewe-light, midnight,
	// dracula, nord, gruvbox, tokyo-night, catppuccin, rose-pine,
	// solarized-light, paper, mono. Change it live with /theme.
	Theme string `yaml:"theme"`
}

type HeartbeatConfig struct {
	Every     string `yaml:"every"` // e.g. 30m; empty disables
	Channel   string `yaml:"channel"`
	ChatID    string `yaml:"chat_id"`
	StartHour int    `yaml:"start_hour"`
	EndHour   int    `yaml:"end_hour"`
}

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}`)

// Load reads and validates a config file.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- the config file the owner chose
	if err != nil {
		return nil, err
	}
	if err := LoadDotEnv(filepath.Join(filepath.Dir(path), ".env")); err != nil {
		return nil, err
	}
	expanded := envRef.ReplaceAllStringFunc(string(raw), func(m string) string {
		sub := envRef.FindStringSubmatch(m)
		secrets.HideIfSecret(sub[1]) // keep it out of commands the assistant runs
		if v, ok := os.LookupEnv(sub[1]); ok && v != "" {
			return v
		}
		return sub[2]
	})
	var c Config
	if err := yaml.Unmarshal([]byte(expanded), &c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c.Path = path
	c.applyDefaults()
	return &c, c.validate()
}

func (c *Config) applyDefaults() {
	if c.DataDir == "" {
		home, _ := os.UserHomeDir()
		c.DataDir = filepath.Join(home, ".chewe")
	}
	c.DataDir = expandHome(c.DataDir)
	if c.Workspace == "" {
		c.Workspace = filepath.Join(c.DataDir, "workspace")
	}
	c.Workspace = expandHome(c.Workspace)
	if c.Plugins.Dir == "" {
		c.Plugins.Dir = filepath.Join(c.DataDir, "plugins")
	}
	c.Plugins.Dir = expandHome(c.Plugins.Dir)
	if c.Agent.Name == "" {
		c.Agent.Name = "Chewe"
	}
	if _, ok := c.Models.Aliases["smart"]; ok && c.Agent.Model == "" {
		c.Agent.Model = "smart"
	}
	// An empty background model follows the conversation model.
	if c.Agent.Concurrency <= 0 {
		c.Agent.Concurrency = 4
	}
	for _, a := range []*AccessConfig{&c.Channels.Slack.AccessConfig, &c.Channels.Discord.AccessConfig} {
		if a.DMPolicy == "" {
			a.DMPolicy = "pairing"
		}
		if a.GroupPolicy == "" {
			a.GroupPolicy = "mention"
		}
	}
}

func (c *Config) validate() error {
	switch strings.ToLower(c.LogFormat) {
	case "", "text", "json":
	default:
		return fmt.Errorf("config: log_format %q must be text or json", c.LogFormat)
	}
	for name, p := range c.Providers {
		if strings.Contains(name, "/") {
			return fmt.Errorf("config: provider name %q must not contain '/'", name)
		}
		switch p.Type {
		case "anthropic", "openai":
		default:
			return fmt.Errorf("config: provider %q has unknown type %q (anthropic | openai)", name, p.Type)
		}
	}
	for _, p := range []string{c.Channels.Slack.DMPolicy, c.Channels.Discord.DMPolicy} {
		switch p {
		case "owner", "pairing", "open":
		default:
			return fmt.Errorf("config: dm_policy %q must be owner | pairing | open", p)
		}
	}
	if c.Heartbeat.Every != "" {
		if _, err := time.ParseDuration(c.Heartbeat.Every); err != nil {
			return fmt.Errorf("config: heartbeat.every: %w", err)
		}
	}
	if c.Timezone != "" {
		if _, err := time.LoadLocation(c.Timezone); err != nil {
			return fmt.Errorf("config: timezone: %w", err)
		}
	}
	return nil
}

// Location returns the configured timezone.
func (c *Config) Location() *time.Location {
	if c.Timezone != "" {
		if loc, err := time.LoadLocation(c.Timezone); err == nil {
			return loc
		}
	}
	return time.Local
}

// UpdateChecks reports whether to look for new releases.
func (c *Config) UpdateChecks() bool { return c.UpdateCheck == nil || *c.UpdateCheck }

// LearningEnabled reports whether the learning loop runs (default true).
func (c *Config) LearningEnabled() bool { return c.Learning.Enabled == nil || *c.Learning.Enabled }

// LearnSkills reports whether the learner may write skills (default true).
func (c *Config) LearnSkills() bool { return c.Learning.LearnSkills == nil || *c.Learning.LearnSkills }

// StreamEdits reports whether replies stream by editing (default true).
func (c *Config) StreamEdits() bool { return c.Channels.StreamEdits == nil || *c.Channels.StreamEdits }

// LoadDotEnv reads KEY=VALUE lines from path into the process environment.
// Variables already set in the environment win. A missing file is not an error.
func LoadDotEnv(path string) error {
	raw, err := os.ReadFile(path) // #nosec G304 -- the .env beside the owner's config
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for i, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimPrefix(line, string(rune(0xFEFF))))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return fmt.Errorf("%s:%d: expected KEY=VALUE", path, i+1)
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
			v = v[1 : len(v)-1]
		}
		if _, exists := os.LookupEnv(k); !exists {
			if err := os.Setenv(k, v); err != nil {
				return fmt.Errorf("%s:%d: %w", path, i+1, err)
			}
		}
	}
	return nil
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, strings.TrimPrefix(p, "~"))
	}
	return p
}
