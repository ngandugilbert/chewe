package secrets

import (
	"slices"
	"testing"
)

func TestFilterDropsHiddenOnly(t *testing.T) {
	t.Cleanup(reset)
	reset()
	Hide("ANTHROPIC_API_KEY")
	HideIfSecret("SLACK_BOT_TOKEN", "HOME", "TZ")

	got := Filter([]string{"ANTHROPIC_API_KEY=sk", "SLACK_BOT_TOKEN=xoxb", "HOME=/h", "TZ=UTC", "PATH=/bin", "=C:=C:\\"})
	want := []string{"HOME=/h", "TZ=UTC", "PATH=/bin", "=C:=C:\\"}
	if !slices.Equal(got, want) {
		t.Fatalf("Filter = %v, want %v", got, want)
	}
}

func TestHiddenNames(t *testing.T) {
	t.Cleanup(reset)
	reset()
	HideIfSecret("OPENAI_API_KEY", "GITHUB_TOKEN", "DISCORD_PASSWORD", "LANG", "OLLAMA_HOST")
	for name, want := range map[string]bool{
		"OPENAI_API_KEY": true, "GITHUB_TOKEN": true, "DISCORD_PASSWORD": true,
		"LANG": false, "OLLAMA_HOST": false, "UNRELATED_KEY": false,
	} {
		if Hidden(name) != want {
			t.Errorf("Hidden(%s) = %v, want %v", name, !want, want)
		}
	}
}

// reset clears the set between tests.
func reset() {
	mu.Lock()
	names = map[string]bool{}
	mu.Unlock()
}
