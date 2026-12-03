package plugins

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chewe-ai/chewe/internal/mcp"
	"github.com/chewe-ai/chewe/internal/mcp/mcptest"
	"github.com/chewe-ai/chewe/internal/tools"
)

func TestMain(m *testing.M) {
	mcptest.MaybeServe() // the test binary doubles as a plugin's MCP server
	os.Exit(m.Run())
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// claudePlugin writes a plugin in Claude Code's layout.
func claudePlugin(t *testing.T, dir string) {
	write(t, filepath.Join(dir, ".claude-plugin", "plugin.json"), `{
		"name": "Git-Tools", "version": "1.2.0", "description": "Git helpers",
		"author": {"name": "Ada"}, "hooks": "./hooks/hooks.json"}`)
	write(t, filepath.Join(dir, "skills", "changelog", "SKILL.md"), "---\nname: changelog\ndescription: Write a changelog from commits\n---\nRead ${CLAUDE_PLUGIN_ROOT}/templates/cl.md")
	write(t, filepath.Join(dir, "commands", "commit.md"), "---\ndescription: Commit staged work\nargument-hint: [message]\n---\nCommit with message: $ARGUMENTS (root ${CLAUDE_PLUGIN_ROOT})")
	write(t, filepath.Join(dir, "commands", "pr", "open.md"), "# Open a pull request\nOpen it.")
	write(t, filepath.Join(dir, "agents", "reviewer.md"), "---\nname: reviewer\n---\n")
}

func TestLoadClaudePlugin(t *testing.T) {
	dir := t.TempDir()
	claudePlugin(t, dir)
	exe, _ := os.Executable()
	write(t, filepath.Join(dir, ".mcp.json"), `{"mcpServers": {"Fake": {"command": `+jsonStr(exe)+`, "args": ["${CLAUDE_PLUGIN_ROOT}/x", "${CLAUDE_PLUGIN_DATA}"], "env": {"K": "${CHEWE_TEST_VAR:-fallback}"}}}}`)
	p, err := Load(dir, "", "/data/git-tools")
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "git-tools" || p.Manifest.Version != "1.2.0" || p.Author() != "Ada" || p.ManifestPath != ".claude-plugin/plugin.json" {
		t.Errorf("manifest: name=%q version=%q author=%q path=%q", p.Name, p.Manifest.Version, p.Author(), p.ManifestPath)
	}
	if len(p.SkillRoots) != 1 || !strings.HasSuffix(p.SkillRoots[0], "skills") {
		t.Errorf("skill roots %v", p.SkillRoots)
	}
	var cmds []string
	for _, c := range p.Commands {
		cmds = append(cmds, c.Ref()+"="+c.Description+"|"+c.ArgumentHint)
	}
	if got := strings.Join(cmds, ","); got != "git-tools:commit=Commit staged work|[message],git-tools:pr:open=Open a pull request|" {
		t.Errorf("commands: %s", got)
	}
	s := p.Servers["fake"]
	if s.Args[0] != filepath.Join(dir, "x") && s.Args[0] != dir+"/x" || s.Args[1] != "/data/git-tools" || s.Env["K"] != "fallback" || s.Cwd != dir {
		t.Errorf("server not expanded: %+v", s)
	}
	if strings.Join(p.Unsupported, ",") != "hooks,subagents" {
		t.Errorf("unsupported: %v", p.Unsupported)
	}
}

func TestLoadOpenClawAndInlineManifest(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "openclaw.plugin.json"), `{
		// OpenClaw manifests are JSON5
		"id": "weather", "configSchema": {},
		"skills": ["./extra/skills"], /* trailing comma next */
	}`)
	write(t, filepath.Join(dir, "extra", "skills", "forecast", "SKILL.md"), "---\nname: forecast\ndescription: d\n---\n")
	p, err := Load(dir, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "weather" || len(p.SkillRoots) != 1 || len(p.Commands) != 0 {
		t.Errorf("got %q roots=%v cmds=%v", p.Name, p.SkillRoots, p.Commands)
	}

	dir2 := t.TempDir()
	write(t, filepath.Join(dir2, ".chewe-plugin", "plugin.json"), `{"commands": {"hello": {"content": "Say hi to $1", "description": "greet"}, "file": {"source": "./c/f.md"}},
		"mcpServers": {"web": {"url": "https://example.com/mcp"}}, "skills": "../outside"}`)
	write(t, filepath.Join(dir2, "c", "f.md"), "---\ndescription: from file\n---\nbody")
	p, err = Load(dir2, "fallback", "")
	if err != nil {
		t.Fatal(err)
	}
	if p.Name != "fallback" || len(p.Commands) != 2 || p.Commands[0].Description != "from file" || p.Commands[1].Content != "Say hi to $1" {
		t.Errorf("inline commands: %+v", p.Commands)
	}
	if p.Servers["web"].Transport() != "http" || len(p.Warnings) == 0 {
		t.Errorf("servers %v warnings %v", p.Servers, p.Warnings)
	}
}

func TestParseSource(t *testing.T) {
	local := t.TempDir()
	cases := map[string]Source{
		"anthropics/skills":                          {Kind: "git", URL: "https://github.com/anthropics/skills.git"},
		"anthropics/skills/skills/pdf#v2":            {Kind: "git", URL: "https://github.com/anthropics/skills.git", Sub: "skills/pdf", Ref: "v2"},
		"github:o/r":                                 {Kind: "git", URL: "https://github.com/o/r.git"},
		"https://github.com/o/r/tree/main/plugins/x": {Kind: "git", URL: "https://github.com/o/r.git", Ref: "main", Sub: "plugins/x"},
		"https://github.com/o/r.git":                 {Kind: "git", URL: "https://github.com/o/r.git"},
		"https://gitlab.com/team/plugin.git#dev":     {Kind: "git", URL: "https://gitlab.com/team/plugin.git", Ref: "dev"},
		"git@github.com:o/r.git":                     {Kind: "git", URL: "git@github.com:o/r.git"},
		"commit-commands@claude-plugins-official":    {Kind: "marketplace", Plugin: "commit-commands", Market: "claude-plugins-official"},
		local: {Kind: "local", Path: local},
	}
	for in, want := range cases {
		got, err := ParseSource(in)
		if err != nil || got != want {
			t.Errorf("ParseSource(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "just-a-word", "./does/not/exist"} {
		if _, err := ParseSource(bad); err == nil {
			t.Errorf("ParseSource(%q) should fail", bad)
		}
	}
	if s := (Source{Kind: "git", URL: "https://github.com/o/r.git", Sub: "a", Ref: "v1"}).String(); s != "o/r/a#v1" {
		t.Errorf("String() = %q", s)
	}
}

func newManager(t *testing.T) (*Manager, *tools.Registry, string) {
	t.Helper()
	root := t.TempDir()
	ws := filepath.Join(root, "workspace")
	write(t, filepath.Join(ws, "skills", "weekly-review", "SKILL.md"), "---\nname: weekly-review\ndescription: Plan the week\n---\nSteps")
	reg := tools.NewRegistry(tools.Policy{})
	m, err := New(Config{Dir: filepath.Join(root, "plugins"), Workspace: ws, Registry: reg, Servers: true, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	return m, reg, root
}

var owner = tools.Caller{IsOwner: true}

func TestInstallLocalPluginEndToEnd(t *testing.T) {
	m, reg, root := newManager(t)
	src := filepath.Join(root, "src", "git-tools")
	claudePlugin(t, src)

	inf, err := m.Install(context.Background(), src, false)
	if err != nil {
		t.Fatal(err)
	}
	if inf.Name != "git-tools" || !inf.Enabled || inf.Linked {
		t.Fatalf("info %+v", inf)
	}
	if !strings.HasPrefix(inf.Plugin.Dir, filepath.Join(root, "plugins", "installed")) {
		t.Errorf("not copied: %s", inf.Plugin.Dir)
	}
	if _, err := m.Install(context.Background(), src, false); err == nil {
		t.Error("installing twice should fail")
	}

	// The plugin's skill joins the catalog, with the workspace's own.
	cat := m.Catalog()
	for _, want := range []string{"<name>git-tools:changelog</name>", "<name>weekly-review</name>", "skill_load"} {
		if !strings.Contains(cat, want) {
			t.Errorf("catalog lacks %q:\n%s", want, cat)
		}
	}
	tool, ok := reg.Get("skill_load", owner)
	if !ok {
		t.Fatal("skill_load not registered")
	}
	out, err := tool.Run(context.Background(), tools.Call{Args: json.RawMessage(`{"name":"changelog"}`), Caller: owner})
	if err != nil || !strings.Contains(out, "Read "+inf.Plugin.Dir) {
		t.Errorf("skill_load: %v\n%s", err, out)
	}
	if _, ok := reg.Get("skill_load", tools.Caller{}); ok {
		t.Error("skills must be owner-only")
	}

	// Slash commands: the skill, the plugin command (full and bare name).
	names := map[string]bool{}
	for _, inv := range m.Invocables() {
		names[inv.Name] = true
	}
	for _, want := range []string{"weekly-review", "git-tools:changelog", "git-tools:commit", "git-tools:pr:open"} {
		if !names[want] {
			t.Errorf("invocables lack %s: %v", want, names)
		}
	}
	text, ok := m.Expand("git-tools:commit", "fix typo")
	if !ok || !strings.Contains(text, "Commit with message: fix typo (root "+inf.Plugin.Dir+")") || !strings.HasPrefix(text, "/git-tools:commit fix typo") {
		t.Errorf("command expansion:\n%s", text)
	}
	if _, ok := m.Expand("commit", "x"); !ok {
		t.Error("bare command name should work when unique")
	}
	if text, ok := m.Expand("weekly-review", ""); !ok || !strings.Contains(text, `<skill_content name="weekly-review">`) {
		t.Errorf("skill expansion:\n%s", text)
	}
	if _, ok := m.Expand("nothing-here", ""); ok {
		t.Error("unknown names must not expand")
	}

	// Turning the plugin off puts everything away.
	if err := m.SetEnabled("git-tools", false); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(m.Catalog(), "changelog") {
		t.Error("disabled plugin's skill still in the catalog")
	}
	if _, ok := m.Expand("git-tools:commit", ""); ok {
		t.Error("disabled plugin's command still runs")
	}
	// State survives a restart.
	m2, err := New(Config{Dir: filepath.Join(root, "plugins"), Workspace: filepath.Join(root, "workspace")})
	if err != nil {
		t.Fatal(err)
	}
	if inf, ok := m2.Get("git-tools"); !ok || inf.Enabled {
		t.Errorf("after restart: %+v %v", inf, ok)
	}
	if err := m.Uninstall("git-tools"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(inf.Plugin.Dir); !os.IsNotExist(err) {
		t.Error("files not removed")
	}
	if !strings.Contains(m.PluginsCommand(context.Background(), ""), "No plugins installed") {
		t.Error("list after uninstall")
	}
}

func TestPluginMCPServerToolsComeAndGo(t *testing.T) {
	m, reg, root := newManager(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx)
	src := filepath.Join(root, "src", "fake")
	exe, _ := os.Executable()
	write(t, filepath.Join(src, ".mcp.json"), `{"fake": {"command": `+jsonStr(exe)+`, "env": {"`+mcptest.Env+`": "1", "FAKE_VALUE": "${CLAUDE_PLUGIN_DATA}"}}}`)
	if _, err := m.Install(ctx, src, true); err != nil { // linked: loaded in place
		t.Fatal(err)
	}
	waitFor(t, func() bool { return reg.Has("fake__echo") })
	tool, ok := reg.Get("fake__echo", owner)
	if !ok {
		t.Fatal("tool not offered to the owner")
	}
	if _, ok := reg.Get("fake__echo", tools.Caller{}); ok {
		t.Error("MCP tools must be owner-only")
	}
	out, err := tool.Run(ctx, tools.Call{Args: json.RawMessage(`{"text":"hello"}`), Caller: owner})
	if err != nil || out != "echo: hello" {
		t.Errorf("echo = %q %v", out, err)
	}
	envTool, _ := reg.Get("fake__env", owner)
	if out, _ := envTool.Run(ctx, tools.Call{Caller: owner}); out != filepath.Join(root, "plugins", "data", "fake") {
		t.Errorf("plugin data dir not passed: %q", out)
	}
	info := m.PluginsCommand(ctx, "info fake")
	if !strings.Contains(info, "ready") || !strings.Contains(info, "3 tools") || !strings.Contains(info, "linked") {
		t.Errorf("info:\n%s", info)
	}
	if err := m.SetEnabled("fake", false); err != nil {
		t.Fatal(err)
	}
	if reg.Has("fake__echo") {
		t.Error("tools still registered after disabling")
	}
	if err := m.SetEnabled("fake", true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return reg.Has("fake__echo") })
	if err := m.Uninstall("fake"); err != nil {
		t.Fatal(err)
	}
	if reg.Has("fake__echo") {
		t.Error("tools still registered after uninstall")
	}
	if _, err := os.Stat(src); err != nil {
		t.Error("uninstalling a linked plugin must not delete its folder")
	}
}

func TestMarketplace(t *testing.T) {
	m, _, root := newManager(t)
	mk := filepath.Join(root, "market")
	write(t, filepath.Join(mk, ".claude-plugin", "marketplace.json"), `{
		"name": "team-tools", "owner": {"name": "Team"},
		"metadata": {"pluginRoot": "./plugins"},
		"plugins": [
			{"name": "notes", "source": "notes", "description": "Note taking"},
			{"name": "bare", "source": "./plugins/bare", "strict": false, "description": "Defined here",
			 "commands": {"hi": {"content": "Say hi"}}},
			{"name": "far", "source": {"source": "npm", "package": "x"}},
			{"name": "escape", "source": "../../etc"}
		]}`)
	claudePlugin(t, filepath.Join(mk, "plugins", "notes"))
	write(t, filepath.Join(mk, "plugins", "bare", "README.md"), "no manifest")

	ctx := context.Background()
	if reply := m.PluginsCommand(ctx, "marketplace add "+mk); !strings.Contains(reply, "Added marketplace team-tools (4 plugins)") {
		t.Fatalf("add: %s", reply)
	}
	if reply := m.PluginsCommand(ctx, "browse note"); !strings.Contains(reply, "notes@team-tools") || strings.Contains(reply, "bare@") {
		t.Errorf("browse: %s", reply)
	}
	// A bare name resolves through the marketplaces; the entry's name wins.
	if reply := m.PluginsCommand(ctx, "install notes"); !strings.HasPrefix(reply, "Installed notes.") {
		t.Fatalf("install: %s", reply)
	}
	if inf, _ := m.Get("notes"); inf.Source.String() != "notes@team-tools" {
		t.Errorf("source %s", inf.Source)
	}
	// strict:false: the entry is the manifest.
	if _, err := m.Install(ctx, "bare@team-tools", false); err != nil {
		t.Fatal(err)
	}
	if text, ok := m.Expand("bare:hi", ""); !ok || !strings.Contains(text, "Say hi") {
		t.Errorf("entry-defined command: %q %v", text, ok)
	}
	if _, err := m.Install(ctx, "far@team-tools", false); err == nil || !strings.Contains(err.Error(), "npm") {
		t.Errorf("npm source: %v", err)
	}
	if _, err := m.Install(ctx, "escape@team-tools", false); err == nil {
		t.Error("a source outside the marketplace must be refused")
	}
	// Updating fetches the marketplace again and reinstalls.
	write(t, filepath.Join(mk, "plugins", "notes", "commands", "new.md"), "New command")
	if reply := m.PluginsCommand(ctx, "update notes"); !strings.Contains(reply, "✓ notes updated") {
		t.Fatalf("update: %s", reply)
	}
	if _, ok := m.Expand("notes:new", ""); !ok {
		t.Error("update didn't bring the new command")
	}
	if reply := m.PluginsCommand(ctx, "marketplace remove team-tools"); !strings.Contains(reply, "Removed") {
		t.Errorf("remove: %s", reply)
	}
	if _, ok := m.Get("notes"); !ok {
		t.Error("removing a marketplace must keep its installed plugins")
	}
}

func TestInstallFromGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	m, _, root := newManager(t)
	repo := filepath.Join(root, "repo")
	claudePlugin(t, filepath.Join(repo, "plugins", "git-tools"))
	write(t, filepath.Join(repo, "skills", "pdf", "SKILL.md"), "---\nname: pdf\ndescription: Work with PDFs\n---\nUse pdftotext")
	write(t, filepath.Join(repo, "skills", "weekly-review", "SKILL.md"), "---\nname: weekly-review\ndescription: clash\n---\n")
	for _, args := range [][]string{{"init", "-q", "-b", "main"}, {"add", "."}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", "init"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	url := "file://" + filepath.ToSlash(repo)
	if !strings.HasPrefix(filepath.ToSlash(repo), "/") {
		url = "file:///" + filepath.ToSlash(repo)
	}
	ctx := context.Background()
	// A repository of skills is a plugin too, named after the repository.
	inf, err := m.Install(ctx, url+"#main", false)
	if err != nil {
		t.Fatal(err)
	}
	if inf.Name != "repo" || inf.Source.Ref != "main" {
		t.Errorf("installed %+v", inf)
	}
	if _, ok := m.FindSkill("repo:pdf"); !ok {
		t.Error("the repository's skill isn't available")
	}
	if err := m.Uninstall("repo"); err != nil {
		t.Fatal(err)
	}
	// A sub-folder of a repository, as owner/repo/path would give.
	src := Source{Kind: "git", URL: url, Sub: "plugins/git-tools"}
	dest := filepath.Join(root, "fetched")
	if err := fetch(ctx, src, dest); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dest, ".claude-plugin", "plugin.json")); err != nil {
		t.Error("sub-folder not fetched")
	}
	if _, err := os.Stat(filepath.Join(dest, ".git")); !os.IsNotExist(err) {
		t.Error(".git should not be kept")
	}

	// /skills install copies skills into the workspace, skipping clashes.
	reply := m.SkillsCommand(ctx, "install "+url)
	if !strings.Contains(reply, "Installed changelog, pdf") || !strings.Contains(reply, "Skipped weekly-review") {
		t.Errorf("skills install: %s", reply)
	}
	if _, ok := m.FindSkill("pdf"); !ok {
		t.Error("installed skill not found")
	}
}

func TestSkillsCommand(t *testing.T) {
	m, _, root := newManager(t)
	ctx := context.Background()
	list := m.SkillsCommand(ctx, "")
	if !strings.Contains(list, "Your skills (workspace)") || !strings.Contains(list, "✓ weekly-review") {
		t.Errorf("list:\n%s", list)
	}
	if show := m.SkillsCommand(ctx, "show weekly-review"); !strings.Contains(show, "Plan the week") || !strings.Contains(show, "/weekly-review") {
		t.Errorf("show:\n%s", show)
	}
	if reply := m.SkillsCommand(ctx, "disable weekly-review"); !strings.Contains(reply, "Turned off") {
		t.Errorf("disable: %s", reply)
	}
	if m.Catalog() != "" {
		t.Error("disabled skill still in the catalog")
	}
	if _, ok := m.Expand("weekly-review", ""); ok {
		t.Error("disabled skill still runs")
	}
	if !strings.Contains(m.SkillsCommand(ctx, ""), "[off]") {
		t.Error("list should mark it off")
	}
	_ = m.SkillsCommand(ctx, "enable weekly-review")
	if m.Catalog() == "" {
		t.Error("re-enabled skill missing")
	}

	local := filepath.Join(root, "incoming", "focus")
	write(t, filepath.Join(local, "SKILL.md"), "---\nname: focus\ndescription: Block time\n---\n")
	write(t, filepath.Join(local, "scripts", "block.sh"), "echo")
	if reply := m.SkillsCommand(ctx, "install "+local); !strings.Contains(reply, "Installed focus") {
		t.Fatalf("install: %s", reply)
	}
	if _, err := os.Stat(filepath.Join(root, "workspace", "skills", "focus", "scripts", "block.sh")); err != nil {
		t.Error("bundled files not copied")
	}
	if reply := m.SkillsCommand(ctx, "remove focus"); !strings.Contains(reply, "Removed focus") {
		t.Errorf("remove: %s", reply)
	}
	if _, ok := m.FindSkill("focus"); ok {
		t.Error("removed skill still found")
	}
	kept, _ := filepath.Glob(filepath.Join(root, "workspace", ".history", "skills", "focus-*"))
	if len(kept) != 1 {
		t.Error("no backup kept")
	}
	if reply := m.SkillsCommand(ctx, "remove ../../etc"); !strings.Contains(reply, "Can't") {
		t.Errorf("path in remove: %s", reply)
	}
}

func TestToolNames(t *testing.T) {
	spec := toolSpec("p", "s", 1, mcpToolFixture("get weather!"))
	if spec.Name != "p__get_weather_" {
		t.Errorf("name %q", spec.Name)
	}
	spec = toolSpec("p", "s", 2, mcpToolFixture("x"))
	if spec.Name != "p_s__x" {
		t.Errorf("name with servers %q", spec.Name)
	}
	long := toolSpec(strings.Repeat("p", 40), "s", 1, mcpToolFixture(strings.Repeat("t", 40)))
	if len(long.Name) > 64 {
		t.Errorf("too long: %d", len(long.Name))
	}
	var schema map[string]any
	if json.Unmarshal(spec.Schema, &schema) != nil || schema["type"] != "object" {
		t.Errorf("schema %s", spec.Schema)
	}
}

func mcpToolFixture(name string) mcp.Tool { return mcp.Tool{Name: name, Description: "d"} }

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func jsonStr(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
