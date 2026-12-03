package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeAuth is an MCP server and its authorization server in one.
type fakeAuth struct {
	srv        *httptest.Server
	mu         sync.Mutex
	challenge  string // code_challenge from /authorize
	redirect   string
	resource   string
	registered int
	refreshed  int
	codes      map[string]bool
}

func newFakeAuth(t *testing.T) *fakeAuth {
	f := &fakeAuth{codes: map[string]bool{}}
	mux := http.NewServeMux()
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	base := f.srv.URL
	writeJSON := func(w http.ResponseWriter, v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{"resource": base + "/mcp", "authorization_servers": []string{base + "/as"}, "scopes_supported": []string{"read", "write"}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server/as", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, map[string]any{
			"issuer": base + "/as", "authorization_endpoint": base + "/as/authorize", "token_endpoint": base + "/as/token",
			"registration_endpoint": base + "/as/register", "code_challenge_methods_supported": []string{"S256"},
			"scopes_supported": []string{"read", "write", "offline_access"},
		})
	})
	mux.HandleFunc("/as/register", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			RedirectURIs []string `json:"redirect_uris"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.registered++
		f.redirect = body.RedirectURIs[0]
		f.mu.Unlock()
		writeJSON(w, map[string]any{"client_id": "client-1"})
	})
	mux.HandleFunc("/as/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			if !f.codes[r.Form.Get("code")] || S256(r.Form.Get("code_verifier")) != f.challenge ||
				r.Form.Get("redirect_uri") != f.redirect || r.Form.Get("resource") != f.resource || r.Form.Get("client_id") != "client-1" {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]string{"error": "invalid_grant"})
				return
			}
			delete(f.codes, r.Form.Get("code"))
			writeJSON(w, map[string]any{"access_token": "at-1", "refresh_token": "rt-1", "expires_in": 3600, "token_type": "Bearer"})
		case "refresh_token":
			if r.Form.Get("refresh_token") != "rt-1" {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(w, map[string]string{"error": "invalid_grant"})
				return
			}
			f.refreshed++
			writeJSON(w, map[string]any{"access_token": "at-2", "expires_in": 3600})
		}
	})
	return f
}

// approve plays the browser: follows the authorization URL and returns
// where the server redirects.
func (f *fakeAuth) approve(t *testing.T, authURL string) string {
	t.Helper()
	u, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("code_challenge_method") != "S256" || q.Get("client_id") != "client-1" || !strings.Contains(q.Get("scope"), "offline_access") {
		t.Fatalf("authorization URL %s", authURL)
	}
	f.mu.Lock()
	f.challenge, f.resource = q.Get("code_challenge"), q.Get("resource")
	f.codes["code-1"] = true
	f.mu.Unlock()
	return q.Get("redirect_uri") + "?code=code-1&state=" + url.QueryEscape(q.Get("state")) + "&iss=" + url.QueryEscape(f.srv.URL+"/as")
}

func newMCP(t *testing.T) *MCP {
	return &MCP{Store: &Store{Path: filepath.Join(t.TempDir(), "oauth.json")}, Broker: &Broker{}}
}

func TestMCPSignInThroughCallback(t *testing.T) {
	f := newFakeAuth(t)
	m := newMCP(t)
	ctx := context.Background()
	server := f.srv.URL + "/mcp"
	c := ParseChallenge(`Bearer error="invalid_token", resource_metadata="` + f.srv.URL + `/.well-known/oauth-protected-resource/mcp"`)
	if c.ResourceMetadata == "" {
		t.Fatal("challenge not parsed")
	}
	if tok, _ := m.Token(ctx, server, false); tok != "" {
		t.Fatal("token before sign-in")
	}
	p, err := m.SignIn(ctx, "test", server, c, Settings{})
	if err != nil {
		t.Fatal(err)
	}
	if !p.Listening || !strings.HasPrefix(p.RedirectURI, "http://localhost:") {
		t.Fatalf("redirect %s listening %v", p.RedirectURI, p.Listening)
	}
	// The browser comes back to the callback server.
	back := f.approve(t, p.URL)
	resp, err := http.Get(strings.Replace(back, "localhost", "127.0.0.1", 1))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if err := p.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if tok, _ := m.Token(ctx, server, false); tok != "at-1" {
		t.Fatalf("token %q", tok)
	}
	// A forced refresh uses the refresh token and keeps it.
	if tok, _ := m.Token(ctx, server, true); tok != "at-2" || f.refreshed != 1 {
		t.Fatalf("refreshed token %q (%d)", tok, f.refreshed)
	}
	e := m.Store.Get(key(server))
	if e.Token.RefreshToken != "rt-1" {
		t.Fatal("refresh token lost")
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(m.Store.Path); fi.Mode().Perm() != 0o600 {
			t.Fatalf("token file mode %v", fi.Mode())
		}
	}

	// Signing in again reuses the registered client and its port.
	p2, err := m.SignIn(ctx, "test", server, Challenge{}, Settings{})
	if err != nil {
		t.Fatal(err)
	}
	if f.registered != 1 || p2.RedirectURI != p.RedirectURI {
		t.Fatalf("registered %d times; redirect %s vs %s", f.registered, p2.RedirectURI, p.RedirectURI)
	}
	// This time the browser can't come back: the owner pastes the address.
	pasted := f.approve(t, p2.URL)
	if out := m.Broker.Command(ctx, pasted); !strings.Contains(out, "Signed in to test") {
		t.Fatal(out)
	}
	if err := m.SignOut(server); err != nil || m.SignedIn(server) {
		t.Fatal("sign-out", err)
	}
}

func TestPasteFallbackAndMismatches(t *testing.T) {
	f := newFakeAuth(t)
	m := newMCP(t)
	ctx := context.Background()
	server := f.srv.URL + "/mcp"
	if out := m.Broker.Command(ctx, ""); !strings.Contains(out, "No sign-in") {
		t.Fatal(out)
	}
	p, err := m.SignIn(ctx, "test", server, Challenge{}, Settings{}) // discovered without a hint
	if err != nil {
		t.Fatal(err)
	}
	if out := m.Broker.Command(ctx, ""); !strings.Contains(out, p.URL) {
		t.Fatal(out)
	}
	if _, err := m.Broker.Complete(ctx, "http://localhost:1/callback?code=x&state=nope"); err == nil {
		t.Fatal("unknown state accepted")
	}
	// The wrong issuer is refused (mix-up attack).
	back := f.approve(t, p.URL)
	bad := strings.Replace(back, url.QueryEscape(f.srv.URL+"/as"), url.QueryEscape("https://evil.example"), 1)
	if _, err := m.Broker.Complete(ctx, bad); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("issuer mix-up: %v", err)
	}

	// With one sign-in waiting, the bare query works too.
	p, _ = m.SignIn(ctx, "test", server, Challenge{}, Settings{})
	back = f.approve(t, p.URL)
	u, _ := url.Parse(back)
	if _, err := m.Broker.Complete(ctx, u.RawQuery); err != nil {
		t.Fatal(err)
	}
	if !m.SignedIn(server) {
		t.Fatal("not signed in")
	}
}

func TestErrorFromServerAndExpiry(t *testing.T) {
	b := &Broker{Timeout: 50 * time.Millisecond}
	p, err := b.Start(Flow{Name: "x",
		AuthURL: func(r, s string) (string, error) { return "https://example.com/auth", nil },
		Finish:  func(context.Context, string, string, string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Wait(context.Background()); err != ErrExpired {
		t.Fatalf("expected expiry, got %v", err)
	}
	p, _ = b.Start(Flow{Name: "x",
		AuthURL: func(r, s string) (string, error) { return "https://example.com/auth", nil },
		Finish:  func(context.Context, string, string, string) error { return nil }})
	_, err = b.Complete(context.Background(), p.RedirectURI+"?error=access_denied&state="+p.State)
	if err == nil || !strings.Contains(err.Error(), "access_denied") {
		t.Fatalf("denied: %v", err)
	}
}

func TestInsecureEndpointsRefused(t *testing.T) {
	for _, u := range []string{"http://example.com/token", "ftp://x/y", "nonsense"} {
		if secureEndpoint(u) == nil {
			t.Errorf("%s accepted", u)
		}
	}
	for _, u := range []string{"https://example.com/token", "http://localhost:8080/t", "http://127.0.0.1/t"} {
		if err := secureEndpoint(u); err != nil {
			t.Errorf("%s refused: %v", u, err)
		}
	}
}

func TestOpenRouter(t *testing.T) {
	var verifier string
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc("/api/v1/auth/keys", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		verifier = body["code_verifier"]
		if body["code"] != "or-code" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		fmt.Fprint(w, `{"key":"sk-or-123"}`)
	})
	var saved string
	b := &Broker{}
	p, err := OpenRouter{Base: srv.URL}.Start(b, func(_ context.Context, k string) error { saved = k; return nil })
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(p.URL)
	cb := u.Query().Get("callback_url")
	challenge := u.Query().Get("code_challenge")
	if !strings.HasPrefix(cb, "http://localhost:") || !strings.Contains(cb, "state=") {
		t.Fatalf("callback %s", cb)
	}
	// OpenRouter appends &code= to the callback URL.
	if _, err := b.Complete(context.Background(), cb+"&code=or-code"); err != nil {
		t.Fatal(err)
	}
	if saved != "sk-or-123" || S256(verifier) != challenge {
		t.Fatalf("saved %q, verifier matches %v", saved, S256(verifier) == challenge)
	}
}
