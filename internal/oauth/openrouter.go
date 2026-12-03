package oauth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Provider logins: providers that let third-party apps sign their users in
// with OAuth. The result is an API key, saved like a pasted one.
//
// Claude (Pro/Max) and ChatGPT subscriptions are not here: their sign-ins
// are reserved for the providers' own apps, so using them from chewe would
// mean posing as those apps.

// ProviderLogin signs in to a model provider and yields an API key.
type ProviderLogin struct {
	Provider string
	Name     string
	// Start begins the sign-in; save receives the API key when it finishes.
	Start func(b *Broker, save func(context.Context, string) error) (*Pending, error)
}

// ProviderLogins lists the providers that offer a browser sign-in.
var ProviderLogins = map[string]ProviderLogin{
	"openrouter": {Provider: "openrouter", Name: "OpenRouter", Start: func(b *Broker, save func(context.Context, string) error) (*Pending, error) {
		return OpenRouter{}.Start(b, save)
	}},
}

// OpenRouter is OpenRouter's PKCE login (openrouter.ai/docs: OAuth PKCE).
// Any localhost callback port is allowed; the code is exchanged for a
// regular API key.
type OpenRouter struct {
	// Base overrides https://openrouter.ai (tests).
	Base string
	HTTP *http.Client
}

// Start begins the sign-in; save receives the API key.
func (o OpenRouter) Start(b *Broker, save func(context.Context, string) error) (*Pending, error) {
	base := o.Base
	if base == "" {
		base = "https://openrouter.ai"
	}
	hc := o.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	verifier := Verifier()
	return b.Start(Flow{
		Name: "OpenRouter",
		AuthURL: func(redirectURI, state string) (string, error) {
			// OpenRouter returns only ?code=; carry the state in the
			// callback URL so the callback still matches this sign-in.
			cb := redirectURI + "?state=" + url.QueryEscape(state)
			q := url.Values{"callback_url": {cb}, "code_challenge": {S256(verifier)}, "code_challenge_method": {"S256"}}
			return base + "/auth?" + q.Encode(), nil
		},
		Finish: func(ctx context.Context, code, _, _ string) error {
			body, _ := json.Marshal(map[string]string{"code": code, "code_verifier": verifier, "code_challenge_method": "S256"})
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/v1/auth/keys", strings.NewReader(string(body)))
			if err != nil {
				return err
			}
			req.Header.Set("Content-Type", "application/json")
			resp, err := hc.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			var out struct {
				Key string `json:"key"`
			}
			if resp.StatusCode >= 300 || json.Unmarshal(b, &out) != nil || out.Key == "" {
				return fmt.Errorf("OpenRouter refused the sign-in: HTTP %d: %s", resp.StatusCode, snippet(b))
			}
			return save(ctx, out.Key)
		},
	})
}
