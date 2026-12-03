// Package secrets keeps chewe's own credentials (provider keys, channel
// tokens) out of the programs it starts. The config records every variable
// it reads a secret from; commands run by the shell tool and MCP servers get
// the environment without them, so a prompt-injected "env" can't print them.
package secrets

import (
	"os"
	"regexp"
	"strings"
	"sync"
)

var (
	mu    sync.RWMutex
	names = map[string]bool{}
)

// secretName matches variable names that hold credentials.
var secretName = regexp.MustCompile(`(?i)(KEY|TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIAL|AUTH|COOKIE|SESSION)`)

// Hide marks variables as chewe secrets.
func Hide(vars ...string) {
	mu.Lock()
	defer mu.Unlock()
	for _, v := range vars {
		if v = strings.TrimSpace(v); v != "" {
			names[normalize(v)] = true
		}
	}
}

// HideIfSecret marks variables whose names look like credentials; the config
// uses it for every ${NAME} it expands, so ${HOME} or ${TZ} stay visible.
func HideIfSecret(vars ...string) {
	for _, v := range vars {
		if secretName.MatchString(v) {
			Hide(v)
		}
	}
}

// Hidden reports whether a variable is a chewe secret.
func Hidden(name string) bool {
	mu.RLock()
	defer mu.RUnlock()
	return names[normalize(name)]
}

// Env returns the process environment without chewe's secrets, for
// commands chewe starts on the model's behalf.
func Env() []string {
	return Filter(os.Environ())
}

// Filter removes chewe's secrets from a KEY=VALUE list.
func Filter(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if k != "" && Hidden(k) {
			continue
		}
		out = append(out, kv)
	}
	return out
}

// normalize folds case on Windows, where variable names are case-insensitive.
func normalize(name string) string {
	if os.PathSeparator == '\\' {
		return strings.ToUpper(name)
	}
	return name
}
