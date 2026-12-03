// Package openai adapts any OpenAI-compatible Chat Completions endpoint to
// llm.Provider: OpenAI itself, OpenRouter, Groq, Together, Mistral, DeepSeek,
// Google Gemini's OpenAI endpoint, and local servers (Ollama, LM Studio, vLLM,
// llama.cpp). It speaks plain HTTP + SSE so it has no SDK dependency.
package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/chewe-ai/chewe/internal/llm"
)

// Config for an OpenAI-compatible provider.
type Config struct {
	Name    string            // provider name used in model refs, e.g. "openai", "ollama"
	BaseURL string            // e.g. https://api.openai.com/v1 or http://localhost:11434/v1
	APIKey  string            // optional for local servers
	Headers map[string]string // extra headers (e.g. OpenRouter attribution)
	// ReasoningEffort sends `reasoning_effort` when the request sets an effort.
	// Leave false for servers that reject unknown fields.
	ReasoningEffort bool
	// MaxTokensParam names the output-limit field: "max_completion_tokens"
	// (default, current OpenAI) or "max_tokens" (most other servers, e.g. NVIDIA NIM).
	MaxTokensParam string
	// ExtraBody is merged into every request body, for vendor options such as
	// temperature, top_p or chat_template_kwargs.
	ExtraBody  map[string]any
	HTTPClient *http.Client
	// Prepare, when set, adjusts each request before it is sent (headers
	// that depend on the call). req is nil for model listing and key checks.
	Prepare func(r *http.Request, req *llm.Request)
}

// Provider implements llm.Provider over Chat Completions.
type Provider struct {
	cfg  Config
	http *http.Client
}

// New constructs the provider.
func New(cfg Config) *Provider {
	if cfg.Name == "" {
		cfg.Name = "openai"
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = "https://api.openai.com/v1"
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	hc := cfg.HTTPClient
	if hc == nil {
		// No overall timeout: streams can be long. Cancellation comes from ctx.
		hc = &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			ResponseHeaderTimeout: 2 * time.Minute,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConnsPerHost:   8,
		}}
	}
	return &Provider{cfg: cfg, http: hc}
}

// Name implements llm.Provider.
func (p *Provider) Name() string { return p.cfg.Name }

// --- wire types ---

type chatRequest struct {
	Model           string         `json:"model"`
	Messages        []chatMessage  `json:"messages"`
	Tools           []chatTool     `json:"tools,omitempty"`
	MaxTokens       int            `json:"max_completion_tokens,omitempty"`
	Stream          bool           `json:"stream"`
	StreamOptions   map[string]any `json:"stream_options,omitempty"`
	ReasoningEffort string         `json:"reasoning_effort,omitempty"`
}

type chatMessage struct {
	Role       string     `json:"role"`
	Content    any        `json:"content,omitempty"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type contentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}

type imageURL struct {
	URL string `json:"url"`
}

type chatTool struct {
	Type     string       `json:"type"`
	Function toolFunction `json:"function"`
}

type toolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type toolCall struct {
	Index    *int         `json:"index,omitempty"`
	ID       string       `json:"id,omitempty"`
	Type     string       `json:"type,omitempty"`
	Function callFunction `json:"function"`
}

type callFunction struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments"`
}

type chunk struct {
	Choices []struct {
		Delta struct {
			Content          string     `json:"content"`
			ReasoningContent string     `json:"reasoning_content"`
			Reasoning        string     `json:"reasoning"`
			ToolCalls        []toolCall `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Stream implements llm.Provider.
func (p *Provider) Stream(ctx context.Context, req *llm.Request, on llm.EventFunc) (*llm.Response, error) {
	raw, err := p.encodeRequest(p.buildRequest(req))
	if err != nil {
		return nil, &llm.Error{Kind: llm.ErrInvalidRequest, Provider: p.cfg.Name, Model: req.Model, Err: err}
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.BaseURL+"/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if p.cfg.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	}
	for k, v := range p.cfg.Headers {
		httpReq.Header.Set(k, v)
	}
	if p.cfg.Prepare != nil {
		p.cfg.Prepare(httpReq, req)
	}

	resp, err := p.http.Do(httpReq)
	if err != nil {
		return nil, llm.AsError(err, p.cfg.Name, req.Model)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		e := &llm.Error{
			Kind: llm.ClassifyStatus(resp.StatusCode), Provider: p.cfg.Name, Model: req.Model,
			Status: resp.StatusCode, Err: fmt.Errorf("%s", strings.TrimSpace(string(msg))),
		}
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
			e.RetryAfter = time.Duration(s) * time.Second
		}
		low := strings.ToLower(string(msg))
		if e.Kind == llm.ErrInvalidRequest && (strings.Contains(low, "context_length") || strings.Contains(low, "maximum context")) {
			e.Kind = llm.ErrContextLength
		}
		return nil, e
	}
	return p.readStream(resp.Body, req.Model, on)
}

// encodeRequest serialises the body, renaming the token-limit field and
// merging vendor extras.
func (p *Provider) encodeRequest(body chatRequest) ([]byte, error) {
	if (p.cfg.MaxTokensParam == "" || p.cfg.MaxTokensParam == "max_completion_tokens") && len(p.cfg.ExtraBody) == 0 {
		return json.Marshal(body)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if v, ok := m["max_completion_tokens"]; ok && p.cfg.MaxTokensParam != "" && p.cfg.MaxTokensParam != "max_completion_tokens" {
		delete(m, "max_completion_tokens")
		m[p.cfg.MaxTokensParam] = v
	}
	maps.Copy(m, p.cfg.ExtraBody)
	return json.Marshal(m)
}

func (p *Provider) buildRequest(req *llm.Request) chatRequest {
	out := chatRequest{
		Model:         req.Model,
		MaxTokens:     req.MaxTokens,
		Stream:        true,
		StreamOptions: map[string]any{"include_usage": true},
	}
	if p.cfg.ReasoningEffort && req.Effort != llm.EffortDefault {
		eff := string(req.Effort)
		if req.Effort == llm.EffortMax {
			eff = "high"
		}
		out.ReasoningEffort = eff
	}

	var sys []string
	for _, b := range req.System {
		if strings.TrimSpace(b.Text) != "" {
			sys = append(sys, b.Text)
		}
	}
	if len(sys) > 0 {
		out.Messages = append(out.Messages, chatMessage{Role: "system", Content: strings.Join(sys, "\n\n")})
	}

	for _, m := range req.Messages {
		out.Messages = append(out.Messages, convertMessage(m)...)
	}
	for _, t := range req.Tools {
		schema := t.Schema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out.Tools = append(out.Tools, chatTool{Type: "function", Function: toolFunction{
			Name: t.Name, Description: t.Description, Parameters: schema,
		}})
	}
	return out
}

// convertMessage maps one neutral message to one or more chat messages:
// tool results become separate role:"tool" messages.
func convertMessage(m llm.Message) []chatMessage {
	if m.Role == llm.RoleAssistant {
		cm := chatMessage{Role: "assistant"}
		var text []string
		for _, part := range m.Parts {
			switch part.Kind {
			case llm.PartText:
				text = append(text, part.Text)
			case llm.PartToolCall:
				args := string(part.Args)
				if args == "" {
					args = "{}"
				}
				cm.ToolCalls = append(cm.ToolCalls, toolCall{
					ID: part.ToolCallID, Type: "function",
					Function: callFunction{Name: part.ToolName, Arguments: args},
				})
			}
		}
		if len(text) > 0 {
			cm.Content = strings.Join(text, "\n")
		}
		if cm.Content == nil && len(cm.ToolCalls) == 0 {
			return nil
		}
		return []chatMessage{cm}
	}

	var out []chatMessage
	var parts []contentPart
	for _, part := range m.Parts {
		switch part.Kind {
		case llm.PartToolResult:
			text := part.Text
			if part.IsError {
				text = "ERROR: " + text
			}
			out = append(out, chatMessage{Role: "tool", ToolCallID: part.ToolCallID, Content: text})
		case llm.PartText:
			parts = append(parts, contentPart{Type: "text", Text: part.Text})
		case llm.PartImage:
			url := part.URL
			if url == "" && len(part.Data) > 0 {
				url = "data:" + part.MediaType + ";base64," + base64.StdEncoding.EncodeToString(part.Data)
			}
			if url != "" {
				parts = append(parts, contentPart{Type: "image_url", ImageURL: &imageURL{URL: url}})
			}
		case llm.PartDocument:
			// OpenAI-compatible servers vary in PDF support; extracted text
			// works everywhere.
			if t := llm.DocumentText(part); t != "" {
				parts = append(parts, contentPart{Type: "text", Text: t})
			}
		}
	}
	if len(parts) > 0 {
		var content any = parts
		if len(parts) == 1 && parts[0].Type == "text" {
			content = parts[0].Text // plain string: widest server compatibility
		}
		out = append(out, chatMessage{Role: "user", Content: content})
	}
	return out
}

type pendingCall struct {
	id, name string
	args     strings.Builder
}

func (p *Provider) readStream(body io.Reader, model string, on llm.EventFunc) (*llm.Response, error) {
	var (
		text      strings.Builder
		thinking  strings.Builder
		calls     = map[int]*pendingCall{}
		finish    string
		usage     llm.Usage
		gotFinish bool
	)
	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var c chunk
		if err := json.Unmarshal([]byte(data), &c); err != nil {
			continue // tolerate keep-alives and vendor extensions
		}
		if c.Error != nil {
			return nil, &llm.Error{Kind: llm.ErrServer, Provider: p.cfg.Name, Model: model, Err: fmt.Errorf("%s", c.Error.Message)}
		}
		if c.Usage != nil {
			usage.InputTokens = c.Usage.PromptTokens
			usage.OutputTokens = c.Usage.CompletionTokens
			if c.Usage.PromptTokensDetails != nil {
				usage.CacheReadTokens = c.Usage.PromptTokensDetails.CachedTokens
			}
		}
		for _, ch := range c.Choices {
			d := ch.Delta
			if d.Content != "" {
				text.WriteString(d.Content)
				on(llm.Event{Type: llm.EventTextDelta, Text: d.Content})
			}
			if r := d.ReasoningContent + d.Reasoning; r != "" {
				thinking.WriteString(r)
				on(llm.Event{Type: llm.EventThinkingDelta, Text: r})
			}
			for i, tc := range d.ToolCalls {
				idx := i
				if tc.Index != nil {
					idx = *tc.Index
				}
				pc := calls[idx]
				if pc == nil {
					pc = &pendingCall{}
					calls[idx] = pc
				}
				if tc.ID != "" {
					pc.id = tc.ID
				}
				if tc.Function.Name != "" && pc.name == "" {
					pc.name = tc.Function.Name
					on(llm.Event{Type: llm.EventToolCallStart, ToolName: pc.name})
				}
				pc.args.WriteString(tc.Function.Arguments)
			}
			if ch.FinishReason != "" {
				finish, gotFinish = ch.FinishReason, true
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, llm.AsError(err, p.cfg.Name, model)
	}
	if !gotFinish && text.Len() == 0 && len(calls) == 0 {
		return nil, &llm.Error{Kind: llm.ErrNetwork, Provider: p.cfg.Name, Model: model, Err: fmt.Errorf("stream ended without data")}
	}

	msg := llm.Message{Role: llm.RoleAssistant}
	if thinking.Len() > 0 {
		// Reasoning text from these servers is informational and never replayed.
		msg.Parts = append(msg.Parts, llm.Part{Kind: llm.PartThinking, Text: thinking.String(), Provider: p.cfg.Name})
	}
	if text.Len() > 0 {
		msg.Parts = append(msg.Parts, llm.Text(text.String()))
	}
	idxs := make([]int, 0, len(calls))
	for i := range calls {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)
	for n, i := range idxs {
		pc := calls[i]
		id := pc.id
		if id == "" {
			id = fmt.Sprintf("call_%d", n)
		}
		args := pc.args.String()
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		msg.Parts = append(msg.Parts, llm.Part{Kind: llm.PartToolCall, ToolCallID: id, ToolName: pc.name, Args: json.RawMessage(args)})
	}

	stop := llm.StopOther
	switch finish {
	case "stop", "":
		stop = llm.StopEnd
	case "tool_calls", "function_call":
		stop = llm.StopToolUse
	case "length":
		stop = llm.StopMaxTokens
	case "content_filter":
		stop = llm.StopRefusal
	}
	if len(calls) > 0 && stop == llm.StopEnd {
		stop = llm.StopToolUse // some servers report "stop" even with tool calls
	}
	return &llm.Response{Message: msg, StopReason: stop, Usage: usage, Model: model}, nil
}

// ListModels implements llm.ModelLister via GET {base}/models.
func (p *Provider) ListModels(ctx context.Context) ([]llm.ModelInfo, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.BaseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	if p.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	}
	for k, v := range p.cfg.Headers {
		req.Header.Set(k, v)
	}
	if p.cfg.Prepare != nil {
		p.cfg.Prepare(req, nil)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, llm.AsError(err, p.cfg.Name, "")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, &llm.Error{Kind: llm.ClassifyStatus(resp.StatusCode), Provider: p.cfg.Name, Status: resp.StatusCode,
			Err: fmt.Errorf("%s", strings.TrimSpace(string(body[:min(len(body), 500)])))}
	}
	var list struct {
		Data []struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			OwnedBy       string `json:"owned_by"`
			ContextLength int    `json:"context_length"`
		} `json:"data"`
		// Some servers (older Ollama) answer with "models".
		Models []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, fmt.Errorf("unexpected /models response: %w", err)
	}
	var out []llm.ModelInfo
	for _, m := range list.Data {
		out = append(out, llm.ModelInfo{ID: m.ID, Name: m.Name, OwnedBy: m.OwnedBy, ContextWindow: m.ContextLength})
	}
	for _, m := range list.Models {
		id := m.ID
		if id == "" {
			id = m.Name
		}
		out = append(out, llm.ModelInfo{ID: id, Name: m.Name})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// CheckKey verifies the API key with a minimal request (at most one output
// token). Some servers list models without checking the key, so listing
// alone proves nothing. Only an auth failure is reported as an error: other
// failures (an unavailable model, a bad parameter) mean the key was accepted.
func (p *Provider) CheckKey(ctx context.Context, model string) error {
	body, _ := json.Marshal(map[string]any{
		"model":            model,
		"messages":         []map[string]string{{"role": "user", "content": "hi"}},
		p.maxTokensField(): 1,
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if p.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.cfg.APIKey)
	}
	for k, v := range p.cfg.Headers {
		req.Header.Set(k, v)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return llm.AsError(err, p.cfg.Name, model)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20)) // drain so the connection is reused
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return &llm.Error{Kind: llm.ErrAuth, Provider: p.cfg.Name, Status: resp.StatusCode, Err: fmt.Errorf("key rejected")}
	}
	return nil
}

func (p *Provider) maxTokensField() string {
	if p.cfg.MaxTokensParam != "" {
		return p.cfg.MaxTokensParam
	}
	return "max_completion_tokens"
}
