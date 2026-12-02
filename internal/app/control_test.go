package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chewe-ai/chewe/internal/channel/tui"
	"github.com/chewe-ai/chewe/internal/config"
)

func TestControlLoginModelsLogout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Like NVIDIA: the model list is public; only completions check the key.
		if r.URL.Path == "/chat/completions" {
			if r.Header.Get("Authorization") != "Bearer good-key" {
				w.WriteHeader(403)
				return
			}
			w.WriteHeader(404) // model not deployed: still proves the key
			return
		}
		io.WriteString(w, `{"object":"list","data":[{"id":"acme/small","owned_by":"acme"},{"id":"acme/large","context_length":128000}]}`)
	}))
	defer srv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "chewe.yaml")
	if _, err := config.Bootstrap(path); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(path, []byte(strings.Replace(config.Starter, "agent:", "data_dir: "+filepath.ToSlash(dir)+"\nagent:", 1)), 0o600)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(cfg, Options{TUI: true}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("app should start with no providers: %v", err)
	}
	defer a.Close()
	c := newControl(a)
	ctx := context.Background()

	if _, err := c.Login(ctx, tui.LoginRequest{Preset: "custom", Name: "acme", BaseURL: srv.URL, APIKey: "wrong"}); err == nil || !strings.Contains(err.Error(), "rejected") {
		t.Fatalf("bad key: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".env")); err == nil {
		t.Fatal("nothing should be saved for a rejected key")
	}
	res, err := c.Login(ctx, tui.LoginRequest{Preset: "custom", Name: "acme", BaseURL: srv.URL, APIKey: "good-key"})
	t.Cleanup(func() { os.Unsetenv("ACME_API_KEY") })
	if err != nil || res.Models != 2 || res.Provider != "acme" {
		t.Fatalf("login: %+v %v", res, err)
	}
	models, err := c.Models(ctx, "")
	if err != nil || len(models) != 2 || models[0].Ref != "acme/acme/large" {
		t.Fatalf("models: %+v %v", models, err)
	}
	if models[0].Detail != "128k context" {
		t.Errorf("detail: %q", models[0].Detail)
	}
	if err := c.SetModel("acme/acme/large"); err != nil {
		t.Fatal(err)
	}
	if chat, _ := a.Runner.Models(); chat != "acme/acme/large" {
		t.Fatalf("runner model %q", chat)
	}

	// Everything survives a restart.
	os.Unsetenv("ACME_API_KEY")
	cfg2, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.Agent.Model != "acme/acme/large" || cfg2.Providers["acme"].APIKey != "good-key" || cfg2.Providers["acme"].BaseURL != srv.URL {
		t.Fatalf("reloaded: model=%q provider=%+v", cfg2.Agent.Model, cfg2.Providers["acme"])
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "good-key") {
		t.Fatal("key written to the config file")
	}

	if err := c.Logout("acme"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Router.Chain("acme/acme/large"); err == nil {
		t.Fatal("provider still routable after logout")
	}
	env, _ := os.ReadFile(filepath.Join(dir, ".env"))
	if strings.Contains(string(env), "good-key") {
		t.Fatal("key left in .env after logout")
	}
}
