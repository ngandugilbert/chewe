package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/chewe-ai/chewe/internal/tools"
)

// TestHelperServer is not a real test: when run as a subprocess it behaves
// like a dev server (prints a URL, serves, never exits).
func TestHelperServer(t *testing.T) {
	if os.Getenv("CHEWE_HELPER_SERVER") != "1" {
		t.Skip("helper process")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		os.Exit(2)
	}
	fmt.Printf("\x1b[32m  ➜  Local:   \x1b[36mhttp://localhost:\x1b[1m%d\x1b[22m/\x1b[39m\n", ln.Addr().(*net.TCPAddr).Port)
	_ = http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("hi")) }))
	os.Exit(0)
}

// serverCommand is a shell command that starts the helper server as a
// grandchild: shell -> test binary, like powershell -> npm -> node.
func serverCommand(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		return fmt.Sprintf(`$env:CHEWE_HELPER_SERVER='1'; & '%s' '-test.run=^TestHelperServer$'`, exe)
	}
	return fmt.Sprintf(`CHEWE_HELPER_SERVER=1 '%s' '-test.run=^TestHelperServer$'`, exe)
}

func run(t *testing.T, tool tools.Tool, ctx context.Context, args any) string {
	t.Helper()
	b, _ := json.Marshal(args)
	out, err := tool.Run(ctx, tools.Call{Args: b})
	if err != nil {
		t.Fatalf("%s: %v", tool.Spec().Name, err)
	}
	return out
}

func shellTools(t *testing.T) (*Processes, map[string]tools.Tool) {
	t.Helper()
	m := NewProcesses(t.TempDir())
	t.Cleanup(func() { m.StopAll() })
	byName := map[string]tools.Tool{}
	for _, tl := range Shell(m, 0) {
		byName[tl.Spec().Name] = tl
	}
	return m, byName
}

func TestShellForeground(t *testing.T) {
	_, ts := shellTools(t)
	out := run(t, ts["shell"], context.Background(), map[string]any{"command": "echo hello"})
	if !strings.Contains(out, "hello") {
		t.Fatalf("got %q", out)
	}
	out = run(t, ts["shell"], context.Background(), map[string]any{"command": "exit 3"})
	if !strings.Contains(out, "exit") {
		t.Fatalf("exit code not reported: %q", out)
	}
}

func TestShellBackgroundServer(t *testing.T) {
	m, ts := shellTools(t)
	start := time.Now()
	out := run(t, ts["shell"], context.Background(), map[string]any{"command": serverCommand(t), "background": true, "wait_seconds": 30})
	if time.Since(start) > 25*time.Second {
		t.Fatalf("did not return when the URL appeared (%s)", time.Since(start))
	}
	list := m.List()
	if len(list) != 1 || !list[0].Running || len(list[0].URLs) == 0 {
		t.Fatalf("want one running process with a URL, got %+v\n%s", list, out)
	}
	url := list[0].URLs[0]
	if !strings.Contains(out, url) || strings.Contains(out, "\x1b") {
		t.Fatalf("output should carry the clean URL %s:\n%q", url, out)
	}
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("server not reachable at %s: %v", url, err)
	}
	_ = resp.Body.Close()

	if got := run(t, ts["process_list"], context.Background(), map[string]any{}); !strings.Contains(got, "#1 [running") {
		t.Fatalf("process_list: %q", got)
	}
	run(t, ts["process_stop"], context.Background(), map[string]any{"id": 1})
	if m.List()[0].Running {
		t.Fatal("still running after stop")
	}
	// The grandchild server must be gone too.
	u, _ := neturl.Parse(url)
	host := u.Host
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", host, time.Second)
		if err != nil {
			break
		}
		_ = c.Close()
		if time.Now().After(deadline) {
			t.Fatal("server still listening after process_stop: the process tree was not killed")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// The original bug: a foreground server never returned. Now it is moved to
// the background at the timeout.
func TestShellForegroundServerDoesNotHang(t *testing.T) {
	m, ts := shellTools(t)
	done := make(chan string, 1)
	go func() {
		done <- run(t, ts["shell"], context.Background(), map[string]any{"command": serverCommand(t), "timeout_seconds": 5})
	}()
	select {
	case out := <-done:
		if !strings.Contains(out, "moved to the background as process #1") {
			t.Fatalf("got %q", out)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("shell hung on a long-running command")
	}
	if n := m.StopAll(); n != 1 {
		t.Fatalf("StopAll stopped %d", n)
	}
}

func TestShellCancelKills(t *testing.T) {
	m, ts := shellTools(t)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(time.Second, cancel)
	b, _ := json.Marshal(map[string]any{"command": serverCommand(t)})
	if _, err := ts["shell"].Run(ctx, tools.Call{Args: b}); err == nil {
		t.Fatal("want an error when the turn is cancelled")
	}
	if len(m.List()) != 0 {
		t.Fatal("a cancelled foreground command should not be tracked")
	}
}

func TestFindURLs(t *testing.T) {
	in := "\x1b[32m➜\x1b[39m  Local:   \x1b[36mhttp://localhost:\x1b[1m5173\x1b[22m/\x1b[39m\n" +
		"  Network: http://192.168.1.4:5173/\nOn Your Network:  http://192.168.1.4:5173/\n see https://react.dev for docs."
	got := findURLs(in)
	want := []string{"http://localhost:5173/", "http://192.168.1.4:5173/"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestTailBuffer(t *testing.T) {
	b := &tailBuffer{max: 10}
	_, _ = b.Write([]byte("0123456789abc"))
	if b.String() != "3456789abc" || b.Dropped() != 3 {
		t.Fatalf("got %q dropped %d", b.String(), b.Dropped())
	}
}

func TestStopArg(t *testing.T) {
	m := NewProcesses(t.TempDir())
	if _, err := m.StopArg("nope"); err == nil {
		t.Fatal("want error")
	}
	if _, err := m.StopArg("#4"); err == nil {
		t.Fatal("want error for unknown id")
	}
	if msg, _ := m.StopArg("all"); msg != "Stopped 0 process(es)." {
		t.Fatal(msg)
	}
}
