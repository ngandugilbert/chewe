package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Settings are what a server's config may fix in advance (the "oauth"
// object of an .mcp.json entry). All optional.
type Settings struct {
	ClientID     string `json:"clientId,omitempty"`
	ClientSecret string `json:"clientSecret,omitempty"`
	CallbackPort int    `json:"callbackPort,omitempty"`
	Scopes       string `json:"scopes,omitempty"`
	// AuthServerMetadataURL skips discovery.
	AuthServerMetadataURL string `json:"authServerMetadataUrl,omitempty"`
}

// Challenge is what a server said when it refused a request (RFC 6750
// WWW-Authenticate: Bearer resource_metadata="…", scope="…").
type Challenge struct {
	ResourceMetadata string
	Scope            string
}

// ParseChallenge reads a WWW-Authenticate header.
func ParseChallenge(header string) Challenge {
	var c Challenge
	for _, part := range splitParams(header) {
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		if i := strings.LastIndexByte(k, ' '); i >= 0 { // "Bearer resource_metadata"
			k = k[i+1:]
		}
		v = strings.Trim(strings.TrimSpace(v), `"`)
		switch k {
		case "resource_metadata":
			c.ResourceMetadata = v
		case "scope":
			c.Scope = v
		}
	}
	return c
}

// splitParams splits on commas outside quotes.
func splitParams(s string) []string {
	var out []string
	var cur strings.Builder
	quoted := false
	for _, r := range s {
		switch {
		case r == '"':
			quoted = !quoted
			cur.WriteRune(r)
		case r == ',' && !quoted:
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteRune(r)
		}
	}
	return append(out, cur.String())
}

// MCP signs in to MCP servers (the MCP authorization spec: protected
// resource metadata, authorization server discovery, dynamic client
// registration, PKCE and resource indicators) and keeps their tokens fresh.
type MCP struct {
	Store  *Store
	Broker *Broker
	// ClientName is shown on the server's consent page.
	ClientName string
	HTTP       *http.Client

	mu      sync.Mutex
	refresh map[string]*sync.Mutex
}

func key(serverURL string) string { return "mcp:" + Canonical(serverURL) }

// Canonical is a server's resource identifier: lower-case scheme and
// host, no fragment or trailing slash.
func Canonical(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return raw
	}
	u.Scheme, u.Host = strings.ToLower(u.Scheme), strings.ToLower(u.Host)
	u.Fragment, u.RawFragment = "", ""
	if u.Path == "/" {
		u.Path = ""
	}
	return u.String()
}

func (m *MCP) client() *http.Client {
	if m.HTTP != nil {
		return m.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

// SignedIn reports whether a token is kept for the server.
func (m *MCP) SignedIn(serverURL string) bool {
	e := m.Store.Get(key(serverURL))
	return e != nil && e.Token != nil && e.Token.AccessToken != ""
}

// SignOut forgets the server's token (the registered client is kept).
func (m *MCP) SignOut(serverURL string) error {
	return m.Store.Update(key(serverURL), func(e *Entry) { e.Token = nil })
}

// Token returns an access token for the server, refreshing it when it is
// about to expire or force is set. It returns "" (no error) when there is
// no usable token: the request then goes out unauthenticated and the
// server's refusal starts a sign-in.
func (m *MCP) Token(ctx context.Context, serverURL string, force bool) (string, error) {
	k := key(serverURL)
	m.mu.Lock()
	if m.refresh == nil {
		m.refresh = map[string]*sync.Mutex{}
	}
	lock := m.refresh[k]
	if lock == nil {
		lock = &sync.Mutex{}
		m.refresh[k] = lock
	}
	m.mu.Unlock()
	lock.Lock() // one refresh at a time: refresh tokens may rotate
	defer lock.Unlock()

	e := m.Store.Get(k)
	if e == nil || e.Token == nil {
		return "", nil
	}
	if e.Token.Valid() && !force {
		return e.Token.AccessToken, nil
	}
	if e.Token.RefreshToken == "" || e.Client == nil || e.TokenEndpoint == "" {
		return "", nil
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {e.Token.RefreshToken}}
	if e.Resource != "" {
		form.Set("resource", e.Resource)
	}
	tok, err := m.tokenRequest(ctx, e.TokenEndpoint, e.Client, form)
	if err != nil {
		// The refresh token is dead: forget it so the next refusal asks
		// for a sign-in instead of failing the same way.
		_ = m.Store.Update(k, func(e *Entry) { e.Token = nil })
		return "", nil
	}
	if tok.RefreshToken == "" {
		tok.RefreshToken = e.Token.RefreshToken
	}
	if err := m.Store.Update(k, func(e *Entry) { e.Token = tok }); err != nil {
		return "", err
	}
	return tok.AccessToken, nil
}

type resourceMetadata struct {
	Resource             string   `json:"resource"`
	AuthorizationServers []string `json:"authorization_servers"`
	ScopesSupported      []string `json:"scopes_supported"`
}

type serverMetadata struct {
	Issuer                string   `json:"issuer"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	RegistrationEndpoint  string   `json:"registration_endpoint"`
	ScopesSupported       []string `json:"scopes_supported"`
	ChallengeMethods      []string `json:"code_challenge_methods_supported"`
	AuthMethods           []string `json:"token_endpoint_auth_methods_supported"`
}

// SignIn starts signing in to an MCP server. name is shown to the owner;
// c is what the server said when it refused (may be empty). The returned
// sign-in completes in the background (or through /auth); its tokens are
// then used by Token.
func (m *MCP) SignIn(ctx context.Context, name, serverURL string, c Challenge, s Settings) (*Pending, error) {
	k := key(serverURL)
	prm, err := m.resourceMetadata(ctx, serverURL, c.ResourceMetadata)
	if err != nil {
		return nil, err
	}
	resource := Canonical(serverURL)
	issuer := ""
	if prm != nil {
		if prm.Resource != "" {
			resource = prm.Resource
		}
		if len(prm.AuthorizationServers) > 0 {
			issuer = prm.AuthorizationServers[0]
		}
	}
	var meta *serverMetadata
	if s.AuthServerMetadataURL != "" {
		meta = &serverMetadata{}
		if err := m.getJSON(ctx, s.AuthServerMetadataURL, meta); err != nil {
			return nil, fmt.Errorf("authorization server metadata: %w", err)
		}
	} else {
		if issuer == "" { // servers from before protected resource metadata
			u, _ := url.Parse(serverURL)
			issuer = u.Scheme + "://" + u.Host
		}
		meta, err = m.serverMetadata(ctx, issuer)
		if err != nil {
			return nil, err
		}
	}
	if err := secureEndpoint(meta.AuthorizationEndpoint); err != nil {
		return nil, err
	}
	if err := secureEndpoint(meta.TokenEndpoint); err != nil {
		return nil, err
	}
	if len(meta.ChallengeMethods) > 0 && !slices.Contains(meta.ChallengeMethods, "S256") {
		return nil, errors.New("the server's sign-in doesn't support PKCE (S256), which is required")
	}

	scope := c.Scope
	if scope == "" {
		scope = s.Scopes
	}
	if scope == "" && prm != nil {
		scope = strings.Join(prm.ScopesSupported, " ")
	}
	if slices.Contains(meta.ScopesSupported, "offline_access") && !slices.Contains(strings.Fields(scope), "offline_access") {
		scope = strings.TrimSpace(scope + " offline_access")
	}

	saved := m.Store.Get(k)
	port := s.CallbackPort
	if port == 0 && saved != nil && saved.Client != nil && saved.Client.Registered && saved.Issuer == meta.Issuer {
		// A registered client is tied to its redirect URI: reuse its port.
		if u, err := url.Parse(saved.Client.RedirectURI); err == nil {
			port, _ = strconv.Atoi(u.Port())
		}
	}

	verifier := Verifier()
	var client *Client
	flow := Flow{
		Name: name,
		Port: port,
		AuthURL: func(redirectURI, state string) (string, error) {
			switch {
			case s.ClientID != "":
				client = &Client{ID: s.ClientID, Secret: s.ClientSecret, RedirectURI: redirectURI}
			case saved != nil && saved.Client != nil && saved.Client.Registered && saved.Issuer == meta.Issuer && saved.Client.RedirectURI == redirectURI:
				client = saved.Client
			case meta.RegistrationEndpoint != "":
				var err error
				client, err = m.register(ctx, meta, redirectURI)
				if err != nil {
					return "", err
				}
			default:
				return "", errors.New("the server doesn't let apps register themselves; add a client id to the server's config (\"oauth\": {\"clientId\": \"…\"} in .mcp.json)")
			}
			q := url.Values{
				"response_type":         {"code"},
				"client_id":             {client.ID},
				"redirect_uri":          {redirectURI},
				"state":                 {state},
				"code_challenge":        {S256(verifier)},
				"code_challenge_method": {"S256"},
				"resource":              {resource},
			}
			if scope != "" {
				q.Set("scope", scope)
			}
			return addQuery(meta.AuthorizationEndpoint, q), nil
		},
		Finish: func(ctx context.Context, code, iss, redirectURI string) error {
			if iss != "" && meta.Issuer != "" && strings.TrimSuffix(iss, "/") != strings.TrimSuffix(meta.Issuer, "/") {
				return fmt.Errorf("the sign-in came back from %s, not %s; refusing it", iss, meta.Issuer)
			}
			tok, err := m.tokenRequest(ctx, meta.TokenEndpoint, client, url.Values{
				"grant_type":    {"authorization_code"},
				"code":          {code},
				"redirect_uri":  {redirectURI},
				"code_verifier": {verifier},
				"resource":      {resource},
			})
			if err != nil {
				return err
			}
			return m.Store.Update(k, func(e *Entry) {
				e.Issuer, e.AuthEndpoint, e.TokenEndpoint = meta.Issuer, meta.AuthorizationEndpoint, meta.TokenEndpoint
				e.Resource, e.Scope, e.Client, e.Token = resource, scope, client, tok
			})
		},
	}
	return m.Broker.Start(flow)
}

// resourceMetadata fetches the server's protected resource metadata
// (RFC 9728), or returns nil when it publishes none.
func (m *MCP) resourceMetadata(ctx context.Context, serverURL, hinted string) (*resourceMetadata, error) {
	var tries []string
	if hinted != "" {
		tries = append(tries, hinted)
	}
	u, err := url.Parse(serverURL)
	if err != nil {
		return nil, err
	}
	origin := u.Scheme + "://" + u.Host
	if p := strings.TrimSuffix(u.Path, "/"); p != "" {
		tries = append(tries, origin+"/.well-known/oauth-protected-resource"+p)
	}
	tries = append(tries, origin+"/.well-known/oauth-protected-resource")
	for _, t := range tries {
		var md resourceMetadata
		if m.getJSON(ctx, t, &md) == nil && len(md.AuthorizationServers) > 0 {
			return &md, nil
		}
	}
	return nil, nil
}

// serverMetadata discovers an authorization server's endpoints (RFC 8414
// and OpenID Connect discovery, in the order the MCP spec gives).
func (m *MCP) serverMetadata(ctx context.Context, issuer string) (*serverMetadata, error) {
	u, err := url.Parse(issuer)
	if err != nil {
		return nil, err
	}
	origin := u.Scheme + "://" + u.Host
	p := strings.TrimSuffix(u.Path, "/")
	var tries []string
	if p != "" {
		tries = []string{
			origin + "/.well-known/oauth-authorization-server" + p,
			origin + "/.well-known/openid-configuration" + p,
			origin + p + "/.well-known/openid-configuration",
		}
	} else {
		tries = []string{origin + "/.well-known/oauth-authorization-server", origin + "/.well-known/openid-configuration"}
	}
	for _, t := range tries {
		var md serverMetadata
		if m.getJSON(ctx, t, &md) != nil || md.AuthorizationEndpoint == "" || md.TokenEndpoint == "" {
			continue
		}
		if md.Issuer != "" && strings.TrimSuffix(md.Issuer, "/") != strings.TrimSuffix(issuer, "/") {
			return nil, fmt.Errorf("authorization server metadata names issuer %s, expected %s", md.Issuer, issuer)
		}
		if md.Issuer == "" {
			md.Issuer = issuer
		}
		return &md, nil
	}
	// Servers from before discovery: the default endpoints at the root.
	if p == "" {
		return &serverMetadata{Issuer: issuer, AuthorizationEndpoint: origin + "/authorize", TokenEndpoint: origin + "/token", RegistrationEndpoint: origin + "/register"}, nil
	}
	return nil, fmt.Errorf("couldn't find how to sign in to %s", issuer)
}

// register makes a client with dynamic client registration (RFC 7591).
func (m *MCP) register(ctx context.Context, meta *serverMetadata, redirectURI string) (*Client, error) {
	if err := secureEndpoint(meta.RegistrationEndpoint); err != nil {
		return nil, err
	}
	name := m.ClientName
	if name == "" {
		name = "chewe"
	}
	body, _ := json.Marshal(map[string]any{
		"client_name":                name,
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
		"application_type":           "native",
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, meta.RegistrationEndpoint, strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := m.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("registering with the server: %w", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("registering with the server: HTTP %d: %s", resp.StatusCode, snippet(b))
	}
	var out struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		AuthMethod   string `json:"token_endpoint_auth_method"`
	}
	if err := json.Unmarshal(b, &out); err != nil || out.ClientID == "" {
		return nil, fmt.Errorf("registering with the server: unreadable reply %s", snippet(b))
	}
	return &Client{ID: out.ClientID, Secret: out.ClientSecret, AuthMethod: out.AuthMethod, RedirectURI: redirectURI, Registered: true}, nil
}

// tokenRequest posts to a token endpoint and reads the token.
func (m *MCP) tokenRequest(ctx context.Context, endpoint string, c *Client, form url.Values) (*Token, error) {
	return tokenRequest(ctx, m.client(), endpoint, c, form)
}

func tokenRequest(ctx context.Context, hc *http.Client, endpoint string, c *Client, form url.Values) (*Token, error) {
	basic := c.Secret != "" && c.AuthMethod != "client_secret_post"
	if !basic {
		form.Set("client_id", c.ID)
		if c.Secret != "" {
			form.Set("client_secret", c.Secret)
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	if basic {
		req.SetBasicAuth(url.QueryEscape(c.ID), url.QueryEscape(c.Secret))
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out struct {
		AccessToken  string `json:"access_token"`
		TokenType    string `json:"token_type"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		Scope        string `json:"scope"`
		Error        string `json:"error"`
		Description  string `json:"error_description"`
	}
	_ = json.Unmarshal(b, &out)
	if resp.StatusCode >= 300 || out.AccessToken == "" {
		if out.Error != "" {
			return nil, fmt.Errorf("token request refused: %s %s", out.Error, out.Description)
		}
		return nil, fmt.Errorf("token request failed: HTTP %d: %s", resp.StatusCode, snippet(b))
	}
	t := &Token{AccessToken: out.AccessToken, TokenType: out.TokenType, RefreshToken: out.RefreshToken, Scope: out.Scope}
	if out.ExpiresIn > 0 {
		t.Expiry = time.Now().Add(time.Duration(out.ExpiresIn) * time.Second)
	}
	return t, nil
}

func (m *MCP) getJSON(ctx context.Context, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("MCP-Protocol-Version", "2025-06-18")
	resp, err := m.client().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v)
}

// secureEndpoint refuses sign-in endpoints that aren't HTTPS (except on
// this computer, for local servers).
func secureEndpoint(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("bad sign-in endpoint %q", raw)
	}
	if u.Scheme == "https" {
		return nil
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); u.Scheme == "http" && (host == "localhost" || (ip != nil && ip.IsLoopback())) {
		return nil
	}
	return fmt.Errorf("refusing to sign in over an insecure address (%s)", raw)
}

func addQuery(endpoint string, q url.Values) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return endpoint + "?" + q.Encode()
	}
	existing := u.Query()
	for k, v := range q {
		existing[k] = v
	}
	u.RawQuery = existing.Encode()
	return u.String()
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}
