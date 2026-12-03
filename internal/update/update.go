// Package update finds out whether a newer Chewe release exists and how to
// install it. It reads GitHub's releases feed at most once a day (the answer
// is cached), never downloads anything itself, and stays quiet on development
// builds or when CHEWE_NO_UPDATE_CHECK is set.
package update

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Repo is where releases are published.
const Repo = "ngandugilbert/chewe"

// CacheFor is how long a check's answer is reused.
const CacheFor = 24 * time.Hour

// Release is a published version.
type Release struct {
	Version string `json:"version"` // tag, e.g. v0.2.0
	URL     string `json:"url"`     // its release page
}

// Checker looks up the newest release that fits the running version: stable
// releases for a stable build, pre-releases too for a pre-release build.
type Checker struct {
	Current   string       // the running version, e.g. 0.1.0-rc.1 or v0.1.0
	CacheFile string       // where the last answer is kept ("" = no cache)
	Client    *http.Client // default: 10s timeout
	Base      string       // default https://github.com (tests)
	Now       func() time.Time
}

// NewChecker checks for current with the answer cached in the user's cache folder.
func NewChecker(current string) *Checker {
	c := &Checker{Current: current}
	if dir, err := os.UserCacheDir(); err == nil {
		c.CacheFile = filepath.Join(dir, "chewe", "update-check.json")
	}
	return c
}

// Disabled reports whether update checks are turned off for this process.
func Disabled() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("CHEWE_NO_UPDATE_CHECK")))
	return v != "" && v != "0" && v != "false"
}

// Checkable reports whether version is a release build that can be compared
// (development builds such as 0.1.0-dev or (devel) aren't).
func Checkable(version string) bool {
	v, ok := parse(version)
	return ok && !strings.Contains(v.pre, "dev")
}

// Check returns the newer release, or nil when the running version is the
// newest (or can't be compared). force skips the cache.
func (c *Checker) Check(ctx context.Context, force bool) (*Release, error) {
	if !Checkable(c.Current) {
		return nil, nil
	}
	latest, err := c.Latest(ctx, force)
	if err != nil || latest == nil {
		return nil, err
	}
	if Newer(latest.Version, c.Current) {
		return latest, nil
	}
	return nil, nil
}

type cached struct {
	Checked time.Time `json:"checked"`
	Track   string    `json:"track"` // "stable" or "pre"
	Latest  *Release  `json:"latest"`
}

// Latest returns the newest release on the running version's track.
func (c *Checker) Latest(ctx context.Context, force bool) (*Release, error) {
	track := "stable"
	if v, ok := parse(c.Current); ok && v.pre != "" {
		track = "pre"
	}
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	if !force && c.CacheFile != "" {
		var k cached
		if b, err := os.ReadFile(c.CacheFile); err == nil && json.Unmarshal(b, &k) == nil &&
			k.Track == track && now().Sub(k.Checked) < CacheFor && !now().Before(k.Checked) {
			return k.Latest, nil
		}
	}
	latest, err := c.fetch(ctx, track)
	if err != nil {
		return nil, err
	}
	if c.CacheFile != "" {
		if b, err := json.Marshal(cached{Checked: now(), Track: track, Latest: latest}); err == nil {
			_ = os.MkdirAll(filepath.Dir(c.CacheFile), 0o700)
			_ = os.WriteFile(c.CacheFile, b, 0o600)
		}
	}
	return latest, nil
}

// feed is the part of GitHub's releases Atom feed we read. The feed isn't
// subject to the API's rate limit (60 requests an hour per network without a
// token), lists pre-releases too, and never lists drafts.
type feed struct {
	Entries []struct {
		Links []struct {
			Rel  string `xml:"rel,attr"`
			Href string `xml:"href,attr"`
		} `xml:"link"`
	} `xml:"entry"`
}

func (c *Checker) fetch(ctx context.Context, track string) (*Release, error) {
	base := c.Base
	if base == "" {
		base = "https://github.com"
	}
	client := c.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/"+Repo+"/releases.atom", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/atom+xml")
	req.Header.Set("User-Agent", "chewe-update-check")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("checking for updates: GitHub answered %s", resp.Status)
	}
	var f feed
	if err := xml.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&f); err != nil {
		return nil, fmt.Errorf("checking for updates: %w", err)
	}
	var best *Release
	for _, e := range f.Entries {
		for _, l := range e.Links {
			_, tag, ok := strings.Cut(l.Href, "/releases/tag/")
			if !ok || (l.Rel != "" && l.Rel != "alternate") {
				continue
			}
			v, ok := parse(tag)
			if !ok || strings.Contains(v.pre, "dev") || (track == "stable" && v.pre != "") {
				continue
			}
			if best == nil || Newer(tag, best.Version) {
				best = &Release{Version: tag, URL: l.Href}
			}
		}
	}
	return best, nil
}

// Command is what to run to install rel over this copy of Chewe.
func Command(rel Release) string {
	exeDir := ""
	if exe, err := os.Executable(); err == nil {
		if real, err := filepath.EvalSymlinks(exe); err == nil {
			exe = real
		}
		exeDir = filepath.Dir(exe)
	}
	home, _ := os.UserHomeDir()
	_, err := os.Stat("/etc/systemd/system/chewe.service")
	service := runtime.GOOS == "linux" && err == nil && exeDir == "/usr/local/bin"
	return command(runtime.GOOS, exeDir, home, os.Getenv("LOCALAPPDATA"), service, rel)
}

const rawBase = "https://raw.githubusercontent.com/" + Repo + "/main/"

// command builds the install command. It names the version when rel is a
// pre-release (the installer picks the newest stable one otherwise), and the
// folder when this copy isn't where the installer puts it by default.
func command(goos, exeDir, home, localAppData string, service bool, rel Release) string {
	pin := ""
	if v, ok := parse(rel.Version); ok && v.pre != "" {
		pin = rel.Version
	}
	if goos == "windows" {
		var env []string
		if pin != "" {
			env = append(env, "$env:CHEWE_VERSION='"+pin+"'")
		}
		def := strings.TrimRight(localAppData, `\`) + `\Programs\chewe`
		if exeDir != "" && localAppData != "" && !strings.EqualFold(strings.TrimRight(exeDir, `\`), def) {
			env = append(env, "$env:CHEWE_INSTALL_DIR='"+exeDir+"'")
		}
		env = append(env, "irm "+rawBase+"install.ps1 | iex")
		return strings.Join(env, "; ")
	}
	var args []string
	if service {
		args = append(args, "--service")
	} else if exeDir != "" && path.Clean(exeDir) != path.Join(home, ".local", "bin") {
		// Not the installer's default (~/.local/bin): name the folder. For
		// /usr/local/bin and other system folders the installer uses sudo.
		args = append(args, "--dir", shellQuote(exeDir))
	}
	if pin != "" {
		args = append(args, "--version", pin)
	}
	cmd := "curl -fsSL " + rawBase + "install.sh | sh"
	if len(args) > 0 {
		cmd += " -s -- " + strings.Join(args, " ")
	}
	return cmd
}

func shellQuote(s string) string {
	if s != "" && strings.IndexFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-~+", r))
	}) < 0 {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Notice is the message shown to the owner about rel.
func Notice(current string, rel Release) string {
	cur := current
	if !strings.HasPrefix(cur, "v") {
		cur = "v" + cur
	}
	return fmt.Sprintf("Chewe %s is available (you have %s). To update, run this in a terminal:\n\n    %s\n\nWhat's new: %s",
		rel.Version, cur, Command(rel), rel.URL)
}

// --- versions ---------------------------------------------------------------

type version struct {
	major, minor, patch int
	pre                 string
}

// parse reads [v]MAJOR.MINOR.PATCH[-PRE][+BUILD].
func parse(s string) (version, bool) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "v")
	if i := strings.IndexByte(s, '+'); i >= 0 {
		s = s[:i]
	}
	core, pre, _ := strings.Cut(s, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return version{}, false
	}
	var n [3]int
	for i, p := range parts {
		v, err := strconv.Atoi(p)
		if err != nil || v < 0 {
			return version{}, false
		}
		n[i] = v
	}
	return version{n[0], n[1], n[2], pre}, true
}

// Newer reports whether a is a later version than b (semantic versioning:
// 1.0.0-rc.2 < 1.0.0-rc.10 < 1.0.0). Versions that can't be read are never newer.
func Newer(a, b string) bool {
	va, okA := parse(a)
	vb, okB := parse(b)
	if !okA || !okB {
		return false
	}
	return compare(va, vb) > 0
}

func compare(a, b version) int {
	for _, d := range []int{a.major - b.major, a.minor - b.minor, a.patch - b.patch} {
		if d != 0 {
			return d
		}
	}
	switch {
	case a.pre == b.pre:
		return 0
	case a.pre == "":
		return 1 // a release is newer than its pre-releases
	case b.pre == "":
		return -1
	}
	ap, bp := strings.Split(a.pre, "."), strings.Split(b.pre, ".")
	for i := 0; i < len(ap) && i < len(bp); i++ {
		if c := comparePart(ap[i], bp[i]); c != 0 {
			return c
		}
	}
	return len(ap) - len(bp)
}

func comparePart(a, b string) int {
	na, errA := strconv.Atoi(a)
	nb, errB := strconv.Atoi(b)
	switch {
	case errA == nil && errB == nil:
		return na - nb
	case errA == nil:
		return -1 // numbers sort before words
	case errB == nil:
		return 1
	}
	return strings.Compare(a, b)
}
