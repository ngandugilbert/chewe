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
	"time"

	"github.com/chewe-ai/chewe/internal/channel/tui"
	"github.com/chewe-ai/chewe/internal/config"
)

func TestControlMemorySetup(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"object":"list","data":[{"id":"acme/small","context_length":32000},{"id":"acme/large","context_length":128000}]}`)
	}))
	defer srv.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "chewe.yaml")
	start := strings.Replace(config.Starter, "agent:", "data_dir: "+filepath.ToSlash(dir)+"\nagent:", 1)
	start = strings.Replace(start, "  max_tokens: 16384", "  max_tokens: 16384\n  compact_at_tokens: 120000", 1)
	start = strings.Replace(start, "providers: {}", "providers:\n  acme:\n    type: openai\n    base_url: "+srv.URL+"\n    api_key: k", 1)
	start = strings.Replace(start, `model: ""              # chosen with /model`, "model: acme/acme/large", 1)
	if err := os.WriteFile(path, []byte(start), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	a, err := New(cfg, Options{TUI: true}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	c := newControl(a)
	ctx := context.Background()

	info, err := c.Memory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.Model != "" || info.ChatWindow != 128_000 || info.ModelWindow != 128_000 || info.Budget.ObserveAt != 30_000 || !info.Learning.Enabled {
		t.Fatalf("initial: %+v", info)
	}

	// Memory model: validated, live, saved.
	if err := c.SetMemoryModel("nope/x"); err == nil {
		t.Fatal("an unknown provider must be rejected")
	}
	if err := c.SetMemoryModel("acme/acme/small"); err != nil {
		t.Fatal(err)
	}
	if a.Runner.BackgroundModel() != "acme/acme/small" {
		t.Fatalf("background model: %s", a.Runner.BackgroundModel())
	}
	if info, _ = c.Memory(ctx); info.ModelWindow != 32_000 {
		t.Fatalf("memory model window: %d", info.ModelWindow)
	}

	// Budget: validated, live, saved; the legacy key goes.
	if err := c.SetMemoryBudget(tui.MemoryBudget{ObserveAt: 10_000, ReflectAt: 12_000, BufferEvery: 2000, KeepRecent: 10_000}); err == nil {
		t.Fatal("keep recent must be below observe at")
	}
	if err := c.SetMemoryBudget(tui.MemoryBudget{ObserveAt: 12_000, ReflectAt: 16_000, BufferEvery: -1, KeepRecent: 2400}); err != nil {
		t.Fatal(err)
	}
	if mc := a.Runner.Memory(); mc.ObserveAtTokens != 12_000 || mc.ReflectAtTokens != 16_000 || mc.BufferEveryTokens != -1 || mc.BlockAtTokens != 14_400 {
		t.Fatalf("runner memory: %+v", mc)
	}

	// Learning: live and saved.
	if err := c.SetLearning(tui.LearningSettings{Enabled: false, IdleMinutes: 0}); err == nil {
		t.Fatal("idle minutes must be at least 1")
	}
	if err := c.SetLearning(tui.LearningSettings{Enabled: false, IdleMinutes: 25, Skills: false}); err != nil {
		t.Fatal(err)
	}
	if on, idle, skills := a.Learner.Settings(); on || idle != 25*time.Minute || skills {
		t.Fatalf("learner: %v %v %v", on, idle, skills)
	}

	// Everything survives a restart.
	saved, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Agent.BackgroundModel != "acme/acme/small" || saved.Agent.CompactAtTokens != 0 ||
		saved.Memory.ObserveAtTokens != 12_000 || saved.Memory.BufferEveryTokens != -1 ||
		saved.LearningEnabled() || saved.LearnSkills() || saved.Learning.IdleMinutes != 25 {
		t.Fatalf("saved config: agent=%+v memory=%+v learning=%+v", saved.Agent, saved.Memory, saved.Learning)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), "compact_at_tokens") {
		t.Fatalf("legacy key kept:\n%s", raw)
	}
	if err := c.SetMemoryModel(""); err != nil || a.Runner.BackgroundModel() != "acme/acme/large" {
		t.Fatalf("back to the chat model: %v %s", err, a.Runner.BackgroundModel())
	}
}
