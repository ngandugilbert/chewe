package oauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestGitHubDeviceFlowAndCopilotCheck(t *testing.T) {
	var polls atomic.Int32
	chat := true
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	j := func(w http.ResponseWriter, v any) { _ = json.NewEncoder(w).Encode(v) }
	mux.HandleFunc("/login/device/code", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["client_id"] != "Ov-test" || body["scope"] != "read:user" {
			t.Errorf("device request %v", body)
		}
		j(w, map[string]any{"device_code": "dc", "user_code": "ABCD-1234", "verification_uri": "https://github.com/login/device", "interval": 0, "expires_in": 900})
	})
	mux.HandleFunc("/login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["device_code"] != "dc" || body["grant_type"] != "urn:ietf:params:oauth:grant-type:device_code" {
			t.Errorf("token request %v", body)
		}
		if polls.Add(1) < 2 {
			j(w, map[string]string{"error": "authorization_pending"})
			return
		}
		j(w, map[string]string{"access_token": "gho_x"})
	})
	mux.HandleFunc("/api/user", func(w http.ResponseWriter, r *http.Request) { j(w, map[string]string{"login": "octo"}) })
	mux.HandleFunc("/api/copilot_internal/user", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer gho_x" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		j(w, map[string]any{"chat_enabled": chat, "can_signup_for_limited": true, "copilot_plan": "individual",
			"endpoints": map[string]string{"api": "https://api.individual.githubcopilot.com/"}})
	})

	oldScheme, oldAPI := githubWebScheme, githubAPIBase
	githubWebScheme = "http://"
	githubAPIBase = func(string) string { return srv.URL + "/api" }
	defer func() { githubWebScheme, githubAPIBase = oldScheme, oldAPI }()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := StartGitHubDevice(ctx, "", "github.com"); err != ErrNoGitHubApp {
		t.Fatalf("no client id: %v", err)
	}
	d, err := StartGitHubDevice(ctx, "Ov-test", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	if d.Code != "ABCD-1234" {
		t.Fatalf("code %q", d.Code)
	}
	tok, err := d.Wait(ctx)
	if err != nil || tok != "gho_x" || polls.Load() != 2 {
		t.Fatalf("token %q %v after %d polls", tok, err, polls.Load())
	}
	acc, err := CheckCopilot(ctx, tok, "github.com")
	if err != nil || acc.Endpoint != "https://api.individual.githubcopilot.com" || acc.Login != "octo" {
		t.Fatalf("%+v %v", acc, err)
	}
	chat = false
	if _, err := CheckCopilot(ctx, tok, "github.com"); err == nil || !strings.Contains(err.Error(), "isn't signed up") {
		t.Fatalf("no entitlement: %v", err)
	}
	// A failed lookup isn't a refusal.
	if _, err := CheckCopilot(ctx, "bad", "github.com"); err != nil {
		t.Fatal(err)
	}
}

func TestGitHubDomains(t *testing.T) {
	if NormalizeGitHubDomain(" https://Company.GHE.com/ ") != "company.ghe.com" || NormalizeGitHubDomain("") != "github.com" {
		t.Fatal("normalize")
	}
	if CopilotEndpoint("") != "https://api.githubcopilot.com" || CopilotEndpoint("company.ghe.com") != "https://copilot-api.company.ghe.com" {
		t.Fatal("endpoint")
	}
	t.Setenv("CHEWE_GITHUB_CLIENT_ID", "from-env")
	if GitHubClient("") != "from-env" || GitHubClient("configured") != "configured" {
		t.Fatal("client id precedence")
	}
}
