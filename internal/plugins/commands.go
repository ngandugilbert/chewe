package plugins

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/chewe-ai/chewe/internal/skills"
)

// Invocable is a slash command that skills and plugins add.
type Invocable struct {
	Name string // without the slash
	Args string // argument hint
	Desc string
	Kind string // skill | command
}

// Invocables lists the slash commands skills and plugins add, by name.
func (m *Manager) Invocables() []Invocable {
	var out []Invocable
	all, _ := m.Skills()
	for _, s := range all {
		if s.Usable() && s.UserInvocable {
			out = append(out, Invocable{Name: s.Ref(), Args: s.ArgumentHint, Desc: s.Description, Kind: "skill"})
		}
	}
	for _, c := range m.commands() {
		out = append(out, Invocable{Name: c.Ref(), Args: c.ArgumentHint, Desc: c.Description, Kind: "command"})
	}
	slices.SortFunc(out, func(a, b Invocable) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// commands returns enabled plugins' slash commands.
func (m *Manager) commands() []Command {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Command
	for name, in := range m.st.Plugins {
		if p := m.loaded[name]; in.Enabled && p != nil {
			out = append(out, p.Commands...)
		}
	}
	return out
}

func (m *Manager) findCommand(name string) (Command, *Plugin, bool) {
	cmds := m.commands()
	var bare []Command
	for _, c := range cmds {
		if c.Ref() == name {
			return c, m.plugin(c.Plugin), true
		}
		if c.Name == name {
			bare = append(bare, c)
		}
	}
	if len(bare) == 1 { // "/deploy" for "/ops:deploy" when only one plugin has it
		return bare[0], m.plugin(bare[0].Plugin), true
	}
	return Command{}, nil, false
}

func (m *Manager) plugin(name string) *Plugin {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.loaded[name]
}

// Expand turns "/name args" into the message the assistant gets, when name
// is a skill the owner may run or a plugin command. Skills win over
// commands of the same bare name.
func (m *Manager) Expand(name, args string) (string, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	args = strings.TrimSpace(args)
	typed := strings.TrimSpace("/" + name + " " + args)
	if s, ok := m.FindSkill(name); ok && s.UserInvocable {
		body, err := skills.Activate(s)
		if err != nil {
			return "", false
		}
		req := args
		if req == "" {
			req = "(nothing more: if the skill needs details, ask for them)"
		}
		return fmt.Sprintf("%s\n\nI'm running the %s skill. Follow its instructions for this request.\n\n%s\n\nRequest: %s", typed, s.Ref(), body, req), true
	}
	c, p, ok := m.findCommand(name)
	if !ok {
		return "", false
	}
	body, err := c.Body()
	if err != nil {
		return "", false
	}
	if p != nil {
		body = skills.Resolve(skills.Skill{Dir: p.Dir, PluginRoot: p.Dir}, body)
	}
	// Claude Code runs !`command` lines before sending the prompt. Chewe
	// doesn't run a plugin's shell commands unasked, so the assistant is told
	// to gather that context itself (with its shell tool, when enabled).
	note := ""
	if strings.Contains(body, "!`") {
		note = "\n\n(Lines written !`command` are commands to run first, with your shell tool, to get the context they describe.)"
	}
	return typed + "\n\n" + skills.Expand(body, args) + note, true
}

// ---- /skills ----

// SkillsHelp is the usage of /skills.
const SkillsHelp = `/skills                      list skills
/skills show <name>          what a skill does and where it is
/skills install <source>     add skills from a folder, owner/repo[/folder] or a git URL
/skills remove <name>        delete one of your workspace skills (a copy is kept)
/skills enable|disable <name>`

// SkillsCommand runs /skills and returns the reply.
func (m *Manager) SkillsCommand(ctx context.Context, args string) string {
	sub, rest, _ := strings.Cut(strings.TrimSpace(args), " ")
	rest = strings.TrimSpace(rest)
	switch strings.ToLower(sub) {
	case "", "list", "ls":
		return m.skillList()
	case "show", "info":
		return m.skillShow(rest)
	case "enable", "on", "disable", "off":
		if rest == "" {
			return "Usage: /skills " + sub + " <name>"
		}
		on := sub == "enable" || sub == "on"
		if err := m.SetSkillEnabled(rest, on); err != nil {
			return "Can't: " + err.Error()
		}
		if on {
			return "Turned on " + rest + "."
		}
		return "Turned off " + rest + ". /skills enable " + rest + " brings it back."
	case "install", "add":
		if rest == "" {
			return "Usage: /skills install <folder | owner/repo[/folder] | git URL>"
		}
		ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		added, skipped, err := m.InstallSkills(ctx, rest)
		var b strings.Builder
		if len(added) > 0 {
			fmt.Fprintf(&b, "Installed %s into your workspace skills.", strings.Join(added, ", "))
		}
		if len(skipped) > 0 {
			fmt.Fprintf(&b, " Skipped %s: a skill with that name already exists.", strings.Join(skipped, ", "))
		}
		if err != nil {
			fmt.Fprintf(&b, " Error: %v", err)
		}
		return strings.TrimSpace(b.String())
	case "remove", "rm", "delete", "uninstall":
		if rest == "" {
			return "Usage: /skills remove <name>"
		}
		if err := m.RemoveSkill(rest); err != nil {
			return "Can't: " + err.Error()
		}
		return "Removed " + rest + ". A copy is in the workspace's .history/skills folder."
	case "help":
		return SkillsHelp
	}
	return "Unknown option " + sub + ".\n" + SkillsHelp
}

func (m *Manager) skillList() string {
	all, problems := m.Skills()
	if len(all) == 0 && len(problems) == 0 {
		return "No skills yet. Skills are folders with a SKILL.md. Add some with /skills install <owner/repo>, or ask me to write one for a procedure you repeat."
	}
	var b strings.Builder
	groups := []struct{ title, source string }{
		{"Your skills (workspace)", "workspace"}, {"Shared (~/.agents/skills)", "shared"}, {"Extra folders", "extra"}, {"From plugins", "plugin"},
	}
	for _, g := range groups {
		first := true
		for _, s := range all {
			if s.Source != g.source {
				continue
			}
			if first {
				fmt.Fprintf(&b, "%s\n", g.title)
				first = false
			}
			mark := "✓"
			if !s.Usable() {
				mark = "·"
			}
			desc := s.Description
			if len(desc) > 90 {
				desc = desc[:87] + "..."
			}
			status := ""
			if st := s.Status(); st != "on" {
				status = " [" + st + "]"
			}
			fmt.Fprintf(&b, "  %s %s%s: %s\n", mark, s.Ref(), status, desc)
		}
		if !first {
			b.WriteString("\n")
		}
	}
	if len(problems) > 0 {
		b.WriteString("Couldn't load\n")
		for _, p := range problems {
			fmt.Fprintf(&b, "  %s: %v\n", p.Path, p.Err)
		}
		b.WriteString("\n")
	}
	b.WriteString("I load a skill when a task matches it; run one yourself with /<name>. /skills show <name> for details.")
	return b.String()
}

func (m *Manager) skillShow(name string) string {
	if name == "" {
		return "Usage: /skills show <name>"
	}
	all, _ := m.Skills()
	for _, s := range all {
		if s.Name != name && s.Ref() != name {
			continue
		}
		var b strings.Builder
		fmt.Fprintf(&b, "%s: %s\n\n", s.Ref(), s.Description)
		fmt.Fprintf(&b, "Status:   %s\n", s.Status())
		fmt.Fprintf(&b, "Folder:   %s\n", s.Dir)
		from := s.Source
		if s.Plugin != "" {
			from = "plugin " + s.Plugin
		}
		if s.Learned {
			from += " (learned by me)"
		}
		fmt.Fprintf(&b, "From:     %s\n", from)
		run := "/" + s.Ref()
		if s.ArgumentHint != "" {
			run += " " + s.ArgumentHint
		}
		switch {
		case s.UserInvocable && s.ModelInvocable:
			fmt.Fprintf(&b, "Used:     when a task matches, or run it with %s\n", run)
		case s.UserInvocable:
			fmt.Fprintf(&b, "Used:     only when you run %s\n", run)
		default:
			b.WriteString("Used:     when a task matches (not runnable as a command)\n")
		}
		if s.License != "" {
			fmt.Fprintf(&b, "License:  %s\n", s.License)
		}
		if s.Compat != "" {
			fmt.Fprintf(&b, "Needs:    %s\n", s.Compat)
		}
		if s.AllowedTools != "" {
			fmt.Fprintf(&b, "Asks for: %s (not enforced: my own tool settings apply)\n", s.AllowedTools)
		}
		if files := skills.Files(s); len(files) > 0 {
			if len(files) > 12 {
				files = append(files[:12], fmt.Sprintf("…and %d more", len(files)-12))
			}
			fmt.Fprintf(&b, "Files:    %s\n", strings.Join(files, ", "))
		}
		for _, w := range s.Warnings {
			fmt.Fprintf(&b, "Note:     %s\n", w)
		}
		return strings.TrimRight(b.String(), "\n")
	}
	return "No skill named " + name + ". /skills lists them."
}

// ---- /plugins ----

// PluginsHelp is the usage of /plugins.
const PluginsHelp = `/plugins                              list installed plugins
/plugins info <name>                  what a plugin adds, and its MCP servers
/plugins install <source> [--link]    from a folder, owner/repo[/folder][#ref], a git URL or name@marketplace
/plugins uninstall <name>
/plugins enable|disable <name>
/plugins update [name]                get the latest version (all when no name)
/plugins reload                       re-read plugins from disk and restart their servers
/plugins login <name> [server]        sign in to a plugin's server that asks for it
/plugins logout <name> [server]
/plugins marketplace add <source>     add a plugin catalog (e.g. anthropics/claude-plugins-official)
/plugins marketplace list|remove|update [name]
/plugins browse [marketplace] [search]  plugins you can install`

// PluginsCommand runs /plugins and returns the reply.
func (m *Manager) PluginsCommand(ctx context.Context, args string) string {
	fields := strings.Fields(args)
	sub := ""
	if len(fields) > 0 {
		sub = strings.ToLower(fields[0])
		fields = fields[1:]
	}
	name := ""
	if len(fields) > 0 {
		name = fields[0]
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	switch sub {
	case "", "list", "ls":
		return m.pluginList()
	case "info", "show":
		if name == "" {
			return "Usage: /plugins info <name>"
		}
		return m.pluginInfo(name)
	case "install", "add", "i":
		link := slices.Contains(fields, "--link")
		fields = slices.DeleteFunc(fields, func(f string) bool { return f == "--link" })
		if len(fields) == 0 {
			return "Usage: /plugins install <folder | owner/repo | git URL | name@marketplace> [--link]"
		}
		from := strings.Join(fields, " ")
		if !strings.ContainsAny(from, "@/\\.:~") { // a bare name: look it up in the marketplaces
			ref, err := m.ResolvePlugin(from)
			if err != nil {
				return "Can't install " + from + ": " + err.Error()
			}
			from = ref
		}
		inf, err := m.Install(ctx, from, link)
		if err != nil {
			return "Can't install " + from + ": " + err.Error()
		}
		return "Installed " + inf.Name + ".\n\n" + m.pluginInfo(inf.Name)
	case "uninstall", "remove", "rm", "delete":
		if name == "" {
			return "Usage: /plugins uninstall <name>"
		}
		if err := m.Uninstall(name); err != nil {
			return "Can't: " + err.Error()
		}
		return "Uninstalled " + name + "."
	case "enable", "on", "disable", "off":
		if name == "" {
			return "Usage: /plugins " + sub + " <name>"
		}
		on := sub == "enable" || sub == "on"
		if err := m.SetEnabled(name, on); err != nil {
			return "Can't: " + err.Error()
		}
		if on {
			return "Turned on " + name + "."
		}
		return "Turned off " + name + ": its skills, commands and tools are put away until /plugins enable " + name + "."
	case "update", "upgrade":
		names := []string{name}
		if name == "" {
			names = nil
			for _, inf := range m.List() {
				names = append(names, inf.Name)
			}
			if len(names) == 0 {
				return "No plugins are installed."
			}
		}
		var b strings.Builder
		for _, n := range names {
			if err := m.Update(ctx, n); err != nil {
				fmt.Fprintf(&b, "✗ %s: %v\n", n, err)
			} else {
				fmt.Fprintf(&b, "✓ %s updated\n", n)
			}
		}
		return strings.TrimSpace(b.String())
	case "login", "signin", "auth":
		return m.loginCommand(ctx, fields)
	case "logout", "signout":
		return m.logoutCommand(fields)
	case "reload":
		m.Reload()
		return fmt.Sprintf("Reloaded %d plugin(s). MCP servers are restarting; /plugins shows their status.", len(m.List()))
	case "marketplace", "marketplaces", "market":
		return m.marketCommand(ctx, fields)
	case "browse", "search", "available":
		return m.browse(fields)
	case "help":
		return PluginsHelp
	}
	return "Unknown option " + sub + ".\n" + PluginsHelp
}

func (m *Manager) pluginList() string {
	list := m.List()
	if len(list) == 0 {
		msg := "No plugins installed. /plugins install <owner/repo> adds one"
		if len(m.Marketplaces()) > 0 {
			msg += ", or /plugins browse to see what your marketplaces offer."
		} else {
			msg += "; /plugins marketplace add <owner/repo> adds a catalog to browse."
		}
		return msg
	}
	var b strings.Builder
	b.WriteString("Plugins\n")
	for _, inf := range list {
		mark, state := "✓", ""
		switch {
		case inf.Err != nil:
			mark, state = "✗", " [doesn't load: "+inf.Err.Error()+"]"
		case !inf.Enabled:
			mark, state = "·", " [off]"
		}
		fmt.Fprintf(&b, "  %s %s%s%s: %s\n", mark, inf.Name, version(inf), state, summary(inf))
	}
	b.WriteString("\n/plugins info <name> for details · /plugins help for every option")
	return b.String()
}

func version(inf Info) string {
	if inf.Plugin != nil && inf.Plugin.Manifest.Version != "" {
		return " " + inf.Plugin.Manifest.Version
	}
	return ""
}

// summary says what a plugin adds, briefly.
func summary(inf Info) string {
	p := inf.Plugin
	if p == nil {
		return inf.Source.String()
	}
	nSkills := 0
	if found, _ := skills.Discover(rootsOf(p)); len(found) > 0 {
		nSkills = len(found)
	}
	var parts []string
	if nSkills > 0 {
		parts = append(parts, plural(nSkills, "skill"))
	}
	if n := len(p.Commands); n > 0 {
		parts = append(parts, plural(n, "command"))
	}
	if n := len(p.Servers); n > 0 {
		tools := 0
		for _, s := range inf.Servers {
			tools += len(s.Tools)
		}
		srv := plural(n, "MCP server")
		if tools > 0 {
			srv += fmt.Sprintf(" (%s)", plural(tools, "tool"))
		}
		parts = append(parts, srv)
	}
	if len(parts) == 0 {
		parts = append(parts, "nothing Chewe can use")
	}
	desc := strings.Join(parts, ", ")
	if d := p.Manifest.Description; d != "" {
		if len(d) > 70 {
			d = d[:67] + "..."
		}
		desc = d + " (" + desc + ")"
	}
	return desc
}

func rootsOf(p *Plugin) []skills.Root {
	var roots []skills.Root
	for _, r := range p.SkillRoots {
		roots = append(roots, skills.Root{Dir: r, Source: "plugin", Plugin: p.Name, PluginRoot: p.Dir})
	}
	return roots
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func (m *Manager) pluginInfo(name string) string {
	inf, ok := m.Get(name)
	if !ok {
		return "No plugin named " + name + " is installed. /plugins lists them."
	}
	var b strings.Builder
	p := inf.Plugin
	title := name
	if p != nil {
		title = p.Label() + version(inf)
	}
	fmt.Fprintf(&b, "%s\n", title)
	if p != nil && p.Manifest.Description != "" {
		fmt.Fprintf(&b, "%s\n", p.Manifest.Description)
	}
	b.WriteString("\n")
	state := "on"
	if !inf.Enabled {
		state = "off"
	}
	fmt.Fprintf(&b, "Status:   %s\n", state)
	src := inf.Source.String()
	if inf.Linked {
		src += " (linked: edits show after /plugins reload)"
	}
	fmt.Fprintf(&b, "Source:   %s\n", src)
	if inf.Err != nil {
		fmt.Fprintf(&b, "Problem:  %v\n", inf.Err)
		return strings.TrimRight(b.String(), "\n")
	}
	fmt.Fprintf(&b, "Folder:   %s\n", p.Dir)
	if a := p.Author(); a != "" {
		fmt.Fprintf(&b, "Author:   %s\n", a)
	}
	if p.Manifest.Homepage != "" {
		fmt.Fprintf(&b, "Homepage: %s\n", p.Manifest.Homepage)
	}
	if found, _ := skills.Discover(rootsOf(p)); len(found) > 0 {
		var names []string
		for _, s := range found {
			names = append(names, s.Name)
		}
		fmt.Fprintf(&b, "Skills:   %s\n", strings.Join(names, ", "))
	}
	if len(p.Commands) > 0 {
		var names []string
		for _, c := range p.Commands {
			names = append(names, "/"+c.Ref())
		}
		fmt.Fprintf(&b, "Commands: %s\n", strings.Join(names, ", "))
	}
	for _, s := range inf.Servers {
		fmt.Fprintf(&b, "MCP:      %s runs %s (%s)", s.Name, s.Runs, s.Status)
		if len(s.Tools) > 0 {
			fmt.Fprintf(&b, ": %s", plural(len(s.Tools), "tool"))
		}
		b.WriteString("\n")
	}
	if len(p.Unsupported) > 0 {
		fmt.Fprintf(&b, "Not used: %s (Chewe doesn't run these)\n", strings.Join(p.Unsupported, ", "))
	}
	for _, w := range p.Warnings {
		fmt.Fprintf(&b, "Note:     %s\n", w)
	}
	return strings.TrimRight(b.String(), "\n")
}

func (m *Manager) marketCommand(ctx context.Context, fields []string) string {
	sub, name := "list", ""
	if len(fields) > 0 {
		sub = strings.ToLower(fields[0])
	}
	if len(fields) > 1 {
		name = strings.Join(fields[1:], " ")
	}
	switch sub {
	case "list", "ls":
		list := m.Marketplaces()
		if len(list) == 0 {
			return "No marketplaces added. /plugins marketplace add <owner/repo> adds one, e.g. anthropics/claude-plugins-official."
		}
		var b strings.Builder
		b.WriteString("Marketplaces\n")
		for _, mk := range list {
			if mk.Err != nil {
				fmt.Fprintf(&b, "  ✗ %s: %v\n", mk.Name, mk.Err)
				continue
			}
			fmt.Fprintf(&b, "  %s: %s (%s) from %s\n", mk.Name, firstOf(mk.Description, "no description"), plural(len(mk.Plugins), "plugin"), mk.Source.String())
		}
		b.WriteString("\n/plugins browse <marketplace> lists what's in one.")
		return b.String()
	case "add":
		if name == "" {
			return "Usage: /plugins marketplace add <folder | owner/repo | git URL>"
		}
		mk, err := m.AddMarketplace(ctx, name)
		if err != nil {
			return "Can't add " + name + ": " + err.Error()
		}
		return fmt.Sprintf("Added marketplace %s (%s). /plugins browse %s lists them; /plugins install <plugin>@%s installs one.",
			mk.Name, plural(len(mk.Plugins), "plugin"), mk.Name, mk.Name)
	case "remove", "rm":
		if name == "" {
			return "Usage: /plugins marketplace remove <name>"
		}
		if err := m.RemoveMarketplace(name); err != nil {
			return "Can't: " + err.Error()
		}
		return "Removed marketplace " + name + ". Plugins installed from it stay installed."
	case "update", "refresh":
		names := []string{name}
		if name == "" {
			names = nil
			for _, mk := range m.Marketplaces() {
				names = append(names, mk.Name)
			}
		}
		var b strings.Builder
		for _, n := range names {
			if err := m.UpdateMarketplace(ctx, n); err != nil {
				fmt.Fprintf(&b, "✗ %s: %v\n", n, err)
			} else {
				fmt.Fprintf(&b, "✓ %s refreshed\n", n)
			}
		}
		return firstOf(strings.TrimSpace(b.String()), "No marketplaces added.")
	}
	return "Usage: /plugins marketplace add|list|remove|update"
}

func (m *Manager) browse(fields []string) string {
	markets := m.Marketplaces()
	if len(markets) == 0 {
		return "No marketplaces added. /plugins marketplace add <owner/repo> adds a catalog, e.g. anthropics/claude-plugins-official."
	}
	query := strings.ToLower(strings.Join(fields, " "))
	for _, mk := range markets { // "/plugins browse <marketplace> [query]"
		if len(fields) > 0 && strings.EqualFold(fields[0], mk.Name) {
			markets = []MarketInfo{mk}
			query = strings.ToLower(strings.Join(fields[1:], " "))
			break
		}
	}
	installed := map[string]bool{}
	for _, inf := range m.List() {
		installed[inf.Name] = true
	}
	var b strings.Builder
	shown := 0
	for _, mk := range markets {
		for _, e := range mk.Plugins {
			text := strings.ToLower(e.Name + " " + e.Description + " " + e.Category)
			if query != "" && !strings.Contains(text, query) {
				continue
			}
			if shown == 60 {
				b.WriteString("…more: add words to narrow it down\n")
				break
			}
			mark := " "
			if installed[CleanName(e.Name)] {
				mark = "✓"
			}
			desc := e.Description
			if len(desc) > 80 {
				desc = desc[:77] + "..."
			}
			fmt.Fprintf(&b, "%s %s@%s: %s\n", mark, e.Name, mk.Name, desc)
			shown++
		}
	}
	if shown == 0 {
		return "Nothing matches " + query + "."
	}
	b.WriteString("\n/plugins install <name>@<marketplace> installs one (✓ = installed).")
	return b.String()
}
