// Package skills finds and loads Agent Skills: folders holding a SKILL.md
// (YAML front matter, then Markdown instructions) and, optionally, scripts/,
// references/ and assets/. The format follows the open Agent Skills
// specification (agentskills.io), so skills written for other agents work
// here unchanged, including OpenClaw's gating metadata and Claude Code's
// slash-command fields.
//
// Skills load in three steps, so many can be installed without filling the
// context window: the catalog (name and description) is in every system
// prompt; the body is loaded when a task calls for it; bundled files are read
// only when the body points to them.
package skills

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// FileName is the file that makes a folder a skill.
const FileName = "SKILL.md"

// Root is a folder searched for skills.
type Root struct {
	Dir    string
	Source string // where skills from here come from: workspace, shared, extra, plugin
	Plugin string // the plugin that bundles them, if any
	// PluginRoot is the plugin's folder, for ${CLAUDE_PLUGIN_ROOT} in bodies.
	PluginRoot string
}

// Skill is one discovered skill.
type Skill struct {
	Name         string
	Description  string
	Dir          string // absolute folder holding SKILL.md
	Source       string
	Plugin       string
	PluginRoot   string
	License      string
	Compat       string // compatibility note
	ArgumentHint string
	AllowedTools string // recorded, not enforced: tools are governed by Chewe's own policy
	Learned      bool   // written by the learner
	// UserInvocable skills can be run as /<name> (default true).
	UserInvocable bool
	// ModelInvocable skills appear in the catalog for the assistant to pick
	// (false with disable-model-invocation: true).
	ModelInvocable bool
	Requires       Requirements
	// Unavailable says why the skill can't be used here (missing program,
	// variable or operating system); "" when it can.
	Unavailable string
	// Shadowed names the skill of the same name that takes precedence.
	Shadowed string
	// Disabled skills were turned off by the owner (/skills disable).
	Disabled bool
	// Warnings are problems that did not stop the skill from loading.
	Warnings []string
}

// File is the skill's SKILL.md.
func (s Skill) File() string { return filepath.Join(s.Dir, FileName) }

// Ref is how the skill is addressed: "name", or "plugin:name" for a
// plugin's skill.
func (s Skill) Ref() string {
	if s.Plugin != "" {
		return s.Plugin + ":" + s.Name
	}
	return s.Name
}

// Usable reports whether the skill can be used: available here, not
// shadowed and not turned off.
func (s Skill) Usable() bool { return s.Unavailable == "" && s.Shadowed == "" && !s.Disabled }

// Status describes the skill's state in a few words.
func (s Skill) Status() string {
	switch {
	case s.Disabled:
		return "off"
	case s.Shadowed != "":
		return "hidden by " + s.Shadowed
	case s.Unavailable != "":
		return s.Unavailable
	}
	return "on"
}

// Requirements gate a skill on the host: every program in Bins on PATH, at
// least one of AnyBins, every variable in Env set, and one of OS.
type Requirements struct {
	Bins    []string `json:"bins" yaml:"bins"`
	AnyBins []string `json:"anyBins" yaml:"anyBins"`
	Env     []string `json:"env" yaml:"env"`
	OS      []string `json:"os" yaml:"os"`
}

// Problem is a SKILL.md that could not be loaded.
type Problem struct {
	Path string
	Err  error
}

// Limits on discovery, so a mistaken root (a home folder) stays cheap.
const (
	maxDepth = 5
	maxDirs  = 2000
)

// Discover finds skills under roots. Earlier roots take precedence: a later
// skill with a name already seen is returned with Shadowed set. Skills come
// back sorted by name; unreadable ones are returned as problems.
func Discover(roots []Root) ([]Skill, []Problem) {
	var out []Skill
	var problems []Problem
	seen := map[string]string{} // name -> ref of the winner
	for _, r := range roots {
		found, probs := scan(r)
		problems = append(problems, probs...)
		for _, s := range found {
			if winner, dup := seen[s.Name]; dup {
				s.Shadowed = winner
			} else {
				seen[s.Name] = s.Ref()
			}
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, problems
}

// scan walks one root. A folder with a SKILL.md is a skill and is not
// searched further; hidden folders and node_modules are skipped.
func scan(r Root) ([]Skill, []Problem) {
	info, err := os.Stat(r.Dir)
	if err != nil || !info.IsDir() {
		return nil, nil
	}
	var out []Skill
	var problems []Problem
	dirs := 0
	_ = filepath.WalkDir(r.Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		if p != r.Dir {
			name := d.Name()
			if strings.HasPrefix(name, ".") || name == "node_modules" {
				return filepath.SkipDir
			}
			if rel, _ := filepath.Rel(r.Dir, p); strings.Count(rel, string(filepath.Separator)) >= maxDepth {
				return filepath.SkipDir
			}
		}
		if dirs++; dirs > maxDirs {
			return filepath.SkipAll
		}
		if _, err := os.Stat(filepath.Join(p, FileName)); err != nil {
			return nil
		}
		s, err := Load(p)
		if err != nil {
			problems = append(problems, Problem{Path: filepath.Join(p, FileName), Err: err})
			return filepath.SkipDir
		}
		s.Source, s.Plugin, s.PluginRoot = r.Source, r.Plugin, r.PluginRoot
		out = append(out, s)
		return filepath.SkipDir
	})
	return out, problems
}

// frontMatter is every SKILL.md field Chewe understands. Unknown fields are
// ignored, as the specification asks.
type frontMatter struct {
	Name                   string         `yaml:"name"`
	Description            string         `yaml:"description"`
	License                string         `yaml:"license"`
	Compatibility          string         `yaml:"compatibility"`
	Metadata               map[string]any `yaml:"metadata"`
	AllowedTools           any            `yaml:"allowed-tools"`
	ArgumentHint           any            `yaml:"argument-hint"`
	UserInvocable          *bool          `yaml:"user-invocable"`
	DisableModelInvocation bool           `yaml:"disable-model-invocation"`
	OS                     any            `yaml:"os"`
	Requires               *Requirements  `yaml:"requires"`
	Learned                bool           `yaml:"learned"`
}

var validName = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// ValidName reports whether name follows the specification: 1-64
// lowercase letters, digits and single hyphens, not at either end.
func ValidName(name string) bool { return len(name) <= 64 && validName.MatchString(name) }

// Load reads the skill in dir. It is lenient where the specification allows:
// a name that breaks the naming rules or differs from the folder is a
// warning; a missing description or unparseable front matter is an error.
func Load(dir string) (Skill, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Skill{}, err
	}
	raw, err := readContained(abs, FileName)
	if err != nil {
		return Skill{}, err
	}
	fm, _, err := split(raw)
	if err != nil {
		return Skill{}, err
	}
	s := Skill{
		Name: strings.TrimSpace(fm.Name), Description: oneLine(fm.Description), Dir: abs,
		License: fm.License, Compat: oneLine(fm.Compatibility), ArgumentHint: hint(fm.ArgumentHint),
		AllowedTools: joinAny(fm.AllowedTools), Learned: fm.Learned,
		UserInvocable: fm.UserInvocable == nil || *fm.UserInvocable, ModelInvocable: !fm.DisableModelInvocation,
	}
	folder := filepath.Base(abs)
	if s.Name == "" {
		s.Name = folder
	}
	if !ValidName(s.Name) {
		s.Warnings = append(s.Warnings, fmt.Sprintf("name %q should be lowercase letters, digits and hyphens (at most 64)", s.Name))
	} else if s.Name != folder {
		s.Warnings = append(s.Warnings, fmt.Sprintf("name %q differs from its folder %q", s.Name, folder))
	}
	if s.Description == "" {
		return Skill{}, errors.New("no description: the front matter needs a description saying when to use the skill")
	}
	if len(s.Description) > 1024 {
		s.Warnings = append(s.Warnings, "description is longer than 1024 characters")
	}
	s.Requires = requirements(fm)
	s.Unavailable = s.Requires.Check()
	return s, nil
}

// requirements gathers gating from the front matter: a top-level requires
// and os, or OpenClaw's metadata.openclaw block (also accepted under
// metadata.chewe).
func requirements(fm frontMatter) Requirements {
	var r Requirements
	if fm.Requires != nil {
		r = *fm.Requires
	}
	for _, key := range []string{"chewe", "openclaw"} {
		block, ok := fm.Metadata[key]
		if !ok {
			continue
		}
		if s, isStr := block.(string); isStr { // JSON written as a string
			var m map[string]any
			if json.Unmarshal([]byte(s), &m) != nil {
				continue
			}
			block = m
		}
		m, ok := block.(map[string]any)
		if !ok {
			continue
		}
		if req, ok := m["requires"].(map[string]any); ok {
			r.Bins = append(r.Bins, strs(req["bins"])...)
			r.AnyBins = append(r.AnyBins, strs(req["anyBins"])...)
			r.Env = append(r.Env, strs(req["env"])...)
		}
		r.OS = append(r.OS, strs(m["os"])...)
	}
	r.OS = append(r.OS, strs(fm.OS)...)
	return r
}

// Check returns why the requirements are not met here, or "".
func (r Requirements) Check() string {
	if len(r.OS) > 0 {
		ok := false
		for _, o := range r.OS {
			o = strings.ToLower(strings.TrimSpace(o))
			if o == runtime.GOOS || (o == "macos" && runtime.GOOS == "darwin") || (o == "win32" && runtime.GOOS == "windows") {
				ok = true
			}
		}
		if !ok {
			return "only for " + strings.Join(r.OS, ", ")
		}
	}
	for _, b := range r.Bins {
		if _, err := exec.LookPath(b); err != nil {
			return "needs " + b + " installed"
		}
	}
	if len(r.AnyBins) > 0 {
		found := false
		for _, b := range r.AnyBins {
			if _, err := exec.LookPath(b); err == nil {
				found = true
				break
			}
		}
		if !found {
			return "needs one of " + strings.Join(r.AnyBins, ", ") + " installed"
		}
	}
	for _, e := range r.Env {
		if os.Getenv(e) == "" {
			return "needs " + e + " set"
		}
	}
	return ""
}

// split separates front matter from the body. Front matter that YAML
// rejects is retried with plain values quoted, since descriptions often
// contain an unquoted ": ".
func split(raw string) (frontMatter, string, error) {
	raw = normalize(raw)
	var fm frontMatter
	if !strings.HasPrefix(raw, "---\n") {
		return fm, "", errors.New("no front matter: SKILL.md must start with a --- block holding name and description")
	}
	head, body, ok := strings.Cut(raw[4:], "\n---")
	if !ok {
		return fm, "", errors.New("front matter is not closed with ---")
	}
	if i := strings.IndexByte(body, '\n'); i >= 0 {
		body = body[i+1:]
	} else {
		body = ""
	}
	if err := yaml.Unmarshal([]byte(head), &fm); err != nil {
		fm = frontMatter{}
		if err2 := yaml.Unmarshal([]byte(quotePlain(head)), &fm); err2 != nil {
			return fm, "", fmt.Errorf("front matter: %w", err)
		}
	}
	return fm, strings.TrimSpace(body), nil
}

var plainLine = regexp.MustCompile(`^([A-Za-z][\w-]*):\s+(.*)$`)

// quotePlain quotes top-level "key: value" lines whose plain value holds
// ": " (which YAML reads as a nested mapping), leaving every other line,
// such as booleans and lists, as written.
func quotePlain(head string) string {
	lines := strings.Split(head, "\n")
	for i, l := range lines {
		m := plainLine.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		v := strings.TrimSpace(m[2])
		if v == "" || strings.ContainsAny(v[:1], `"'{[|>&*!`) || !strings.Contains(v, ": ") {
			continue
		}
		lines[i] = m[1] + ": " + strconvQuote(v)
	}
	return strings.Join(lines, "\n")
}

// hint reads argument-hint, which Claude Code commands often write as an
// unquoted YAML list ("argument-hint: [message]").
func hint(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case []any:
		parts := make([]string, 0, len(t))
		for _, x := range t {
			parts = append(parts, fmt.Sprint(x))
		}
		return "[" + strings.Join(parts, " ") + "]"
	}
	return ""
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s) // a JSON string is a valid YAML double-quoted scalar
	return string(b)
}

// Doc is a Markdown file with optional front matter, as used by skills and
// by plugin slash commands (commands/*.md).
type Doc struct {
	Name, Description, ArgumentHint, Model string
	Body                                   string
}

// ParseDoc reads a Markdown document whose front matter is optional. Without
// a description, the first line of the body describes it.
func ParseDoc(raw string) (Doc, error) {
	raw = normalize(raw)
	var d Doc
	if strings.HasPrefix(raw, "---\n") {
		fm, body, err := split(raw)
		if err != nil {
			return d, err
		}
		d = Doc{Name: fm.Name, Description: oneLine(fm.Description), ArgumentHint: hint(fm.ArgumentHint), Body: body}
		d.Model, _ = fm.Metadata["model"].(string)
	} else {
		d.Body = strings.TrimSpace(raw)
	}
	if d.Description == "" {
		for l := range strings.SplitSeq(d.Body, "\n") {
			if l = strings.TrimSpace(strings.TrimLeft(l, "# ")); l != "" {
				d.Description = l
				break
			}
		}
	}
	if len(d.Description) > 160 {
		d.Description = d.Description[:157] + "..."
	}
	return d, nil
}

// Body returns the skill's instructions (SKILL.md without front matter).
func Body(s Skill) (string, error) {
	raw, err := readContained(s.Dir, FileName)
	if err != nil {
		return "", err
	}
	_, body, err := split(raw)
	return body, err
}

// Activate returns the skill's instructions ready for the model: wrapped in
// <skill_content>, with the folder's placeholders resolved and its bundled
// files listed (not read).
func Activate(s Skill) (string, error) {
	body, err := Body(s)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "<skill_content name=%q>\n", s.Ref())
	fmt.Fprintf(&b, "Skill folder: %s\n", s.Dir)
	b.WriteString("Relative paths below are inside that folder: read them with skill_load (name and file), and run scripts from there.\n\n")
	b.WriteString(Resolve(s, body))
	if files := Files(s); len(files) > 0 {
		b.WriteString("\n\n<skill_resources>\n")
		for _, f := range files {
			b.WriteString(f + "\n")
		}
		b.WriteString("</skill_resources>")
	}
	b.WriteString("\n</skill_content>")
	return b.String(), nil
}

// Resolve substitutes the folder placeholders used by skills written for
// other agents: {baseDir} (OpenClaw), ${CLAUDE_SKILL_DIR} and
// ${CLAUDE_PLUGIN_ROOT} (Claude Code), and Chewe's own ${SKILL_DIR}.
func Resolve(s Skill, text string) string {
	root := s.PluginRoot
	if root == "" {
		root = s.Dir
	}
	return strings.NewReplacer(
		"{baseDir}", s.Dir, "${SKILL_DIR}", s.Dir, "${CLAUDE_SKILL_DIR}", s.Dir,
		"${CLAUDE_PLUGIN_ROOT}", root, "${PLUGIN_ROOT}", root,
	).Replace(text)
}

// Files lists the skill's bundled files (relative, slash-separated), up to 100.
func Files(s Skill) []string {
	var out []string
	_ = filepath.WalkDir(s.Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != s.Dir && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules" || d.Name() == "__pycache__") {
				return filepath.SkipDir
			}
			return nil
		}
		rel, _ := filepath.Rel(s.Dir, p)
		if rel == FileName {
			return nil
		}
		if len(out) == 100 {
			return filepath.SkipAll
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	return out
}

// ReadFile reads a file bundled with the skill. The path must stay inside
// the skill's folder; symlinks leading out are refused.
func ReadFile(s Skill, rel string) (string, error) {
	rel = filepath.Clean(filepath.FromSlash(strings.TrimSpace(rel)))
	if rel == "." || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%q is not a file inside the skill", rel)
	}
	return readContained(s.Dir, rel)
}

// maxFile bounds what is read from a skill folder.
const maxFile = 1 << 20

func readContained(dir, rel string) (string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	f, err := root.Open(rel) // os.Root refuses paths and symlinks leading outside dir
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxFile+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxFile {
		return "", fmt.Errorf("%s is larger than %d bytes", rel, maxFile)
	}
	return string(b), nil
}

// Expand fills a command template with what the owner typed after it:
// $ARGUMENTS (all of it), $1…$9 (single words) and ${ARGUMENTS}. When the
// template uses none of them, the arguments are appended.
func Expand(template, args string) string {
	args = strings.TrimSpace(args)
	words := strings.Fields(args)
	used := false
	out := placeholder.ReplaceAllStringFunc(template, func(m string) string {
		used = true
		switch {
		case m == "$ARGUMENTS" || m == "${ARGUMENTS}":
			return args
		default:
			i := int(m[len(m)-1] - '1')
			if i < len(words) {
				return words[i]
			}
			return ""
		}
	})
	if !used && args != "" {
		out += "\n\nARGUMENTS: " + args
	}
	return out
}

var placeholder = regexp.MustCompile(`\$\{ARGUMENTS\}|\$ARGUMENTS|\$[1-9]`)

func strs(v any) []string {
	switch t := v.(type) {
	case string:
		if t == "" {
			return nil
		}
		return strings.FieldsFunc(t, func(r rune) bool { return r == ',' || r == ' ' })
	case []any:
		var out []string
		for _, x := range t {
			if s, ok := x.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func joinAny(v any) string { return strings.Join(strs(v), " ") }

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// normalize drops a byte-order mark and Windows line endings.
func normalize(s string) string {
	return strings.TrimPrefix(strings.ReplaceAll(s, "\r\n", "\n"), string(rune(0xFEFF)))
}
