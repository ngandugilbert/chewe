package builtin

import (
	"context"
	"net"
	"runtime"
	"strings"
	"testing"

	"github.com/chewe-ai/chewe/internal/secrets"
	"github.com/chewe-ai/chewe/internal/tools"
)

func TestPublicIP(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "1.1.1.1": true, "2606:4700:4700::1111": true,
		"127.0.0.1": false, "10.0.0.5": false, "192.168.1.1": false, "172.16.0.1": false,
		"169.254.169.254": false, // cloud metadata
		"100.100.100.100": false, // Tailscale (CGNAT)
		"0.0.0.1":         false, "0.0.0.0": false, "224.0.0.1": false, "255.255.255.255": false,
		"::1": false, "fe80::1": false, "fd00::1": false, "::ffff:127.0.0.1": false, "64:ff9b::a00:1": false,
	} {
		if got := publicIP(net.ParseIP(addr)); got != want {
			t.Errorf("publicIP(%s) = %v, want %v", addr, got, want)
		}
	}
}

func TestWebFetchRefusesPrivateAddresses(t *testing.T) {
	_, err := WebFetch(false).Run(context.Background(), tools.Call{Args: []byte(`{"url":"http://127.0.0.1:1/"}`)})
	if err == nil || !strings.Contains(err.Error(), "private address") {
		t.Fatalf("fetched loopback: %v", err)
	}
}

func TestShellDoesNotSeeChewesSecrets(t *testing.T) {
	t.Setenv("CHEWE_TEST_API_KEY", "sk-should-not-leak")
	t.Setenv("CHEWE_TEST_VISIBLE", "visible-value")
	secrets.Hide("CHEWE_TEST_API_KEY")
	_, ts := shellTools(t)
	cmd := "echo \"[$CHEWE_TEST_API_KEY][$CHEWE_TEST_VISIBLE]\""
	if runtime.GOOS == "windows" {
		cmd = `Write-Output "[$env:CHEWE_TEST_API_KEY][$env:CHEWE_TEST_VISIBLE]"`
	}
	out := run(t, ts["shell"], context.Background(), map[string]any{"command": cmd})
	if strings.Contains(out, "sk-should-not-leak") || !strings.Contains(out, "[][visible-value]") {
		t.Fatalf("shell environment wrong: %q", out)
	}
}
