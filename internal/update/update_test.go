package update

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"v0.2.0", "0.1.0", true},
		{"v0.1.1", "v0.1.0", true},
		{"v1.0.0", "v0.99.99", true},
		{"v0.1.0", "v0.1.0-rc.1", true}, // the release beats its pre-releases
		{"v0.1.0-rc.1", "v0.1.0", false},
		{"v0.1.0-rc.10", "v0.1.0-rc.2", true}, // numerically, not as text
		{"v0.1.0-rc.2", "v0.1.0-beta.9", true},
		{"v0.1.0-rc.1.1", "v0.1.0-rc.1", true},
		{"v0.1.0+build.5", "v0.1.0", false}, // build metadata is ignored
		{"v0.1.0", "v0.1.0", false},
		{"garbage", "v0.1.0", false},
		{"v0.2.0", "(devel)", false},
	} {
		if got := Newer(c.a, c.b); got != c.want {
			t.Errorf("Newer(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

func TestCheckable(t *testing.T) {
	for v, want := range map[string]bool{"0.1.0": true, "v0.1.0-rc.1": true, "0.1.0-dev": false, "(devel)": false, "": false} {
		if Checkable(v) != want {
			t.Errorf("Checkable(%q) = %v", v, !want)
		}
	}
}

// atom builds a releases feed listing tags, newest first.
func atom(tags ...string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><feed xmlns="http://www.w3.org/2005/Atom"><title>Release notes</title>`)
	for _, tag := range tags {
		b.WriteString(`<entry><id>x</id><link rel="alternate" type="text/html" href="https://github.com/ngandugilbert/chewe/releases/tag/` + tag + `"/><title>` + tag + `</title></entry>`)
	}
	b.WriteString(`</feed>`)
	return b.String()
}

// fakeGitHub serves the releases feed.
func fakeGitHub(t *testing.T, body string) (*httptest.Server, *atomic.Int32) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/ngandugilbert/chewe/releases.atom" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

// Not in date order on purpose: the newest version wins, not the newest entry.
var releaseFeed = atom("v0.1.0", "v0.2.0-rc.1", "v0.1.0-rc.1", "v0.0.9-dev")

func TestCheckStableTrack(t *testing.T) {
	srv, _ := fakeGitHub(t, releaseFeed)
	c := &Checker{Current: "0.0.9", Base: srv.URL}
	rel, err := c.Check(context.Background(), true)
	// Stable builds aren't offered pre-releases, even newer ones.
	if err != nil || rel == nil || rel.Version != "v0.1.0" || rel.URL != "https://github.com/ngandugilbert/chewe/releases/tag/v0.1.0" {
		t.Fatalf("got %+v, %v", rel, err)
	}
	c.Current = "v0.1.0"
	if rel, err := c.Check(context.Background(), true); err != nil || rel != nil {
		t.Fatalf("up to date, got %+v, %v", rel, err)
	}
}

func TestCheckPreReleaseTrack(t *testing.T) {
	srv, _ := fakeGitHub(t, releaseFeed)
	c := &Checker{Current: "0.1.0-rc.1", Base: srv.URL}
	rel, err := c.Check(context.Background(), true)
	// The newest release, pre-releases included.
	if err != nil || rel == nil || rel.Version != "v0.2.0-rc.1" {
		t.Fatalf("got %+v, %v", rel, err)
	}
}

func TestNoStableReleaseYet(t *testing.T) {
	srv, _ := fakeGitHub(t, atom("v0.2.0-rc.1", "v0.1.0-rc.1"))
	c := &Checker{Current: "0.1.0", Base: srv.URL}
	if rel, err := c.Check(context.Background(), true); err != nil || rel != nil {
		t.Fatalf("got %+v, %v", rel, err)
	}
}

func TestDevBuildsNeverCheck(t *testing.T) {
	srv, calls := fakeGitHub(t, atom("v9.0.0"))
	c := &Checker{Current: "0.1.0-dev", Base: srv.URL}
	if rel, err := c.Check(context.Background(), true); rel != nil || err != nil || calls.Load() != 0 {
		t.Fatalf("dev build checked: %+v %v calls=%d", rel, err, calls.Load())
	}
}

func TestCacheAvoidsRepeatCalls(t *testing.T) {
	srv, calls := fakeGitHub(t, atom("v0.2.0"))
	now := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	c := &Checker{Current: "0.1.0", Base: srv.URL, CacheFile: filepath.Join(t.TempDir(), "c", "update.json"), Now: func() time.Time { return now }}
	for range 3 {
		if rel, err := c.Check(context.Background(), false); err != nil || rel == nil || rel.Version != "v0.2.0" {
			t.Fatalf("got %+v, %v", rel, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("want 1 API call within a day, got %d", calls.Load())
	}
	now = now.Add(25 * time.Hour)
	_, _ = c.Check(context.Background(), false)
	_, _ = c.Check(context.Background(), true) // forced
	if calls.Load() != 3 {
		t.Fatalf("want a fresh call after a day and when forced, got %d calls", calls.Load())
	}
}

func TestCheckReportsAPIErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "rate limited", http.StatusForbidden)
	}))
	defer srv.Close()
	c := &Checker{Current: "0.1.0", Base: srv.URL}
	if _, err := c.Check(context.Background(), true); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("got %v", err)
	}
}

func TestCommand(t *testing.T) {
	stable, pre := Release{Version: "v0.2.0"}, Release{Version: "v0.2.0-rc.1"}
	const sh = "curl -fsSL https://raw.githubusercontent.com/ngandugilbert/chewe/main/install.sh | sh"
	const ps = "irm https://raw.githubusercontent.com/ngandugilbert/chewe/main/install.ps1 | iex"
	lad := `C:\Users\me\AppData\Local`
	for _, c := range []struct {
		name, goos, dir string
		service         bool
		rel             Release
		want            string
	}{
		{"linux default", "linux", "/home/me/.local/bin", false, stable, sh},
		{"mac default", "darwin", "/home/me/.local/bin", false, stable, sh},
		{"linux service", "linux", "/usr/local/bin", true, stable, sh + " -s -- --service"},
		{"system install", "linux", "/usr/local/bin", false, stable, sh + " -s -- --dir /usr/local/bin"},
		{"own folder", "linux", "/opt/my tools", false, stable, sh + " -s -- --dir '/opt/my tools'"},
		{"pre-release pinned", "linux", "/home/me/.local/bin", false, pre, sh + " -s -- --version v0.2.0-rc.1"},
		{"service pre-release", "linux", "/usr/local/bin", true, pre, sh + " -s -- --service --version v0.2.0-rc.1"},
		{"windows default", "windows", lad + `\Programs\chewe`, false, stable, ps},
		{"windows pre-release", "windows", lad + `\Programs\chewe`, false, pre, "$env:CHEWE_VERSION='v0.2.0-rc.1'; " + ps},
		{"windows own folder", "windows", `D:\tools`, false, stable, `$env:CHEWE_INSTALL_DIR='D:\tools'; ` + ps},
	} {
		home := "/home/me"
		if got := command(c.goos, c.dir, home, lad, c.service, c.rel); got != c.want {
			t.Errorf("%s:\n got  %s\n want %s", c.name, got, c.want)
		}
	}
}

func TestNotice(t *testing.T) {
	n := Notice("0.1.0-rc.1", Release{Version: "v0.1.0", URL: "https://github.com/x/releases/tag/v0.1.0"})
	for _, want := range []string{"Chewe v0.1.0 is available", "you have v0.1.0-rc.1", "install.", "https://github.com/x/releases/tag/v0.1.0"} {
		if !strings.Contains(n, want) {
			t.Errorf("notice lacks %q:\n%s", want, n)
		}
	}
}

// TestLiveGitHub asks the real releases API. Run with CHEWE_LIVE_TEST=1.
func TestLiveGitHub(t *testing.T) {
	if os.Getenv("CHEWE_LIVE_TEST") == "" {
		t.Skip("set CHEWE_LIVE_TEST=1 to ask GitHub")
	}
	c := &Checker{Current: "0.1.0-rc.0"}
	rel, err := c.Check(context.Background(), true)
	if err != nil || rel == nil {
		t.Fatalf("got %+v, %v", rel, err)
	}
	t.Logf("newest: %s %s\n%s", rel.Version, rel.URL, Notice(c.Current, *rel))
}
