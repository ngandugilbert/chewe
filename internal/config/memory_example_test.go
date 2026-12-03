package config

import (
	"os"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestExampleConfigMemorySection(t *testing.T) {
	raw, err := os.ReadFile("../../chewe.example.yaml")
	if err != nil {
		t.Skip("example config not found")
	}
	var c Config
	if err := yaml.Unmarshal(raw, &c); err != nil {
		t.Fatal(err)
	}
	if o, r := c.MemoryLimits(); o != 30000 || r != 40000 || c.Memory.KeepRecentTokens != 6000 {
		t.Fatalf("memory: observe=%d reflect=%d %+v", o, r, c.Memory)
	}
	// The old whole-history budget still bounds memory when memory: is unset.
	legacy := Config{Agent: AgentConfig{CompactAtTokens: 20000}}
	if o, r := legacy.MemoryLimits(); o != 10000 || r != 10000 {
		t.Fatalf("legacy: %d %d", o, r)
	}
}
