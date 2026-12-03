// Package copilot uses a GitHub Copilot subscription as a model provider.
//
// Copilot serves every model behind one endpoint but speaks three
// protocols: Anthropic Messages for Claude models (under /v1), the
// Responses API for GPT-5 and later, and Chat Completions for the rest.
// The account's /models listing says which each model takes; this provider
// reads it and routes each request to the matching client.
//
// The token is a GitHub user token (from the device sign-in in the oauth
// package, the GitHub CLI, or a fine-grained token with the Copilot
// Requests permission). The account needs Copilot access.
package copilot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/chewe-ai/chewe/internal/llm"
	"github.com/chewe-ai/chewe/internal/provider/anthropic"
	"github.com/chewe-ai/chewe/internal/provider/openai"
)

// DefaultBaseURL is Copilot's API on GitHub.com. Enterprise accounts and
// some plans use another; the sign-in discovers it.
const DefaultBaseURL = "https://api.githubcopilot.com"

// APIVersion is the X-GitHub-Api-Version sent with Copilot requests.
const APIVersion = "2026-08-01"

// Config for the provider.
type Config struct {
	Name    string // provider name in model refs; default "github-copilot"
	Token   string // GitHub user token
	BaseURL string // the account's Copilot API endpoint; default DefaultBaseURL
	// UserAgent identifies chewe, e.g. "chewe/1.2.0".
	UserAgent  string
	HTTPClient *http.Client
}

// Model is what Copilot says about one of the account's models.
type Model struct {
	ID, Name, Vendor string
	// Endpoint is "messages", "responses" or "chat".
	Endpoint      string
	Efforts       []string // reasoning efforts it accepts
	Adaptive      bool     // adaptive thinking (Claude on Messages)
	ContextWindow int
	MaxPrompt     int
	MaxOutput     int
	Vision        bool
	Tools         bool
	Picker        bool // shown in Copilot's model pickers
	Policy        string
}

// Provider implements llm.Provider and llm.ModelLister.
type Provider struct {
	cfg  Config
	http *http.Client

	chat      *openai.Provider
	responses *openai.Responses
	messages  *anthropic.Provider

	mu      sync.Mutex
	models  map[string]Model
	fetched time.Time
}

// New constructs the provider.
func New(cfg Config) *Provider {
	if cfg.Name == "" {
		cfg.Name = "github-copilot"
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}
	if cfg.UserAgent == "" {
		cfg.UserAgent = "chewe"
	}
	p := &Provider{cfg: cfg, http: cfg.HTTPClient}
	if p.http == nil {
		p.http = &http.Client{Timeout: 30 * time.Second}
	}
	oc := openai.Config{Name: cfg.Name, BaseURL: cfg.BaseURL, APIKey: cfg.Token, Prepare: p.prepare,
		MaxTokensParam: "max_tokens", ReasoningEffort: true, HTTPClient: cfg.HTTPClient}
	p.chat = openai.New(oc)
	p.responses = openai.NewResponses(oc)
	p.messages = anthropic.New(anthropic.Config{Name: cfg.Name, BaseURL: cfg.BaseURL, AuthToken: cfg.Token, Proxy: true, Prepare: p.prepare})
	return p
}

// Name implements llm.Provider.
func (p *Provider) Name() string { return p.cfg.Name }

// prepare sets the headers Copilot expects on every call.
func (p *Provider) prepare(r *http.Request, req *llm.Request) {
	r.Header.Set("User-Agent", p.cfg.UserAgent)
	r.Header.Set("X-GitHub-Api-Version", APIVersion)
	r.Header.Del("X-Api-Key")
	r.Header.Set("Authorization", "Bearer "+p.cfg.Token)
	if req == nil {
		return
	}
	r.Header.Set("Openai-Intent", "conversation-edits")
	// Calls that continue a turn after tool results, and the assistant's
	// own background calls, are agent-initiated; only a person's message
	// starts a user-initiated request.
	initiator := "user"
	if req.Background || !fromPerson(req.Messages) {
		initiator = "agent"
	}
	r.Header.Set("X-Initiator", initiator)
	if hasImages(req.Messages) {
		r.Header.Set("Copilot-Vision-Request", "true")
	}
	// Copilot's Messages endpoint is the plain one, not the SDK's beta path.
	if q := r.URL.Query(); q.Has("beta") {
		q.Del("beta")
		r.URL.RawQuery = q.Encode()
	}
}

// fromPerson reports whether the conversation ends with something a person
// wrote (not only tool results).
func fromPerson(msgs []llm.Message) bool {
	if len(msgs) == 0 {
		return true
	}
	last := msgs[len(msgs)-1]
	if last.Role != llm.RoleUser {
		return false
	}
	for _, part := range last.Parts {
		if part.Kind != llm.PartToolResult {
			return true
		}
	}
	return false
}

func hasImages(msgs []llm.Message) bool {
	for _, m := range msgs {
		for _, part := range m.Parts {
			if part.Kind == llm.PartImage {
				return true
			}
		}
	}
	return false
}

// Stream implements llm.Provider.
func (p *Provider) Stream(ctx context.Context, req *llm.Request, on llm.EventFunc) (*llm.Response, error) {
	m := p.model(ctx, req.Model)
	r := *req
	if m.MaxOutput > 0 && (r.MaxTokens <= 0 || r.MaxTokens > m.MaxOutput) {
		r.MaxTokens = m.MaxOutput
	}
	r.Effort = effortFor(m, r.Effort)
	var resp *llm.Response
	var err error
	switch m.Endpoint {
	case "messages":
		if !m.Adaptive {
			r.ShowThinking = false
		}
		resp, err = p.messages.Stream(ctx, &r, on)
	case "responses":
		resp, err = p.responses.Stream(ctx, &r, on)
	default:
		resp, err = p.chat.Stream(ctx, &r, on)
	}
	return resp, explain(err)
}

// explain adds what to do to errors only the owner can fix.
func explain(err error) error {
	le, ok := err.(*llm.Error)
	if !ok {
		return err
	}
	switch {
	case le.Kind == llm.ErrAuth:
		le.Err = fmt.Errorf("%w (sign in again with /login github-copilot; the account needs Copilot access)", le.Err)
	case le.Status == http.StatusForbidden || strings.Contains(strings.ToLower(le.Error()), "not enabled") || strings.Contains(strings.ToLower(le.Error()), "policy"):
		le.Err = fmt.Errorf("%w (the model may need enabling in your Copilot settings on github.com, or isn't in your plan)", le.Err)
	}
	return le
}

// effortFor maps a neutral effort onto what the model accepts.
func effortFor(m Model, e llm.Effort) llm.Effort {
	if e == llm.EffortDefault || len(m.Efforts) == 0 {
		return llm.EffortDefault
	}
	if m.Endpoint == "messages" && !m.Adaptive {
		return llm.EffortDefault
	}
	if slices.Contains(m.Efforts, string(e)) {
		return e
	}
	if e == llm.EffortMax || e == llm.EffortHigh {
		return llm.Effort(m.Efforts[len(m.Efforts)-1]) // the deepest it offers
	}
	return llm.EffortDefault
}

// model returns what is known about a model, fetching the list when stale.
// Models missing from the list get the endpoint Copilot uses for their
// family.
func (p *Provider) model(ctx context.Context, id string) Model {
	p.mu.Lock()
	stale := p.models == nil || time.Since(p.fetched) > 15*time.Minute
	p.mu.Unlock()
	if stale {
		if _, err := p.fetch(ctx); err != nil && p.models == nil {
			return Model{ID: id, Endpoint: fallbackEndpoint(id)}
		}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if m, ok := p.models[id]; ok {
		return m
	}
	return Model{ID: id, Endpoint: fallbackEndpoint(id)}
}

// fallbackEndpoint is the endpoint for models whose listing doesn't say:
// GPT-5 and later (except GPT-5 mini), Grok and MAI Code use Responses,
// Claude uses Messages, the rest Chat Completions.
func fallbackEndpoint(id string) string {
	switch {
	case strings.HasPrefix(id, "claude-"):
		return "messages"
	case strings.HasPrefix(id, "grok-"), strings.HasPrefix(id, "mai-code-"):
		return "responses"
	case strings.HasPrefix(id, "gpt-"):
		var major int
		if _, err := fmt.Sscanf(id, "gpt-%d", &major); err == nil && major >= 5 && !strings.HasPrefix(id, "gpt-5-mini") {
			return "responses"
		}
	}
	return "chat"
}

type remoteModel struct {
	ID                 string   `json:"id"`
	Name               string   `json:"name"`
	Vendor             string   `json:"vendor"`
	ModelPickerEnabled bool     `json:"model_picker_enabled"`
	SupportedEndpoints []string `json:"supported_endpoints"`
	Policy             *struct {
		State string `json:"state"`
	} `json:"policy"`
	Capabilities struct {
		Type   string `json:"type"`
		Family string `json:"family"`
		Limits *struct {
			MaxContextWindowTokens int `json:"max_context_window_tokens"`
			MaxOutputTokens        int `json:"max_output_tokens"`
			MaxPromptTokens        int `json:"max_prompt_tokens"`
		} `json:"limits"`
		Supports struct {
			ToolCalls        *bool    `json:"tool_calls"`
			Vision           bool     `json:"vision"`
			ReasoningEffort  []string `json:"reasoning_effort"`
			AdaptiveThinking bool     `json:"adaptive_thinking"`
		} `json:"supports"`
	} `json:"capabilities"`
}

// Fetch reads the account's models.
func (p *Provider) fetch(ctx context.Context) (map[string]Model, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.BaseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	p.prepare(req, nil)
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, llm.AsError(err, p.cfg.Name, "")
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode >= 300 {
		return nil, explain(&llm.Error{Kind: llm.ClassifyStatus(resp.StatusCode), Provider: p.cfg.Name, Status: resp.StatusCode,
			Err: fmt.Errorf("listing models: %s", strings.TrimSpace(string(body[:min(len(body), 400)])))})
	}
	var list struct {
		Data []json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("unexpected /models response: %w", err)
	}
	models := map[string]Model{}
	for _, raw := range list.Data {
		var rm remoteModel
		if json.Unmarshal(raw, &rm) != nil || rm.ID == "" {
			continue
		}
		if rm.Policy != nil && rm.Policy.State == "disabled" {
			continue
		}
		if rm.Capabilities.Type != "" && rm.Capabilities.Type != "chat" {
			continue // embeddings and the like
		}
		m := Model{ID: rm.ID, Name: rm.Name, Vendor: rm.Vendor, Picker: rm.ModelPickerEnabled,
			Vision: rm.Capabilities.Supports.Vision, Efforts: rm.Capabilities.Supports.ReasoningEffort,
			Adaptive: rm.Capabilities.Supports.AdaptiveThinking,
			Tools:    rm.Capabilities.Supports.ToolCalls != nil && *rm.Capabilities.Supports.ToolCalls}
		if rm.Policy != nil {
			m.Policy = rm.Policy.State
		}
		if l := rm.Capabilities.Limits; l != nil {
			m.ContextWindow, m.MaxPrompt, m.MaxOutput = l.MaxContextWindowTokens, l.MaxPromptTokens, l.MaxOutputTokens
			if m.ContextWindow == 0 {
				m.ContextWindow = l.MaxPromptTokens
			}
		}
		switch {
		case slices.Contains(rm.SupportedEndpoints, "/v1/messages"):
			m.Endpoint = "messages"
		case slices.Contains(rm.SupportedEndpoints, "/responses"):
			m.Endpoint = "responses"
		case slices.Contains(rm.SupportedEndpoints, "/chat/completions"):
			m.Endpoint = "chat"
		default:
			m.Endpoint = fallbackEndpoint(rm.ID)
		}
		models[m.ID] = m
	}
	p.mu.Lock()
	p.models, p.fetched = models, time.Now()
	p.mu.Unlock()
	return models, nil
}

// Models returns the account's models (fetching them).
func (p *Provider) Models(ctx context.Context) ([]Model, error) {
	ms, err := p.fetch(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]Model, 0, len(ms))
	for _, m := range ms {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// ListModels implements llm.ModelLister: the models the assistant can use
// (they must take tools), the ones Copilot shows in its pickers first.
func (p *Provider) ListModels(ctx context.Context) ([]llm.ModelInfo, error) {
	ms, err := p.Models(ctx)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(ms, func(i, j int) bool { return ms[i].Picker && !ms[j].Picker })
	var out []llm.ModelInfo
	for _, m := range ms {
		if !m.Tools {
			continue
		}
		out = append(out, llm.ModelInfo{ID: m.ID, Name: m.Name, OwnedBy: m.Vendor, ContextWindow: m.ContextWindow})
	}
	return out, nil
}
