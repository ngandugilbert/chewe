package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Source is where a plugin, skill or marketplace comes from.
type Source struct {
	Kind   string `json:"kind"`             // local | git | marketplace
	Path   string `json:"path,omitempty"`   // local folder
	URL    string `json:"url,omitempty"`    // git clone URL
	Ref    string `json:"ref,omitempty"`    // branch, tag or commit
	Sub    string `json:"sub,omitempty"`    // folder inside the repository
	Plugin string `json:"plugin,omitempty"` // marketplace: the plugin's name
	Market string `json:"market,omitempty"` // marketplace: its name
}

// String writes the source the way the owner would type it.
func (s Source) String() string {
	switch s.Kind {
	case "local":
		return s.Path
	case "marketplace":
		return s.Plugin + "@" + s.Market
	}
	out := s.URL
	if gh := strings.TrimSuffix(strings.TrimPrefix(s.URL, "https://github.com/"), ".git"); gh != s.URL {
		out = gh
	}
	if s.Sub != "" {
		out += "/" + s.Sub
	}
	if s.Ref != "" {
		out += "#" + s.Ref
	}
	return out
}

var (
	githubShort = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+(/[A-Za-z0-9_./-]+)?$`)
	githubTree  = regexp.MustCompile(`^https://github\.com/([^/]+)/([^/#]+?)(?:\.git)?(?:/(?:tree|blob)/([^/]+)(?:/(.+))?)?/?$`)
	marketRef   = regexp.MustCompile(`^([A-Za-z0-9_.-]+)@([A-Za-z0-9_.-]+)$`)
	commitSHA   = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

// ParseSource reads what the owner typed:
//
//	./my-plugin, ~/code/x, C:\x       a local folder
//	owner/repo[/sub/folder][#ref]     a GitHub repository
//	github:owner/repo                 the same
//	https://github.com/o/r/tree/main/plugins/x
//	https://host/x.git, git@host:x    any git repository
//	name@marketplace                  a plugin from an added marketplace
func ParseSource(s string) (Source, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Source{}, errors.New("no source given")
	}
	if m := marketRef.FindStringSubmatch(s); m != nil {
		return Source{Kind: "marketplace", Plugin: m[1], Market: m[2]}, nil
	}
	if looksLocal(s) {
		p := expandHome(s)
		abs, err := filepath.Abs(p)
		if err != nil {
			return Source{}, err
		}
		if !isDir(abs) {
			return Source{}, fmt.Errorf("no folder at %s", abs)
		}
		return Source{Kind: "local", Path: abs}, nil
	}
	ref := ""
	if i := strings.LastIndexByte(s, '#'); i > 0 {
		s, ref = s[:i], s[i+1:]
	}
	s = strings.TrimPrefix(s, "github:")
	if m := githubTree.FindStringSubmatch(s); m != nil {
		src := Source{Kind: "git", URL: "https://github.com/" + m[1] + "/" + m[2] + ".git", Ref: ref, Sub: m[4]}
		if src.Ref == "" {
			src.Ref = m[3]
		}
		return src, nil
	}
	for _, prefix := range []string{"https://", "http://", "ssh://", "git@", "git://", "file://"} {
		if strings.HasPrefix(s, prefix) {
			return Source{Kind: "git", URL: s, Ref: ref}, nil
		}
	}
	if githubShort.MatchString(s) {
		parts := strings.SplitN(s, "/", 3)
		src := Source{Kind: "git", URL: "https://github.com/" + parts[0] + "/" + strings.TrimSuffix(parts[1], ".git") + ".git", Ref: ref}
		if len(parts) == 3 {
			src.Sub = strings.Trim(parts[2], "/")
		}
		return src, nil
	}
	return Source{}, fmt.Errorf("can't tell what %q is: give a folder, owner/repo, a git URL or name@marketplace", s)
}

func looksLocal(s string) bool {
	if strings.HasPrefix(s, ".") || strings.HasPrefix(s, "~") || strings.HasPrefix(s, "/") || strings.HasPrefix(s, `\`) {
		return true
	}
	if len(s) >= 2 && s[1] == ':' { // a Windows drive
		return true
	}
	return isDir(s) && !strings.Contains(s, "://")
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, strings.TrimPrefix(p, "~"))
	}
	return p
}

// fetch puts a copy of src (local or git) at dest, which must not exist.
func fetch(ctx context.Context, src Source, dest string) error {
	switch src.Kind {
	case "local":
		from := src.Path
		if src.Sub != "" {
			from = filepath.Join(from, filepath.FromSlash(src.Sub))
		}
		return copyDir(from, dest)
	case "git":
		return gitFetch(ctx, src, dest)
	}
	return fmt.Errorf("can't fetch a %s source directly", src.Kind)
}

// gitFetch clones the repository (shallow unless a commit is pinned) and
// keeps the requested folder, without its .git.
func gitFetch(ctx context.Context, src Source, dest string) error {
	if _, err := exec.LookPath("git"); err != nil {
		return errors.New("installing from a repository needs git; install it, or clone the repository yourself and install the folder")
	}
	tmp := dest + ".clone"
	_ = removeAll(tmp)
	defer func() { _ = removeAll(tmp) }()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	run := func(dir string, args ...string) error {
		cmd := exec.CommandContext(ctx, "git", args...) // #nosec G204 -- fixed git subcommands; the URL is the owner's
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0") // fail instead of waiting for a password
		out, err := cmd.CombinedOutput()
		if err != nil {
			msg := strings.TrimSpace(string(out))
			if i := strings.LastIndex(msg, "\n"); i >= 0 {
				msg = msg[i+1:]
			}
			return fmt.Errorf("git %s: %s", args[0], firstOf(msg, err.Error()))
		}
		return nil
	}
	if commitSHA.MatchString(src.Ref) {
		if err := run("", "clone", "--quiet", src.URL, tmp); err != nil {
			return err
		}
		if err := run(tmp, "checkout", "--quiet", src.Ref); err != nil {
			return err
		}
	} else {
		args := []string{"clone", "--quiet", "--depth", "1"}
		if src.Ref != "" {
			args = append(args, "--branch", src.Ref)
		}
		if err := run("", append(args, src.URL, tmp)...); err != nil {
			return err
		}
	}
	from := tmp
	if src.Sub != "" {
		sub := filepath.Clean(filepath.FromSlash(src.Sub))
		if sub == ".." || strings.HasPrefix(sub, ".."+string(filepath.Separator)) || filepath.IsAbs(sub) {
			return fmt.Errorf("folder %q is outside the repository", src.Sub)
		}
		from = filepath.Join(tmp, sub)
		if !isDir(from) {
			return fmt.Errorf("the repository has no folder %s", src.Sub)
		}
	}
	return copyDir(from, dest)
}

// copyDir copies a folder tree, leaving out .git. Symlinks are not followed
// or copied, so a plugin can't point outside its own folder.
func copyDir(from, to string) error {
	if !isDir(from) {
		return fmt.Errorf("no folder at %s", from)
	}
	return filepath.WalkDir(from, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(from, p)
		target := filepath.Join(to, rel)
		switch {
		case d.IsDir():
			if d.Name() == ".git" && p != from {
				return filepath.SkipDir
			}
			return os.MkdirAll(target, 0o700)
		case d.Type()&fs.ModeSymlink != 0, !d.Type().IsRegular():
			return nil
		}
		return copyFile(p, target)
	})
}

func copyFile(from, to string) error {
	in, err := os.Open(from) // #nosec G304 -- copying the plugin the owner chose
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	mode := os.FileMode(0o600)
	if info.Mode()&0o111 != 0 {
		mode = 0o700 // keep scripts runnable
	}
	out, err := os.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode) // #nosec G304 -- inside the plugins folder
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// removeAll deletes a tree, clearing read-only flags that stop Windows from
// deleting git's object files.
func removeAll(p string) error {
	if err := os.RemoveAll(p); err == nil {
		return nil
	}
	_ = filepath.WalkDir(p, func(f string, d fs.DirEntry, err error) error {
		// Chmod follows symlinks, so only real files and folders are
		// touched: a link in a cloned repository must not reach outside.
		if err != nil || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		_ = os.Chmod(f, 0o700) // #nosec G302 G122 -- symlinks skipped above; the tree is ours and about to be deleted
		return nil
	})
	return os.RemoveAll(p)
}

// ---- marketplaces ----

// Marketplace is a catalog of plugins, in Claude Code's format.
type Marketplace struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Owner       json.RawMessage `json:"owner"`
	Metadata    struct {
		Description string `json:"description"`
		PluginRoot  string `json:"pluginRoot"`
	} `json:"metadata"`
	Plugins []MarketEntry `json:"plugins"`

	dir string
}

// MarketEntry is one plugin in a marketplace.
type MarketEntry struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Version     string          `json:"version"`
	Category    string          `json:"category"`
	Source      json.RawMessage `json:"source"`
	Strict      *bool           `json:"strict"`

	raw json.RawMessage
}

// UnmarshalJSON keeps the whole entry, which may carry a plugin's manifest.
func (e *MarketEntry) UnmarshalJSON(b []byte) error {
	type plain MarketEntry
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*e = MarketEntry(p)
	e.raw = append(json.RawMessage(nil), b...)
	return nil
}

var marketplaceFiles = []string{".claude-plugin/marketplace.json", ".chewe-plugin/marketplace.json", "marketplace.json"}

func readMarketplace(dir string) (*Marketplace, error) {
	for _, f := range marketplaceFiles {
		raw, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(f))) // #nosec G304 -- inside the marketplace folder
		if err != nil {
			continue
		}
		var m Marketplace
		if err := json.Unmarshal(stripJSONComments(raw), &m); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		m.dir = dir
		if m.Description == "" {
			m.Description = m.Metadata.Description
		}
		return &m, nil
	}
	return nil, errors.New("not a marketplace: no .claude-plugin/marketplace.json")
}

// Find returns the entry for a plugin.
func (m *Marketplace) Find(name string) (MarketEntry, bool) {
	for _, e := range m.Plugins {
		if strings.EqualFold(e.Name, name) {
			return e, true
		}
	}
	return MarketEntry{}, false
}

// source says where a marketplace entry's plugin lives.
func (m *Marketplace) source(e MarketEntry) (Source, error) {
	var rel string
	if json.Unmarshal(e.Source, &rel) == nil {
		if !strings.HasPrefix(rel, "./") && !strings.HasPrefix(rel, "../") && m.Metadata.PluginRoot != "" {
			rel = filepath.ToSlash(filepath.Join(m.Metadata.PluginRoot, rel))
		}
		full := filepath.Join(m.dir, filepath.FromSlash(strings.TrimPrefix(rel, "./")))
		r, err := filepath.Rel(m.dir, full)
		if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			return Source{}, fmt.Errorf("plugin %s points outside its marketplace", e.Name)
		}
		return Source{Kind: "local", Path: full}, nil
	}
	var o struct {
		Source string `json:"source"`
		Repo   string `json:"repo"`
		URL    string `json:"url"`
		Path   string `json:"path"`
		Ref    string `json:"ref"`
		SHA    string `json:"sha"`
	}
	if err := json.Unmarshal(e.Source, &o); err != nil {
		return Source{}, fmt.Errorf("plugin %s has an unreadable source", e.Name)
	}
	ref := firstOf(o.SHA, o.Ref)
	switch o.Source {
	case "github":
		return Source{Kind: "git", URL: "https://github.com/" + strings.TrimSuffix(o.Repo, ".git") + ".git", Ref: ref, Sub: o.Path}, nil
	case "url", "git":
		return Source{Kind: "git", URL: o.URL, Ref: ref, Sub: o.Path}, nil
	case "git-subdir":
		return Source{Kind: "git", URL: o.URL, Ref: ref, Sub: o.Path}, nil
	}
	return Source{}, fmt.Errorf("plugin %s comes from a %q source, which Chewe can't install (supported: a folder in the marketplace, github, url, git-subdir)", e.Name, o.Source)
}

// writeEntryManifest gives a plugin installed from a marketplace the
// entry's manifest when the plugin has none of its own, or when the entry
// says it is the whole definition (strict: false).
func writeEntryManifest(dir string, e MarketEntry) error {
	hasOwn := false
	for _, mp := range manifestPaths {
		if exists(filepath.Join(dir, filepath.FromSlash(mp))) {
			hasOwn = true
		}
	}
	if hasOwn && (e.Strict == nil || *e.Strict) {
		return nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(e.raw, &fields); err != nil {
		return err
	}
	for _, k := range []string{"source", "strict", "category", "tags"} {
		delete(fields, k)
	}
	b, err := json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dir, ".chewe-plugin"), 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, ".chewe-plugin", "plugin.json"), b, 0o600)
}
