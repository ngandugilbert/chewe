package plugins

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chewe-ai/chewe/internal/oauth"
	"github.com/chewe-ai/chewe/internal/tools"
)

// oauthMCPServer is an HTTP MCP server that wants a token, with its own
// authorization server.
func oauthMCPServer(t *testing.T) *httptest.Server {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	j := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good" {
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+srv.URL+`/.well-known/oauth-protected-resource/mcp"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     *int64 `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any = map[string]any{}
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-06-18", "serverInfo": map[string]string{"name": "remote"}, "capabilities": map[string]any{}}
		case "tools/list":
			result = map[string]any{"tools": []map[string]any{
				{"name": "lookup", "description": "d", "inputSchema": map[string]string{"type": "object"}, "annotations": map[string]bool{"readOnlyHint": true}},
				{"name": "post", "description": "d", "inputSchema": map[string]string{"type": "object"}},
			}}
		}
		j(w, map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result})
	})
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, _ *http.Request) {
		j(w, map[string]any{"resource": srv.URL + "/mcp", "authorization_servers": []string{srv.URL}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		j(w, map[string]any{"issuer": srv.URL, "authorization_endpoint": srv.URL + "/authorize", "token_endpoint": srv.URL + "/token", "registration_endpoint": srv.URL + "/register"})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, _ *http.Request) { j(w, map[string]string{"client_id": "c"}) })
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		j(w, map[string]any{"access_token": "good", "expires_in": 3600})
	})
	return srv
}

func TestPluginServerSignIn(t *testing.T) {
	srv := oauthMCPServer(t)
	root := t.TempDir()
	reg := tools.NewRegistry(tools.Policy{})
	auth := &oauth.MCP{Store: &oauth.Store{Path: filepath.Join(root, "oauth.json")}, Broker: &oauth.Broker{}}
	m, err := New(Config{Dir: filepath.Join(root, "plugins"), Workspace: filepath.Join(root, "ws"), Registry: reg, Servers: true, Version: "test", Auth: auth})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.Start(ctx)

	src := filepath.Join(root, "src", "remote")
	write(t, filepath.Join(src, ".mcp.json"), `{"mcpServers": {"remote": {"type": "http", "url": "`+srv.URL+`/mcp"}}}`)
	if _, err := m.Install(ctx, src, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool {
		return strings.Contains(m.PluginsCommand(ctx, "info remote"), "needs sign-in: /plugins login remote")
	})

	out := m.PluginsCommand(ctx, "login remote")
	if !strings.Contains(out, "Sign in to remote") || !strings.Contains(out, "/auth") {
		t.Fatal(out)
	}
	p := auth.Broker.Pending()[0]
	u, _ := url.Parse(p.URL)
	if u.Query().Get("resource") != srv.URL+"/mcp" {
		t.Fatalf("resource %q", u.Query().Get("resource"))
	}
	// The browser comes back (pasted here, as from a remote machine).
	if res := auth.Broker.Command(ctx, p.RedirectURI+"?code=x&state="+p.State); !strings.Contains(res, "Signed in") {
		t.Fatal(res)
	}
	waitFor(t, func() bool { return reg.Has("remote__lookup") && reg.Has("remote__post") })

	lookup, _ := reg.Get("remote__lookup", owner)
	post, _ := reg.Get("remote__post", owner)
	if lookup.(interface{ Effect() tools.Effect }).Effect() != tools.EffectRead || post.(interface{ Effect() tools.Effect }).Effect() != tools.EffectExternal {
		t.Error("readOnlyHint should make a tool a read")
	}

	if out := m.PluginsCommand(ctx, "logout remote"); !strings.HasPrefix(out, "Signed out") {
		t.Fatal(out)
	}
	waitFor(t, func() bool {
		return !reg.Has("remote__lookup") && strings.Contains(m.PluginsCommand(ctx, "info remote"), "needs sign-in")
	})
}
