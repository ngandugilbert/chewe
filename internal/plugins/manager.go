package plugins

import (
	"context"
	"crypto/sha1" // #nosec G505 -- a short suffix to keep tool names unique, not security
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chewe-ai/chewe/internal/mcp"
	"github.com/chewe-ai/chewe/internal/oauth"
	"github.com/chewe-ai/chewe/internal/skills"
	"github.com/chewe-ai/chewe/internal/tools"
)

// Config sets up the manager.
type Config struct {
	// Dir holds installed plugins, marketplaces, plugin data and state.json.
	Dir string
	// Workspace is the assistant's workspace; its skills/ folder comes first.
	Workspace string
	// SharedSkills also loads ~/.agents/skills, the folder other agents
	// following the Agent Skills convention use.
	SharedSkills bool
	// SkillDirs are extra folders searched for skills.
	SkillDirs []string
	// Registry receives the skill tool and plugins' MCP tools.
	Registry *tools.Registry
	// Servers starts plugins' MCP servers (default on).
	Servers bool
	Version string
	Log     *slog.Logger
	// Auth signs in to HTTP MCP servers that need it (optional).
	Auth *oauth.MCP
}

// Manager owns plugins and the combined skill catalog.
type Manager struct {
	cfg Config

	mu      sync.Mutex
	st      state
	loaded  map[string]*Plugin // every installed plugin that loaded
	failed  map[string]error   // installed plugins that didn't
	servers map[string]*server // "plugin/server"
	runCtx  context.Context    // set by Start
}

type state struct {
	Plugins        map[string]*installed `json:"plugins"`
	Marketplaces   map[string]*market    `json:"marketplaces"`
	DisabledSkills []string              `json:"disabled_skills,omitempty"`
}

type installed struct {
	Source      Source    `json:"source"`
	Linked      bool      `json:"linked,omitempty"` // loaded in place from Source.Path
	Enabled     bool      `json:"enabled"`
	InstalledAt time.Time `json:"installed_at"`
	UpdatedAt   time.Time `json:"updated_at,omitzero"`
}

type market struct {
	Source  Source    `json:"source"`
	AddedAt time.Time `json:"added_at"`
}

type server struct {
	plugin, name string
	cfg          mcp.Server
	client       *mcp.Client
	tools        []string // registered tool names
	status       string   // starting | ready | needs sign-in: … | failed: … | stopped
	challenge    string   // WWW-Authenticate from the server's last refusal
	cancel       context.CancelFunc
}

// New loads the state and every installed plugin. Plugins that fail to
// load are reported by /plugins rather than stopping the assistant.
func New(cfg Config) (*Manager, error) {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, err
	}
	m := &Manager{cfg: cfg, servers: map[string]*server{}}
	if err := m.loadState(); err != nil {
		return nil, err
	}
	m.loadAll()
	if cfg.Registry != nil {
		cfg.Registry.Register(m.skillTool())
	}
	return m, nil
}

func (m *Manager) statePath() string { return filepath.Join(m.cfg.Dir, "state.json") }

func (m *Manager) loadState() error {
	m.st = state{Plugins: map[string]*installed{}, Marketplaces: map[string]*market{}}
	raw, err := os.ReadFile(m.statePath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &m.st); err != nil {
		return fmt.Errorf("%s: %w", m.statePath(), err)
	}
	if m.st.Plugins == nil {
		m.st.Plugins = map[string]*installed{}
	}
	if m.st.Marketplaces == nil {
		m.st.Marketplaces = map[string]*market{}
	}
	return nil
}

// saveLocked writes state.json atomically. Callers hold m.mu.
func (m *Manager) saveLocked() error {
	b, err := json.MarshalIndent(m.st, "", "  ")
	if err != nil {
		return err
	}
	tmp := m.statePath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.statePath())
}

func (m *Manager) installDir(name string) string { return filepath.Join(m.cfg.Dir, "installed", name) }
func (m *Manager) marketDir(name string) string {
	return filepath.Join(m.cfg.Dir, "marketplaces", name)
}
func (m *Manager) dataDir(name string) string { return filepath.Join(m.cfg.Dir, "data", name) }

func (m *Manager) dirOf(name string, in *installed) string {
	if in.Linked {
		return in.Source.Path
	}
	return m.installDir(name)
}

func (m *Manager) loadAll() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loaded, m.failed = map[string]*Plugin{}, map[string]error{}
	for name, in := range m.st.Plugins {
		p, err := Load(m.dirOf(name, in), name, m.dataDir(name))
		if err != nil {
			m.failed[name] = err
			continue
		}
		p.Name = name // the name it was installed under
		for i := range p.Commands {
			p.Commands[i].Plugin = name
		}
		m.loaded[name] = p
	}
}

// ---- lifecycle ----

// Start launches the MCP servers of enabled plugins in the background.
func (m *Manager) Start(ctx context.Context) {
	m.mu.Lock()
	m.runCtx = ctx
	var names []string
	for name, in := range m.st.Plugins {
		if in.Enabled {
			names = append(names, name)
		}
	}
	m.mu.Unlock()
	for _, n := range names {
		m.startServers(n)
	}
}

// Close stops every MCP server.
func (m *Manager) Close() {
	m.mu.Lock()
	var all []string
	for name := range m.st.Plugins {
		all = append(all, name)
	}
	m.mu.Unlock()
	for _, n := range all {
		m.stopServers(n)
	}
}

// startServers connects to a plugin's MCP servers and registers their
// tools. It does nothing before Start or when servers are turned off.
func (m *Manager) startServers(plugin string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.loaded[plugin]
	if p == nil || m.runCtx == nil || !m.cfg.Servers || m.cfg.Registry == nil {
		return
	}
	for name, cfg := range p.Servers {
		key := plugin + "/" + name
		if s := m.servers[key]; s != nil && s.status != "stopped" {
			continue
		}
		ctx, cancel := context.WithCancel(m.runCtx)
		s := &server{plugin: plugin, name: name, cfg: cfg, status: "starting", cancel: cancel}
		m.servers[key] = s
		go m.connect(ctx, s, len(p.Servers))
	}
}

func (m *Manager) connect(ctx context.Context, s *server, siblings int) {
	cctx, cancel := context.WithTimeout(ctx, 90*time.Second) // npx/uvx may download first
	defer cancel()
	fail := func(err error) {
		m.mu.Lock()
		s.status = "failed: " + err.Error()
		m.mu.Unlock()
		m.cfg.Log.Warn("plugin MCP server failed", "plugin", s.plugin, "server", s.name, "err", err)
	}
	c, err := mcp.ConnectWith(cctx, s.cfg, m.cfg.Version, mcp.Options{Token: m.tokenSource(s.cfg)})
	var authErr *mcp.AuthRequiredError
	if errors.As(err, &authErr) {
		m.mu.Lock()
		s.challenge = authErr.Challenge
		if m.cfg.Auth != nil {
			s.status = statusSignIn + ": /plugins login " + s.plugin
			if siblings > 1 {
				s.status += " " + s.name
			}
		} else {
			s.status = "failed: the server needs authorization (set headers for it in the plugin's .mcp.json)"
		}
		m.mu.Unlock()
		m.cfg.Log.Info("plugin MCP server needs sign-in", "plugin", s.plugin, "server", s.name)
		return
	}
	if err != nil {
		fail(err)
		return
	}
	list, err := c.Tools(cctx)
	if err != nil {
		_ = c.Close()
		fail(err)
		return
	}
	var ts []tools.Tool
	var names []string
	for _, t := range list {
		tool := &mcpTool{client: c, remote: t.Name, spec: toolSpec(s.plugin, s.name, siblings, t), readOnly: t.Annotations.ReadOnlyHint}
		if m.cfg.Registry.Has(tool.spec.Name) && !slices.Contains(names, tool.spec.Name) {
			tool.spec.Name = uniqueName(tool.spec.Name, s.plugin+"/"+s.name)
		}
		ts = append(ts, tool)
		names = append(names, tool.spec.Name)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if ctx.Err() != nil { // turned off while connecting
		_ = c.Close()
		return
	}
	s.client, s.tools, s.status = c, names, "ready"
	m.cfg.Registry.Register(ts...)
	m.cfg.Log.Info("plugin MCP server ready", "plugin", s.plugin, "server", s.name, "tools", len(names))
}

func (m *Manager) stopServers(plugin string) {
	m.mu.Lock()
	var stopping []*mcp.Client
	for key, s := range m.servers {
		if s.plugin != plugin {
			continue
		}
		s.cancel()
		if m.cfg.Registry != nil {
			m.cfg.Registry.Unregister(s.tools...)
		}
		if s.client != nil {
			stopping = append(stopping, s.client)
		}
		delete(m.servers, key)
	}
	m.mu.Unlock()
	for _, c := range stopping {
		_ = c.Close()
	}
}

// ---- MCP tools ----

type mcpTool struct {
	client   *mcp.Client
	remote   string
	spec     llmToolSpec
	readOnly bool // the server says the tool only reads
}

// Effect lets permissions treat look-up tools as reads.
func (t *mcpTool) Effect() tools.Effect {
	if t.readOnly {
		return tools.EffectRead
	}
	return tools.EffectExternal
}

func (t *mcpTool) Spec() llmToolSpec { return t.spec }
func (t *mcpTool) Risk() tools.Risk  { return tools.RiskOwner }
func (t *mcpTool) Run(ctx context.Context, call tools.Call) (string, error) {
	return t.client.CallTool(ctx, t.remote, call.Args)
}

var toolChars = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

// toolSpec names a plugin's MCP tool "<plugin>__<tool>", or
// "<plugin>_<server>__<tool>" when the plugin has several servers. Names
// fit the 64-character limit every provider accepts.
func toolSpec(plugin, srv string, siblings int, t mcp.Tool) llmToolSpec {
	prefix := plugin
	if siblings > 1 && srv != plugin {
		prefix += "_" + srv
	}
	name := toolChars.ReplaceAllString(prefix+"__"+t.Name, "_")
	if len(name) > 64 {
		name = uniqueName(name[:55], prefix+t.Name)
	}
	desc := strings.TrimSpace(firstOf(t.Description, t.Title, t.Name))
	if len(desc) > 1500 {
		desc = desc[:1500] + "…"
	}
	schema := t.InputSchema
	var probe map[string]any
	if json.Unmarshal(schema, &probe) != nil || probe == nil {
		schema = json.RawMessage(`{"type":"object","properties":{}}`)
	} else if _, ok := probe["type"]; !ok {
		probe["type"] = "object"
		schema, _ = json.Marshal(probe)
	}
	return llmToolSpec{Name: name, Description: "[plugin " + plugin + "] " + desc, Schema: schema}
}

func uniqueName(base, seed string) string {
	sum := sha1.Sum([]byte(seed)) // #nosec G401 -- only to keep names apart
	if len(base) > 55 {
		base = base[:55]
	}
	return base + "_" + hex.EncodeToString(sum[:])[:8]
}

// ---- skills ----

// roots lists skill folders in precedence order.
func (m *Manager) roots() []skills.Root {
	var roots []skills.Root
	if m.cfg.Workspace != "" {
		roots = append(roots, skills.Root{Dir: filepath.Join(m.cfg.Workspace, "skills"), Source: "workspace"})
	}
	if m.cfg.SharedSkills {
		if home, err := os.UserHomeDir(); err == nil {
			roots = append(roots, skills.Root{Dir: filepath.Join(home, ".agents", "skills"), Source: "shared"})
		}
	}
	for _, d := range m.cfg.SkillDirs {
		roots = append(roots, skills.Root{Dir: expandHome(d), Source: "extra"})
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var names []string
	for name, in := range m.st.Plugins {
		if in.Enabled && m.loaded[name] != nil {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		p := m.loaded[name]
		for _, r := range p.SkillRoots {
			roots = append(roots, skills.Root{Dir: r, Source: "plugin", Plugin: name, PluginRoot: p.Dir})
		}
	}
	return roots
}

// Skills returns every skill found, with its status, sorted by name.
func (m *Manager) Skills() ([]skills.Skill, []skills.Problem) {
	all, problems := skills.Discover(m.roots())
	m.mu.Lock()
	off := slices.Clone(m.st.DisabledSkills)
	m.mu.Unlock()
	for i := range all {
		all[i].Disabled = slices.Contains(off, all[i].Name) || slices.Contains(off, all[i].Ref())
	}
	return all, problems
}

// FindSkill returns a usable skill by name or plugin:name.
func (m *Manager) FindSkill(ref string) (skills.Skill, bool) {
	ref = strings.TrimSpace(strings.TrimPrefix(ref, "/"))
	all, _ := m.Skills()
	for _, s := range all {
		if s.Usable() && (s.Name == ref || s.Ref() == ref) {
			return s, true
		}
	}
	return skills.Skill{}, false
}

// maxCatalog bounds the skill catalog placed in every system prompt.
const maxCatalog = 12_000

// Catalog renders the skills the assistant may choose from, for the
// system prompt, or "" when there are none.
func (m *Manager) Catalog() string {
	all, _ := m.Skills()
	var b strings.Builder
	n := 0
	for _, s := range all {
		if !s.Usable() || !s.ModelInvocable {
			continue
		}
		desc := s.Description
		if len(desc) > 400 {
			desc = desc[:400] + "…"
		}
		entry := fmt.Sprintf("<skill><name>%s</name><description>%s</description></skill>\n", s.Ref(), xmlEscape(desc))
		if b.Len()+len(entry) > maxCatalog {
			fmt.Fprintf(&b, "(more skills are installed: /skills lists them)\n")
			break
		}
		b.WriteString(entry)
		n++
	}
	if n == 0 {
		return ""
	}
	return "When a task matches a skill's description, call skill_load with its name before starting, then follow the instructions it returns. " +
		"Load only skills that fit the task.\n<available_skills>\n" + b.String() + "</available_skills>"
}

// SkillNames lists usable skills' names (the learner avoids duplicating them).
func (m *Manager) SkillNames() []string {
	all, _ := m.Skills()
	var out []string
	for _, s := range all {
		if s.Shadowed == "" {
			out = append(out, s.Name)
		}
	}
	return out
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// skillTool loads a skill's instructions, or one of its bundled files.
func (m *Manager) skillTool() tools.Tool {
	type args struct {
		Name string `json:"name"`
		File string `json:"file"`
	}
	return tools.New("skill_load",
		"Load a skill from <available_skills>: returns its instructions and lists its bundled files. Pass file to read one of those files (e.g. references/guide.md).",
		`{"type":"object","properties":{"name":{"type":"string","description":"the skill's name, as listed"},"file":{"type":"string","description":"optional: a file inside the skill's folder"}},"required":["name"]}`,
		tools.RiskOwner,
		func(_ context.Context, _ tools.Caller, a args) (string, error) {
			s, ok := m.FindSkill(a.Name)
			if !ok {
				return "", fmt.Errorf("no skill named %q is available", a.Name)
			}
			if strings.TrimSpace(a.File) != "" {
				text, err := skills.ReadFile(s, a.File)
				if err != nil {
					return "", err
				}
				if len(text) > 60_000 {
					text = text[:60_000] + "\n…[truncated]"
				}
				return text, nil
			}
			return skills.Activate(s)
		})
}

// SetSkillEnabled turns a skill on or off.
func (m *Manager) SetSkillEnabled(ref string, on bool) error {
	all, _ := m.Skills()
	found := ""
	for _, s := range all {
		if s.Name == ref || s.Ref() == ref {
			found = s.Ref()
			break
		}
	}
	if found == "" {
		return fmt.Errorf("no skill named %q", ref)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.st.DisabledSkills = slices.DeleteFunc(m.st.DisabledSkills, func(x string) bool { return x == ref || x == found })
	if !on {
		m.st.DisabledSkills = append(m.st.DisabledSkills, found)
	}
	return m.saveLocked()
}

// InstallSkills copies the skills found at a source into the workspace's
// skills folder. Existing skills are left alone.
func (m *Manager) InstallSkills(ctx context.Context, from string) (added, skipped []string, err error) {
	if m.cfg.Workspace == "" {
		return nil, nil, errors.New("no workspace is configured")
	}
	src, err := ParseSource(from)
	if err != nil {
		return nil, nil, err
	}
	if src.Kind == "marketplace" {
		return nil, nil, errors.New("to install a plugin from a marketplace use /plugins install " + from)
	}
	stage, err := os.MkdirTemp(m.cfg.Dir, ".skill-")
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = removeAll(stage) }()
	dir := filepath.Join(stage, "src")
	if err := fetch(ctx, src, dir); err != nil {
		return nil, nil, err
	}
	found, problems := skills.Discover([]skills.Root{{Dir: dir}})
	if len(found) == 0 {
		if len(problems) > 0 {
			return nil, nil, fmt.Errorf("%s: %v", problems[0].Path, problems[0].Err)
		}
		return nil, nil, errors.New("no SKILL.md found there")
	}
	dest := filepath.Join(m.cfg.Workspace, "skills")
	for _, s := range found {
		name := s.Name
		if !skills.ValidName(name) {
			name = CleanName(name)
		}
		if s.Shadowed != "" || exists(filepath.Join(dest, name)) {
			skipped = append(skipped, name)
			continue
		}
		if err := copyDir(s.Dir, filepath.Join(dest, name)); err != nil {
			return added, skipped, err
		}
		added = append(added, name)
	}
	return added, skipped, nil
}

// RemoveSkill deletes a workspace skill, keeping a copy in .history.
func (m *Manager) RemoveSkill(name string) error {
	if m.cfg.Workspace == "" || !skills.ValidName(name) && CleanName(name) != name {
		return fmt.Errorf("no skill named %q in the workspace", name)
	}
	dir := filepath.Join(m.cfg.Workspace, "skills", name)
	if !isDir(dir) {
		return fmt.Errorf("no skill named %q in your workspace (skills from plugins go with their plugin; others can be turned off with /skills disable)", name)
	}
	keep := filepath.Join(m.cfg.Workspace, ".history", "skills", name+"-"+time.Now().Format("20060102-150405"))
	if err := os.MkdirAll(filepath.Dir(keep), 0o700); err != nil {
		return err
	}
	return os.Rename(dir, keep)
}
