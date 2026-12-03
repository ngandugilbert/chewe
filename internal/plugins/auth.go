package plugins

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/chewe-ai/chewe/internal/mcp"
	"github.com/chewe-ai/chewe/internal/oauth"
)

// statusSignIn starts the status of a server that needs the owner to sign in.
const statusSignIn = "needs sign-in"

// tokenSource returns the OAuth token source for an HTTP server, or nil.
func (m *Manager) tokenSource(cfg mcp.Server) mcp.TokenSource {
	if m.cfg.Auth == nil || cfg.Transport() != "http" {
		return nil
	}
	if _, fixed := cfg.Headers["Authorization"]; fixed {
		return nil // the config authenticates it already
	}
	url := cfg.URL
	return func(ctx context.Context, force bool) (string, error) {
		return m.cfg.Auth.Token(ctx, url, force)
	}
}

// authServer picks the HTTP server of a plugin to sign in to.
func (m *Manager) authServer(plugin, name string) (*server, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p := m.loaded[plugin]
	if p == nil {
		if _, ok := m.st.Plugins[plugin]; ok {
			return nil, fmt.Errorf("%s isn't loaded (disabled or broken); /plugins info %s", plugin, plugin)
		}
		return nil, fmt.Errorf("no plugin named %s", plugin)
	}
	var candidates []*server
	var names []string
	for n, cfg := range p.Servers {
		if cfg.Transport() != "http" {
			continue
		}
		names = append(names, n)
		s := m.servers[plugin+"/"+n]
		if s == nil {
			s = &server{plugin: plugin, name: n, cfg: cfg}
		}
		if name == "" || strings.EqualFold(n, name) {
			candidates = append(candidates, s)
		}
	}
	sort.Strings(names)
	switch {
	case len(names) == 0:
		return nil, fmt.Errorf("%s has no HTTP MCP servers to sign in to (servers it runs locally sign in their own way)", plugin)
	case len(candidates) == 0:
		return nil, fmt.Errorf("%s has no server %s; its HTTP servers: %s", plugin, name, strings.Join(names, ", "))
	case len(candidates) == 1:
		return candidates[0], nil
	}
	// Several: the one asking for a sign-in, if just one does.
	var waiting []*server
	for _, s := range candidates {
		if strings.HasPrefix(s.status, statusSignIn) {
			waiting = append(waiting, s)
		}
	}
	if len(waiting) == 1 {
		return waiting[0], nil
	}
	return nil, fmt.Errorf("%s has several servers; say which: /plugins login %s <%s>", plugin, plugin, strings.Join(names, "|"))
}

// Login starts signing in to a plugin's HTTP MCP server. When the sign-in
// completes the server is reconnected with its new token.
func (m *Manager) Login(ctx context.Context, plugin, serverName string) (*oauth.Pending, error) {
	if m.cfg.Auth == nil {
		return nil, errors.New("sign-ins aren't available in this mode")
	}
	s, err := m.authServer(plugin, serverName)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	challenge := s.challenge
	m.mu.Unlock()
	settings := oauth.Settings{}
	if s.cfg.OAuth != nil {
		settings = *s.cfg.OAuth
	}
	label := plugin
	if s.name != plugin {
		label += " (" + s.name + ")"
	}
	p, err := m.cfg.Auth.SignIn(ctx, label, s.cfg.URL, oauth.ParseChallenge(challenge), settings)
	if err != nil {
		return nil, err
	}
	go func() {
		<-p.Done()
		if err := p.Err(); err != nil {
			m.cfg.Log.Info("plugin sign-in did not finish", "plugin", plugin, "server", s.name, "err", err)
			return
		}
		m.cfg.Log.Info("signed in to plugin server", "plugin", plugin, "server", s.name)
		m.restartServer(plugin, s.name)
	}()
	return p, nil
}

// Logout forgets the token of a plugin's HTTP server and reconnects it.
func (m *Manager) Logout(plugin, serverName string) (string, error) {
	if m.cfg.Auth == nil {
		return "", errors.New("sign-ins aren't available in this mode")
	}
	s, err := m.authServer(plugin, serverName)
	if err != nil {
		return "", err
	}
	if !m.cfg.Auth.SignedIn(s.cfg.URL) {
		return "", fmt.Errorf("not signed in to %s", plugin)
	}
	if err := m.cfg.Auth.SignOut(s.cfg.URL); err != nil {
		return "", err
	}
	m.restartServer(plugin, s.name)
	return s.name, nil
}

// restartServer reconnects one server of a plugin.
func (m *Manager) restartServer(plugin, name string) {
	m.mu.Lock()
	key := plugin + "/" + name
	var old *mcp.Client
	if s := m.servers[key]; s != nil {
		s.cancel()
		if m.cfg.Registry != nil {
			m.cfg.Registry.Unregister(s.tools...)
		}
		old = s.client
		delete(m.servers, key)
	}
	m.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	m.startServers(plugin)
}

// loginCommand runs /plugins login.
func (m *Manager) loginCommand(ctx context.Context, fields []string) string {
	if len(fields) == 0 {
		var waiting []string
		for _, inf := range m.List() {
			for _, s := range inf.Servers {
				if strings.HasPrefix(s.Status, statusSignIn) {
					waiting = append(waiting, inf.Name+" ("+s.Name+")")
				}
			}
		}
		if len(waiting) == 0 {
			return "Usage: /plugins login <plugin> [server]. No plugin server is waiting for a sign-in."
		}
		return "Usage: /plugins login <plugin> [server]. Waiting for a sign-in: " + strings.Join(waiting, ", ")
	}
	server := ""
	if len(fields) > 1 {
		server = fields[1]
	}
	p, err := m.Login(ctx, fields[0], server)
	if err != nil {
		return "Can't sign in: " + err.Error()
	}
	return p.Instructions()
}

// logoutCommand runs /plugins logout.
func (m *Manager) logoutCommand(fields []string) string {
	if len(fields) == 0 {
		return "Usage: /plugins logout <plugin> [server]"
	}
	server := ""
	if len(fields) > 1 {
		server = fields[1]
	}
	name, err := m.Logout(fields[0], server)
	if err != nil {
		return "Can't sign out: " + err.Error()
	}
	return "Signed out of " + fields[0] + " (" + name + "). Its tools return after you sign in again: /plugins login " + fields[0]
}
