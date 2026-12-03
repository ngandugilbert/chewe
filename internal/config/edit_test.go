package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEditorPreservesCommentsAndStoresSecrets(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "chewe.yaml")
	if created, err := Bootstrap(path); err != nil || !created {
		t.Fatalf("bootstrap: %v %v", created, err)
	}
	e := &Editor{Path: path}
	if err := e.SetSecret("TEST_CHEWE_KEY", "sk-123"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Unsetenv("TEST_CHEWE_KEY") })
	if err := e.Set("providers.nvidia", map[string]any{"type": "openai", "base_url": "https://x/v1", "api_key": "${TEST_CHEWE_KEY}"}); err != nil {
		t.Fatal(err)
	}
	if err := e.Set("agent.model", "nvidia/some/model"); err != nil {
		t.Fatal(err)
	}
	if err := e.Set("channels.discord.owners", []string{"42"}); err != nil {
		t.Fatal(err)
	}

	raw, _ := os.ReadFile(path)
	s := string(raw)
	for _, want := range []string{"# Chewe configuration", "# chosen with /model", "model: nvidia/some/model", "api_key: ${TEST_CHEWE_KEY}", "- \"42\""} {
		if !strings.Contains(s, want) {
			t.Errorf("config missing %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, "sk-123") {
		t.Fatal("secret leaked into the config file")
	}
	env, _ := os.ReadFile(filepath.Join(dir, ".env"))
	if !strings.Contains(string(env), "TEST_CHEWE_KEY=sk-123") {
		t.Fatalf(".env: %s", env)
	}

	os.Unsetenv("TEST_CHEWE_KEY")
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.Providers["nvidia"].APIKey != "sk-123" || c.Agent.Model != "nvidia/some/model" || c.Path != path {
		t.Fatalf("loaded: %+v model=%q", c.Providers["nvidia"], c.Agent.Model)
	}

	// Replace the key, then delete the provider and the key.
	if err := e.SetSecret("TEST_CHEWE_KEY", "sk-456"); err != nil {
		t.Fatal(err)
	}
	env, _ = os.ReadFile(filepath.Join(dir, ".env"))
	if strings.Count(string(env), "TEST_CHEWE_KEY=") != 1 || !strings.Contains(string(env), "sk-456") {
		t.Fatalf(".env after replace: %s", env)
	}
	if err := e.Delete("providers.nvidia"); err != nil {
		t.Fatal(err)
	}
	if err := e.SetSecret("TEST_CHEWE_KEY", ""); err != nil {
		t.Fatal(err)
	}
	raw, _ = os.ReadFile(path)
	env, _ = os.ReadFile(filepath.Join(dir, ".env"))
	if strings.Contains(string(raw), "nvidia:") || strings.Contains(string(env), "TEST_CHEWE_KEY") {
		t.Fatalf("not removed:\n%s\n%s", raw, env)
	}
}

func TestEmptyConfigLoads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chewe.yaml")
	os.WriteFile(path, []byte(Starter), 0o600)
	c, err := Load(path)
	if err != nil {
		t.Fatalf("starter config should load with no providers: %v", err)
	}
	if c.Agent.Model != "" || len(c.Providers) != 0 {
		t.Fatalf("%+v", c.Agent)
	}
}

func TestThemeSettingIsSavedAndLoaded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chewe.yaml")
	if _, err := Bootstrap(path); err != nil {
		t.Fatal(err)
	}
	e := &Editor{Path: path}
	for _, id := range []string{"nord", "dracula"} { // create, then replace
		if err := e.Set("ui.theme", id); err != nil {
			t.Fatal(err)
		}
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.UI.Theme != "dracula" {
		t.Fatalf("theme = %q", c.UI.Theme)
	}
}
