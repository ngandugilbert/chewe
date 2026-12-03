// Package plugins installs and runs plugins, and brings every skill source
// together: the owner's workspace skills, skills shared with other agents
// (~/.agents/skills), extra folders from the config, and the skills that
// plugins bundle.
//
// A plugin is a folder (usually a git repository) that adds any of:
//
//	skills/<name>/SKILL.md   skills (Agent Skills format)
//	commands/*.md            slash commands: /<plugin>:<name>, with $ARGUMENTS
//	.mcp.json                MCP servers, whose tools the assistant can use
//
// Plugins built for Claude Code (.claude-plugin/plugin.json), Codex
// (.codex-plugin), Cursor (.cursor-plugin) and OpenClaw
// (openclaw.plugin.json) load as they are; Chewe's own manifest is
// .chewe-plugin/plugin.json and every field is optional. Parts Chewe has no
// equivalent for (hooks, subagents, LSP servers, output styles) are listed
// as unsupported rather than silently dropped.
//
// Plugins come from a local folder, a git URL, a GitHub repository
// (owner/repo, optionally /sub/folder and #ref) or a marketplace
// (name@marketplace), the catalog format Claude Code uses
// (.claude-plugin/marketplace.json).
package plugins

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/chewe-ai/chewe/internal/mcp"
	"github.com/chewe-ai/chewe/internal/skills"
)

// manifestPaths are where a plugin's manifest may be, first match wins.
var manifestPaths = []string{
	".chewe-plugin/plugin.json",
	".claude-plugin/plugin.json",
	".codex-plugin/plugin.json",
	".cursor-plugin/plugin.json",
	"openclaw.plugin.json",
	"plugin.json",
}

// Manifest is the union of the plugin manifest formats Chewe reads.
type Manifest struct {
	Name        string          `json:"name"`
	ID          string          `json:"id"` // OpenClaw
	DisplayName string          `json:"displayName"`
	Version     string          `json:"version"`
	Description string          `json:"description"`
	Author      json.RawMessage `json:"author"`
	Homepage    string          `json:"homepage"`
	Repository  json.RawMessage `json:"repository"`
	License     string          `json:"license"`
	Keywords    []string        `json:"keywords"`

	Skills       json.RawMessage `json:"skills"`
	Commands     json.RawMessage `json:"commands"`
	McpServers   json.RawMessage `json:"mcpServers"`
	Agents       json.RawMessage `json:"agents"`
	Hooks        json.RawMessage `json:"hooks"`
	LspServers   json.RawMessage `json:"lspServers"`
	OutputStyles json.RawMessage `json:"outputStyles"`
}

// Plugin is a loaded plugin: what it is and what it adds.
type Plugin struct {
	Name         string
	Dir          string // absolute
	Manifest     Manifest
	ManifestPath string // relative to Dir; "" when the plugin has none

	SkillRoots []string // folders searched for its skills
	Commands   []Command
	Servers    map[string]mcp.Server
	// Unsupported lists parts the plugin has that Chewe doesn't run.
	Unsupported []string
	Warnings    []string
}

// Command is a plugin's slash command.
type Command struct {
	Plugin       string
	Name         string // without the plugin prefix; folders become "a:b"
	Description  string
	ArgumentHint string
	File         string // absolute path, or "" for inline content
	Content      string // inline body from the manifest
}

// Ref is the command's full name: plugin:name.
func (c Command) Ref() string { return c.Plugin + ":" + c.Name }

// Body returns the command's prompt template.
func (c Command) Body() (string, error) {
	if c.File == "" {
		return c.Content, nil
	}
	raw, err := os.ReadFile(c.File) // #nosec G304 -- a command file inside an installed plugin
	if err != nil {
		return "", err
	}
	d, err := skills.ParseDoc(string(raw))
	if err != nil {
		return "", err
	}
	return d.Body, nil
}

var nameChars = regexp.MustCompile(`[^a-z0-9._-]+`)

// CleanName turns a plugin or marketplace name into a safe folder name.
func CleanName(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = nameChars.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-.")
	if len(s) > 64 {
		s = s[:64]
	}
	return s
}

// Load reads the plugin in dir. fallbackName names it when the manifest
// doesn't; dataDir is its persistent data folder (${CLAUDE_PLUGIN_DATA}).
func Load(dir, fallbackName, dataDir string) (*Plugin, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stat(abs); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("%s is not a folder", dir)
	}
	p := &Plugin{Dir: abs, Servers: map[string]mcp.Server{}}
	for _, mp := range manifestPaths {
		raw, err := os.ReadFile(filepath.Join(abs, filepath.FromSlash(mp))) // #nosec G304 -- inside the plugin folder
		if err != nil {
			continue
		}
		if err := json.Unmarshal(stripJSONComments(raw), &p.Manifest); err != nil {
			return nil, fmt.Errorf("%s: %w", mp, err)
		}
		p.ManifestPath = mp
		break
	}
	p.Name = CleanName(firstOf(p.Manifest.Name, p.Manifest.ID, fallbackName, filepath.Base(abs)))
	if p.Name == "" {
		return nil, fmt.Errorf("%s: the plugin has no usable name", dir)
	}

	p.loadSkills()
	p.loadCommands()
	p.loadServers(dataDir)
	p.findUnsupported()
	if len(p.SkillRoots) == 0 && len(p.Commands) == 0 && len(p.Servers) == 0 {
		p.Warnings = append(p.Warnings, "it adds no skills, commands or MCP servers that Chewe can use")
	}
	return p, nil
}

// Label is the plugin's display name.
func (p *Plugin) Label() string { return firstOf(p.Manifest.DisplayName, p.Name) }

// Author returns the manifest's author, whether a string or {"name": …}.
func (p *Plugin) Author() string {
	var s string
	if json.Unmarshal(p.Manifest.Author, &s) == nil {
		return s
	}
	var o struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(p.Manifest.Author, &o)
	return o.Name
}

// inside resolves a manifest path ("./x") and checks it stays in the plugin.
func (p *Plugin) inside(rel string) (string, bool) {
	full := filepath.Join(p.Dir, filepath.FromSlash(strings.TrimPrefix(rel, "./")))
	r, err := filepath.Rel(p.Dir, full)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		p.Warnings = append(p.Warnings, fmt.Sprintf("path %q leaves the plugin folder; ignored", rel))
		return "", false
	}
	return full, true
}

// loadSkills finds skill folders: skills/ (always), any paths the manifest
// adds, and the plugin folder itself when it is a single skill.
func (p *Plugin) loadSkills() {
	var roots []string
	if exists(filepath.Join(p.Dir, skills.FileName)) {
		roots = append(roots, p.Dir)
	}
	if isDir(filepath.Join(p.Dir, "skills")) {
		roots = append(roots, filepath.Join(p.Dir, "skills"))
	}
	for _, rel := range pathList(p.Manifest.Skills) {
		if full, ok := p.inside(rel); ok && isDir(full) && !contains(roots, full) {
			roots = append(roots, full)
		}
	}
	p.SkillRoots = roots
}

// loadCommands reads commands/*.md, or what the manifest's "commands"
// names instead: paths to files or folders, or an object of inline
// commands ({"name": {"source": "./x.md"} | {"content": "…"}}).
func (p *Plugin) loadCommands() {
	var inline map[string]struct {
		Source       string `json:"source"`
		Content      string `json:"content"`
		Description  string `json:"description"`
		ArgumentHint string `json:"argumentHint"`
	}
	if len(p.Manifest.Commands) > 0 && json.Unmarshal(p.Manifest.Commands, &inline) == nil && inline != nil {
		for name, c := range inline {
			cmd := Command{Plugin: p.Name, Name: CleanName(name), Description: c.Description, ArgumentHint: c.ArgumentHint, Content: c.Content}
			if c.Source != "" {
				full, ok := p.inside(c.Source)
				if !ok || !exists(full) {
					continue
				}
				cmd.File = full
				cmd.fillFromFile()
				if c.Description != "" {
					cmd.Description = c.Description
				}
			}
			p.Commands = append(p.Commands, cmd)
		}
	} else {
		paths := pathList(p.Manifest.Commands)
		if paths == nil {
			paths = []string{"./commands"}
		}
		for _, rel := range paths {
			full, ok := p.inside(rel)
			if !ok {
				continue
			}
			p.Commands = append(p.Commands, commandFiles(p.Name, full)...)
		}
	}
	sort.Slice(p.Commands, func(i, j int) bool { return p.Commands[i].Name < p.Commands[j].Name })
}

// commandFiles reads the commands in a .md file or a folder of them.
// Subfolders become name segments: commands/db/migrate.md is "db:migrate".
func commandFiles(plugin, path string) []Command {
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	var out []Command
	add := func(file, name string) {
		c := Command{Plugin: plugin, Name: name, File: file}
		c.fillFromFile()
		out = append(out, c)
	}
	if !info.IsDir() {
		if strings.HasSuffix(path, ".md") {
			add(path, CleanName(strings.TrimSuffix(filepath.Base(path), ".md")))
		}
		return out
	}
	_ = filepath.WalkDir(path, func(f string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(f, ".md") {
			return nil
		}
		rel, _ := filepath.Rel(path, f)
		parts := strings.Split(filepath.ToSlash(strings.TrimSuffix(rel, ".md")), "/")
		for i := range parts {
			parts[i] = CleanName(parts[i])
		}
		add(f, strings.Join(parts, ":"))
		return nil
	})
	return out
}

func (c *Command) fillFromFile() {
	raw, err := os.ReadFile(c.File) // #nosec G304 -- a command file inside an installed plugin
	if err != nil {
		return
	}
	if d, err := skills.ParseDoc(string(raw)); err == nil {
		c.Description, c.ArgumentHint = d.Description, d.ArgumentHint
	}
}

// loadServers reads MCP servers from .mcp.json and the manifest's
// mcpServers (a path to such a file, or the servers inline).
func (p *Plugin) loadServers(dataDir string) {
	var sources []json.RawMessage
	if raw, err := os.ReadFile(filepath.Join(p.Dir, ".mcp.json")); err == nil { // #nosec G304 -- inside the plugin folder
		sources = append(sources, raw)
	}
	if m := p.Manifest.McpServers; len(m) > 0 {
		var path string
		if json.Unmarshal(m, &path) == nil {
			if full, ok := p.inside(path); ok {
				if raw, err := os.ReadFile(full); err == nil { // #nosec G304 -- inside the plugin folder
					sources = append(sources, raw)
				}
			}
		} else {
			sources = append(sources, m)
		}
	}
	vars := map[string]string{
		"CLAUDE_PLUGIN_ROOT": p.Dir, "PLUGIN_ROOT": p.Dir, "CHEWE_PLUGIN_ROOT": p.Dir,
		"CLAUDE_PLUGIN_DATA": dataDir, "PLUGIN_DATA": dataDir, "CHEWE_PLUGIN_DATA": dataDir,
	}
	for _, raw := range sources {
		var wrapped struct {
			McpServers map[string]mcp.Server `json:"mcpServers"`
		}
		servers := map[string]mcp.Server{}
		if json.Unmarshal(stripJSONComments(raw), &wrapped) == nil && wrapped.McpServers != nil {
			servers = wrapped.McpServers
		} else if err := json.Unmarshal(stripJSONComments(raw), &servers); err != nil {
			p.Warnings = append(p.Warnings, "MCP server config is unreadable: "+err.Error())
			continue
		}
		for name, s := range servers {
			s = expandServer(s, vars)
			if s.Cwd == "" && s.Transport() == "stdio" {
				s.Cwd = p.Dir
			}
			if s.Transport() == "" {
				p.Warnings = append(p.Warnings, fmt.Sprintf("MCP server %q has neither a command nor a url", name))
				continue
			}
			p.Servers[CleanName(name)] = s
		}
	}
}

// findUnsupported notes plugin parts Chewe doesn't run.
func (p *Plugin) findUnsupported() {
	check := func(label string, manifest json.RawMessage, paths ...string) {
		has := len(manifest) > 0
		for _, rel := range paths {
			has = has || exists(filepath.Join(p.Dir, filepath.FromSlash(rel)))
		}
		if has {
			p.Unsupported = append(p.Unsupported, label)
		}
	}
	check("hooks", p.Manifest.Hooks, "hooks/hooks.json")
	check("subagents", p.Manifest.Agents, "agents")
	check("LSP servers", p.Manifest.LspServers, ".lsp.json")
	check("output styles", p.Manifest.OutputStyles, "output-styles")
}

var varRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)(?::-([^}]*))?\}`)

// expandServer resolves ${VAR} and ${VAR:-default} in a server's settings:
// plugin variables first, then the environment.
func expandServer(s mcp.Server, vars map[string]string) mcp.Server {
	ex := func(v string) string {
		return varRef.ReplaceAllStringFunc(v, func(m string) string {
			sub := varRef.FindStringSubmatch(m)
			if val, ok := vars[sub[1]]; ok {
				return val
			}
			if val := os.Getenv(sub[1]); val != "" {
				return val
			}
			return sub[2]
		})
	}
	s.Command, s.URL, s.Cwd = ex(s.Command), ex(s.URL), ex(s.Cwd)
	args := make([]string, len(s.Args))
	for i, a := range s.Args {
		args[i] = ex(a)
	}
	s.Args = args
	env := map[string]string{}
	for k, v := range s.Env {
		env[k] = ex(v)
	}
	s.Env = env
	headers := map[string]string{}
	for k, v := range s.Headers {
		headers[k] = ex(v)
	}
	s.Headers = headers
	if s.OAuth != nil {
		o := *s.OAuth // client secrets often come from ${ENV}
		o.ClientID, o.ClientSecret, o.Scopes = ex(o.ClientID), ex(o.ClientSecret), ex(o.Scopes)
		o.AuthServerMetadataURL = ex(o.AuthServerMetadataURL)
		s.OAuth = &o
	}
	return s
}

// pathList reads a manifest field that is a path or a list of paths.
func pathList(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return []string{one}
	}
	var many []string
	if json.Unmarshal(raw, &many) == nil {
		return many
	}
	return nil
}

// stripJSONComments removes // and /* */ comments outside strings, so
// JSON5-ish manifests (OpenClaw) parse; trailing commas are also dropped.
func stripJSONComments(b []byte) []byte {
	var out []byte
	inStr, esc := false, false
	for i := 0; i < len(b); i++ {
		c := b[i]
		if inStr {
			out = append(out, c)
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch {
		case c == '"':
			inStr = true
			out = append(out, c)
		case c == '/' && i+1 < len(b) && b[i+1] == '/':
			for i < len(b) && b[i] != '\n' {
				i++
			}
			out = append(out, '\n')
		case c == '/' && i+1 < len(b) && b[i+1] == '*':
			i += 2
			for i+1 < len(b) && (b[i] != '*' || b[i+1] != '/') {
				i++
			}
			i++
		case c == '}' || c == ']':
			j := len(out) - 1
			for j >= 0 && (out[j] == ' ' || out[j] == '\n' || out[j] == '\r' || out[j] == '\t') {
				j--
			}
			if j >= 0 && out[j] == ',' {
				out = append(out[:j], out[j+1:]...)
			}
			out = append(out, c)
		default:
			out = append(out, c)
		}
	}
	return out
}

func firstOf(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
