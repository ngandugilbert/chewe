// Package builtin provides general-purpose tools: time, web fetch, workspace
// files and (opt-in) shell.
package builtin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/chewe-ai/chewe/internal/tools"
)

// Time returns the current time tool.
func Time() tools.Tool {
	type args struct {
		Timezone string `json:"timezone"`
	}
	return tools.New("current_time",
		"Get the current date and time. Optionally pass an IANA timezone like 'Africa/Lusaka' or 'America/New_York'.",
		`{"type":"object","properties":{"timezone":{"type":"string","description":"IANA timezone name"}}}`,
		tools.RiskSafe,
		func(_ context.Context, _ tools.Caller, a args) (string, error) {
			t := time.Now()
			if a.Timezone != "" {
				loc, err := time.LoadLocation(a.Timezone)
				if err != nil {
					return "", fmt.Errorf("unknown timezone %q", a.Timezone)
				}
				t = t.In(loc)
			}
			return t.Format("Monday, 2 January 2006 15:04:05 MST (-07:00)"), nil
		})
}

// WebFetch returns a tool that downloads a URL and returns readable text.
// Private and loopback addresses are refused unless allowPrivate is set, so a
// prompt-injected page cannot make the agent probe the local network.
func WebFetch(allowPrivate bool) tools.Tool {
	type args struct {
		URL      string `json:"url"`
		MaxChars int    `json:"max_chars"`
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment,
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
				if err != nil {
					return nil, err
				}
				for _, ip := range ips {
					if !allowPrivate && (ip.IP.IsLoopback() || ip.IP.IsPrivate() || ip.IP.IsLinkLocalUnicast() || ip.IP.IsUnspecified()) {
						return nil, fmt.Errorf("refusing to fetch private address %s", ip.IP)
					}
				}
				return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
			},
		},
	}
	return tools.New("web_fetch",
		"Fetch a web page or text resource over HTTP(S) and return its readable text. Use for reading articles, docs and APIs the user points to.",
		`{"type":"object","properties":{"url":{"type":"string","description":"http(s) URL"},"max_chars":{"type":"integer","description":"truncate output (default 20000)"}},"required":["url"]}`,
		tools.RiskSafe,
		func(ctx context.Context, _ tools.Caller, a args) (string, error) {
			if !strings.HasPrefix(a.URL, "http://") && !strings.HasPrefix(a.URL, "https://") {
				return "", errors.New("url must start with http:// or https://")
			}
			if a.MaxChars <= 0 || a.MaxChars > 100_000 {
				a.MaxChars = 20_000
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.URL, nil)
			if err != nil {
				return "", err
			}
			req.Header.Set("User-Agent", "chewe-assistant/0.1")
			resp, err := client.Do(req)
			if err != nil {
				return "", err
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			if err != nil {
				return "", err
			}
			text := string(body)
			if strings.Contains(resp.Header.Get("Content-Type"), "html") {
				text = HTMLToText(text)
			}
			text = truncate(text, a.MaxChars)
			return fmt.Sprintf("HTTP %d %s\n\n%s", resp.StatusCode, resp.Header.Get("Content-Type"), text), nil
		})
}

var (
	reDrop  = regexp.MustCompile(`(?is)<(script|style|noscript|svg|head)[^>]*>.*?</(script|style|noscript|svg|head)>`)
	reBlock = regexp.MustCompile(`(?i)</?(p|div|br|li|h[1-6]|tr|section|article|header|footer|ul|ol|table|pre|blockquote)[^>]*>`)
	reTag   = regexp.MustCompile(`<[^>]+>`)
	reSpace = regexp.MustCompile(`[ \t\r\f\v]+`)
	reLines = regexp.MustCompile(`\n\s*\n+`)
)

// HTMLToText is a small, dependency-free HTML-to-text reducer.
func HTMLToText(s string) string {
	s = reDrop.ReplaceAllString(s, " ")
	s = reBlock.ReplaceAllString(s, "\n")
	s = reTag.ReplaceAllString(s, "")
	r := strings.NewReplacer("&nbsp;", " ", "&amp;", "&", "&lt;", "<", "&gt;", ">", "&quot;", `"`, "&#39;", "'")
	s = r.Replace(s)
	s = reSpace.ReplaceAllString(s, " ")
	s = reLines.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

// Files returns tools to read, write and list files inside root (the agent's workspace).
func Files(root string) []tools.Tool {
	type readArgs struct {
		Path string `json:"path"`
	}
	type writeArgs struct {
		Path    string `json:"path"`
		Content string `json:"content"`
		Append  bool   `json:"append"`
	}
	type listArgs struct {
		Dir string `json:"dir"`
	}
	// resolve returns p relative to the workspace root, rejecting escapes
	// early with a clear message (os.Root enforces it again on access).
	resolve := func(p string) (string, error) {
		full := filepath.Join(root, filepath.FromSlash(p))
		rel, err := filepath.Rel(root, full)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("path %q escapes the workspace", p)
		}
		return rel, nil
	}
	return []tools.Tool{
		tools.New("workspace_read", "Read a text file from your workspace (notes, persona files, skills). Paths are relative to the workspace root.",
			`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`, tools.RiskOwner,
			func(_ context.Context, _ tools.Caller, a readArgs) (string, error) {
				rel, err := resolve(a.Path)
				if err != nil {
					return "", err
				}
				ws, err := os.OpenRoot(root)
				if err != nil {
					return "", err
				}
				defer ws.Close()
				b, err := ws.ReadFile(rel) // os.Root also refuses symlinks leading outside
				if err != nil {
					return "", err
				}
				return truncate(string(b), 50_000), nil
			}),
		tools.New("workspace_write", "Write (or append to) a text file in your workspace: notes, drafts, checklists, or a new skill at skills/<name>/SKILL.md. USER.md, SOUL.md, AGENTS.md and HEARTBEAT.md are edited with profile_update instead.",
			`{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"},"append":{"type":"boolean"}},"required":["path","content"]}`, tools.RiskOwner,
			func(_ context.Context, _ tools.Caller, a writeArgs) (string, error) {
				rel, err := resolve(a.Path)
				if err != nil {
					return "", err
				}
				// Identity files are edited section by section (with backups
				// and a size limit), never overwritten wholesale.
				switch strings.ToUpper(filepath.ToSlash(rel)) {
				case "USER.MD", "SOUL.MD", "AGENTS.MD", "HEARTBEAT.MD":
					return "", fmt.Errorf("%s is an identity file: edit it with profile_update", rel)
				}
				if err := os.MkdirAll(root, 0o700); err != nil {
					return "", err
				}
				ws, err := os.OpenRoot(root)
				if err != nil {
					return "", err
				}
				defer ws.Close()
				if dir := filepath.Dir(rel); dir != "." {
					if err := ws.MkdirAll(dir, 0o700); err != nil {
						return "", err
					}
				}
				flag := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
				if a.Append {
					flag = os.O_CREATE | os.O_WRONLY | os.O_APPEND
				}
				f, err := ws.OpenFile(rel, flag, 0o600)
				if err != nil {
					return "", err
				}
				if _, err := f.WriteString(a.Content); err != nil {
					_ = f.Close()
					return "", err
				}
				if err := f.Close(); err != nil {
					return "", err
				}
				return fmt.Sprintf("wrote %d bytes to %s", len(a.Content), a.Path), nil
			}),
		tools.New("workspace_list", "List files in a workspace directory.",
			`{"type":"object","properties":{"dir":{"type":"string","description":"relative directory, default root"}}}`, tools.RiskOwner,
			func(_ context.Context, _ tools.Caller, a listArgs) (string, error) {
				rel, err := resolve(a.Dir)
				if err != nil {
					return "", err
				}
				full := filepath.Join(root, rel) // WalkDir never follows symlinked directories
				var b strings.Builder
				err = filepath.WalkDir(full, func(p string, d os.DirEntry, err error) error {
					if err != nil {
						return nil
					}
					rel, _ := filepath.Rel(root, p)
					if d.IsDir() && strings.Count(rel, string(filepath.Separator)) > 3 {
						return filepath.SkipDir
					}
					if !d.IsDir() {
						fmt.Fprintln(&b, filepath.ToSlash(rel))
					}
					return nil
				})
				if b.Len() == 0 {
					return "(empty)", err
				}
				return b.String(), err
			}),
	}
}

// Shell returns a tool that runs a command on the host. Dangerous: it is only
// offered to the owner, and only when tools.allow_dangerous is enabled.
func Shell(workdir string, timeout time.Duration) tools.Tool {
	type args struct {
		Command string `json:"command"`
	}
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	return tools.New("shell",
		"Run a shell command on the host machine and return its combined output. Prefer read-only commands; explain before doing anything destructive.",
		`{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}`,
		tools.RiskDangerous,
		func(ctx context.Context, _ tools.Caller, a args) (string, error) {
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			var cmd *exec.Cmd
			if runtime.GOOS == "windows" {
				// #nosec G204 -- the shell tool exists to run commands; it is owner-only and off unless tools.allow_dangerous is set
				cmd = exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", a.Command)
			} else {
				// #nosec G204 -- the shell tool exists to run commands; it is owner-only and off unless tools.allow_dangerous is set
				cmd = exec.CommandContext(ctx, "sh", "-c", a.Command)
			}
			cmd.Dir = workdir
			out, err := cmd.CombinedOutput()
			res := truncate(string(out), 30_000)
			if err != nil {
				return fmt.Sprintf("%s\n[exit: %v]", res, err), nil
			}
			if res == "" {
				res = "(no output)"
			}
			return res, nil
		})
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + fmt.Sprintf("\n…[truncated %d chars]", len(s)-n)
}
