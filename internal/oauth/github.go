package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

// GitHubClientID is chewe's GitHub OAuth app, used for the device sign-in.
// It is public (device flow needs no secret). Empty until the app is
// registered: then CHEWE_GITHUB_CLIENT_ID or the provider's client_id
// setting must name one (a GitHub OAuth app with device flow enabled).
var GitHubClientID = ""

// GitHubClient returns the client id to use: the configured one, the
// CHEWE_GITHUB_CLIENT_ID variable, or chewe's own.
func GitHubClient(configured string) string {
	for _, id := range []string{configured, os.Getenv("CHEWE_GITHUB_CLIENT_ID"), GitHubClientID} {
		if id = strings.TrimSpace(id); id != "" {
			return id
		}
	}
	return ""
}

// Test hooks: the HTTP client and the API base used for GitHub.
var (
	githubHTTP      = func() *http.Client { return &http.Client{Timeout: 30 * time.Second} }
	githubAPIBase   = func(domain string) string { return "" }
	githubWebScheme = "https://"
)

// ErrNoGitHubApp means no GitHub OAuth app is set up for the device sign-in.
var ErrNoGitHubApp = errors.New("device sign-in needs a GitHub OAuth app: create one at github.com/settings/developers (enable Device Flow) and set CHEWE_GITHUB_CLIENT_ID to its client id, or sign in with the GitHub CLI or a token instead")

// GitHubDevice is a device sign-in waiting for the owner.
type GitHubDevice struct {
	// Code is what the owner types at URL.
	Code, URL string
	// Domain is github.com or the GitHub Enterprise host.
	Domain string

	clientID   string
	deviceCode string
	interval   time.Duration
	expires    time.Time
	hc         *http.Client
}

// NormalizeGitHubDomain turns "https://company.ghe.com/" into
// "company.ghe.com"; empty means github.com.
func NormalizeGitHubDomain(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	s = strings.TrimPrefix(strings.TrimPrefix(s, "https://"), "http://")
	s = strings.TrimRight(s, "/")
	if s == "" {
		return "github.com"
	}
	return s
}

// StartGitHubDevice begins GitHub's device flow (RFC 8628) on domain
// (github.com or a GitHub Enterprise host).
func StartGitHubDevice(ctx context.Context, clientID, domain string) (*GitHubDevice, error) {
	if clientID == "" {
		return nil, ErrNoGitHubApp
	}
	domain = NormalizeGitHubDomain(domain)
	hc := githubHTTP()
	var out struct {
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
		Error           string `json:"error"`
		Description     string `json:"error_description"`
	}
	if err := postJSON(ctx, hc, githubWebScheme+domain+"/login/device/code", map[string]string{"client_id": clientID, "scope": "read:user"}, &out); err != nil {
		return nil, fmt.Errorf("starting the GitHub sign-in: %w", err)
	}
	if out.Error != "" || out.DeviceCode == "" {
		if out.Error == "device_flow_disabled" {
			return nil, errors.New("the GitHub app doesn't have Device Flow enabled (turn it on in the app's settings)")
		}
		return nil, fmt.Errorf("GitHub refused the sign-in: %s %s", out.Error, out.Description)
	}
	d := &GitHubDevice{Code: out.UserCode, URL: out.VerificationURI, Domain: domain, clientID: clientID,
		deviceCode: out.DeviceCode, interval: time.Duration(max(out.Interval, 1)) * time.Second, hc: hc}
	if out.ExpiresIn > 0 {
		d.expires = time.Now().Add(time.Duration(out.ExpiresIn) * time.Second)
	} else {
		d.expires = time.Now().Add(15 * time.Minute)
	}
	return d, nil
}

// Wait polls until the owner approves and returns the access token.
func (d *GitHubDevice) Wait(ctx context.Context) (string, error) {
	wait := d.interval
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(wait + time.Second): // a margin keeps GitHub from asking us to slow down
		}
		if time.Now().After(d.expires) {
			return "", errors.New("the code expired before it was entered; start again")
		}
		var out struct {
			AccessToken string `json:"access_token"`
			Error       string `json:"error"`
			Description string `json:"error_description"`
			Interval    int    `json:"interval"`
		}
		err := postJSON(ctx, d.hc, githubWebScheme+d.Domain+"/login/oauth/access_token", map[string]string{
			"client_id": d.clientID, "device_code": d.deviceCode, "grant_type": "urn:ietf:params:oauth:grant-type:device_code",
		}, &out)
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			continue // a network hiccup: keep polling until the code expires
		case out.AccessToken != "":
			return out.AccessToken, nil
		case out.Error == "authorization_pending":
		case out.Error == "slow_down":
			if out.Interval > 0 {
				wait = time.Duration(out.Interval) * time.Second
			} else {
				wait += 5 * time.Second
			}
		case out.Error == "access_denied":
			return "", errors.New("the sign-in was cancelled on GitHub")
		case out.Error == "expired_token":
			return "", errors.New("the code expired before it was entered; start again")
		default:
			return "", fmt.Errorf("GitHub sign-in failed: %s %s", out.Error, out.Description)
		}
	}
}

// CopilotAccess is what GitHub says about an account's Copilot access.
type CopilotAccess struct {
	// Endpoint is the account's Copilot API ("" = the default for its domain).
	Endpoint string
	// Plan is the Copilot plan, when GitHub reports it.
	Plan string
	// Login is the GitHub user name, when known.
	Login string
}

// CheckCopilot asks GitHub whether the token's account can use Copilot
// chat, and where its Copilot API is. A failed lookup isn't a refusal (the
// model listing that follows proves access either way); only an explicit
// "no" is an error.
func CheckCopilot(ctx context.Context, token, domain string) (CopilotAccess, error) {
	domain = NormalizeGitHubDomain(domain)
	api := "https://api.github.com"
	if domain != "github.com" {
		api = "https://api." + domain
	}
	if b := githubAPIBase(domain); b != "" {
		api = b
	}
	hc := githubHTTP()
	var acc CopilotAccess
	var user struct {
		Login string `json:"login"`
	}
	if getJSON(ctx, hc, api+"/user", token, &user) == nil {
		acc.Login = user.Login
	}
	var info struct {
		ChatEnabled         *bool  `json:"chat_enabled"`
		CanSignupForLimited bool   `json:"can_signup_for_limited"`
		Plan                string `json:"copilot_plan"`
		Endpoints           struct {
			API string `json:"api"`
		} `json:"endpoints"`
	}
	if getJSON(ctx, hc, api+"/copilot_internal/user", token, &info) != nil {
		return acc, nil
	}
	if info.ChatEnabled != nil && !*info.ChatEnabled {
		if info.CanSignupForLimited {
			return acc, errors.New("this GitHub account isn't signed up for Copilot; sign up (Copilot Free works) at https://github.com/features/copilot/plans and connect again")
		}
		return acc, errors.New("this GitHub account doesn't have Copilot access: it needs a Copilot subscription or a seat from its organization")
	}
	acc.Endpoint = strings.TrimRight(info.Endpoints.API, "/")
	acc.Plan = info.Plan
	return acc, nil
}

// CopilotEndpoint is the default Copilot API for a GitHub domain.
func CopilotEndpoint(domain string) string {
	domain = NormalizeGitHubDomain(domain)
	if domain == "github.com" {
		return "https://api.githubcopilot.com"
	}
	return "https://copilot-api." + domain
}

// GitHubCLIToken returns the token the GitHub CLI (gh) is signed in with
// on domain, if gh is installed and signed in.
func GitHubCLIToken(ctx context.Context, domain string) (string, error) {
	path, err := exec.LookPath("gh")
	if err != nil {
		return "", errors.New("the GitHub CLI (gh) isn't installed")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// #nosec G204 -- runs gh with a fixed subcommand; domain is only a host name argument
	out, err := exec.CommandContext(ctx, path, "auth", "token", "--hostname", NormalizeGitHubDomain(domain)).Output()
	tok := strings.TrimSpace(string(out))
	if err != nil || tok == "" {
		return "", errors.New("the GitHub CLI isn't signed in (run: gh auth login)")
	}
	return tok, nil
}

func postJSON(ctx context.Context, hc *http.Client, url string, body any, out any) error {
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(b)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "chewe")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet(data))
	}
	return nil
}

func getJSON(ctx context.Context, hc *http.Client, url, token string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", "chewe")
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(out)
}
