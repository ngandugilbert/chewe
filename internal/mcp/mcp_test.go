package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/chewe-ai/chewe/internal/mcp/mcptest"
)

func TestMain(m *testing.M) {
	mcptest.MaybeServe()
	os.Exit(m.Run())
}

// fakeServer runs this test binary as an MCP server.
func fakeServer(t *testing.T) Server {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Server{Command: exe, Env: map[string]string{mcptest.Env: "1", "FAKE_VALUE": "from-env"}}
}

func TestStdioToolsAndCalls(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := Connect(ctx, fakeServer(t), "test")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.ServerName != "fake" {
		t.Errorf("server name %q", c.ServerName)
	}
	tools, err := c.Tools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range tools {
		names = append(names, tl.Name)
	}
	if strings.Join(names, ",") != "echo,fail,env" { // both pages
		t.Fatalf("tools = %v", names)
	}
	out, err := c.CallTool(ctx, "echo", json.RawMessage(`{"text":"hi"}`))
	if err != nil || out != "echo: hi" {
		t.Fatalf("echo = %q, %v", out, err)
	}
	if out, _ := c.CallTool(ctx, "env", nil); out != "from-env" {
		t.Errorf("env = %q: the server's env setting didn't reach it", out)
	}
	if _, err := c.CallTool(ctx, "fail", nil); err == nil || !strings.Contains(err.Error(), "it broke") {
		t.Errorf("fail err = %v", err)
	}
	if _, err := c.CallTool(ctx, "nope", nil); err == nil || !strings.Contains(err.Error(), "unknown tool") {
		t.Errorf("unknown tool err = %v", err)
	}
}

func TestStdioServerThatExits(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	exe, _ := os.Executable()
	// Without the env variable the binary runs the tests instead of serving,
	// prints, and exits: the handshake must fail, not hang.
	_, err := Connect(ctx, Server{Command: exe, Args: []string{"-test.run=^$"}}, "test")
	if err == nil {
		t.Fatal("expected an error from a server that exits")
	}
}

func TestMissingCommand(t *testing.T) {
	_, err := Connect(context.Background(), Server{Command: "chewe-no-such-server-xyz"}, "test")
	if err == nil {
		t.Fatal("expected an error")
	}
}

func TestHTTPTransport(t *testing.T) {
	for _, sse := range []bool{false, true} {
		t.Run(fmt.Sprintf("sse=%v", sse), func(t *testing.T) {
			var sawSession bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer k" {
					w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="http://x/.well-known/oauth-protected-resource"`)
					http.Error(w, "no", http.StatusUnauthorized)
					return
				}
				if r.Method == http.MethodDelete {
					return
				}
				var req struct {
					ID     *int64 `json:"id"`
					Method string `json:"method"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				if req.Method != "initialize" && r.Header.Get("Mcp-Session-Id") == "s1" {
					sawSession = true
				}
				w.Header().Set("Mcp-Session-Id", "s1")
				if req.ID == nil {
					w.WriteHeader(http.StatusAccepted)
					return
				}
				var result any = map[string]any{"serverInfo": map[string]any{"name": "web"}}
				switch req.Method {
				case "tools/list":
					result = map[string]any{"tools": []map[string]any{{"name": "a"}}}
				case "tools/call":
					result = map[string]any{"content": []map[string]any{{"type": "text", "text": "ok"}}}
				}
				body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
				if sse {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n")
					fmt.Fprintf(w, "event: message\ndata: %s\n\n", body)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(body)
			}))
			defer srv.Close()
			ctx := context.Background()
			var authErr *AuthRequiredError
			if _, err := Connect(ctx, Server{URL: srv.URL}, "test"); !errors.As(err, &authErr) || !strings.Contains(authErr.Challenge, "resource_metadata") {
				t.Fatalf("without auth: %v", err)
			}
			// A token source: the stale token is refused, the renewed one works.
			var forced bool
			tok := func(_ context.Context, force bool) (string, error) {
				if force {
					forced = true
					return "k", nil
				}
				return "stale", nil
			}
			c0, err := ConnectWith(ctx, Server{URL: srv.URL}, "test", Options{Token: tok})
			if err != nil || !forced {
				t.Fatalf("token renewal: %v (forced %v)", err, forced)
			}
			c0.Close()
			c, err := Connect(ctx, Server{Type: "http", URL: srv.URL, Headers: map[string]string{"Authorization": "Bearer k"}}, "test")
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if c.ServerName != "web" {
				t.Errorf("name %q", c.ServerName)
			}
			tools, err := c.Tools(ctx)
			if err != nil || len(tools) != 1 {
				t.Fatalf("tools %v %v", tools, err)
			}
			if out, err := c.CallTool(ctx, "a", nil); err != nil || out != "ok" {
				t.Fatalf("call %q %v", out, err)
			}
			if !sawSession {
				t.Error("session id was not sent back")
			}
		})
	}
}

func TestTransportOf(t *testing.T) {
	cases := map[string]Server{
		"stdio": {Command: "x"}, "http": {URL: "https://x"}, "sse": {Type: "sse", URL: "https://x"},
	}
	for want, s := range cases {
		if got := s.Transport(); got != want {
			t.Errorf("%+v: %s, want %s", s, got, want)
		}
	}
	if _, err := Connect(context.Background(), Server{Type: "sse", URL: "http://x"}, ""); err == nil {
		t.Error("sse should be refused")
	}
}
