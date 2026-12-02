package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDotEnvFeedsConfig(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, ".env"), []byte("# secrets\nCHEWE_TEST_KEY=\"abc123\"\nexport CHEWE_TEST_URL=http://x\n"), 0o600)
	os.WriteFile(filepath.Join(dir, "chewe.yaml"), []byte("providers:\n  p:\n    type: openai\n    base_url: ${CHEWE_TEST_URL}\n    api_key: ${CHEWE_TEST_KEY}\n"), 0o600)
	t.Cleanup(func() { os.Unsetenv("CHEWE_TEST_KEY"); os.Unsetenv("CHEWE_TEST_URL") })
	c, err := Load(filepath.Join(dir, "chewe.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if p := c.Providers["p"]; p.APIKey != "abc123" || p.BaseURL != "http://x" {
		t.Fatalf("got %+v", p)
	}
}
