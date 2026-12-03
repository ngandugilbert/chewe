package openai

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/chewe-ai/chewe/internal/llm"
)

// Responses implements llm.Provider over OpenAI's Responses API
// (POST {base}/responses), which newer reasoning models are served on. It
// runs stateless (store: false): reasoning is carried between turns as
// encrypted content in thinking parts.
type Responses struct {
	cfg  Config
	http *http.Client
}

// NewResponses constructs a Responses API provider. Config fields mean the
// same as for New; MaxTokensParam and ReasoningEffort don't apply (the API
// has one name for each).
func NewResponses(cfg Config) *Responses {
	p := New(cfg)
	return &Responses{cfg: p.cfg, http: p.http}
}

// Name implements llm.Provider.
func (p *Responses) Name() string { return p.cfg.Name }

// reasoningTag marks thinking parts this API produced, so they're only
// replayed to it.
const reasoningTag = "openai-responses"

type respItem struct {
	Type      string        `json:"type,omitempty"`
	ID        string        `json:"id,omitempty"`
	Role      string        `json:"role,omitempty"`
	Content   any           `json:"content,omitempty"`
	CallID    string        `json:"call_id,omitempty"`
	Name      string        `json:"name,omitempty"`
	Arguments string        `json:"arguments,omitempty"`
	Output    *string       `json:"output,omitempty"`
	Summary   []respSummary `json:"summary,omitempty"`
	Encrypted string        `json:"encrypted_content,omitempty"`
}

type respSummary struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type respPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
	Filename string `json:"filename,omitempty"`
	FileData string `json:"file_data,omitempty"`
}

type respTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
	Strict      bool            `json:"strict"`
}

type respRequest struct {
	Model           string         `json:"model"`
	Instructions    string         `json:"instructions,omitempty"`
	Input           []respItem     `json:"input"`
	Tools           []respTool     `json:"tools,omitempty"`
	Stream          bool           `json:"stream"`
	Store           bool           `json:"store"`
	MaxOutputTokens int            `json:"max_output_tokens,omitempty"`
	Reasoning       map[string]any `json:"reasoning,omitempty"`
	Include         []string       `json:"include,omitempty"`
}

// replay is what a thinking part carries for this API.
type replay struct {
	ID        string `json:"id,omitempty"`
	Encrypted string `json:"encrypted_content"`
}

func (p *Responses) buildRequest(req *llm.Request) respRequest {
	out := respRequest{Model: req.Model, Stream: true, MaxOutputTokens: req.MaxTokens, Include: []string{"reasoning.encrypted_content"}}
	var sys []string
	for _, b := range req.System {
		if strings.TrimSpace(b.Text) != "" {
			sys = append(sys, b.Text)
		}
	}
	out.Instructions = strings.Join(sys, "\n\n")
	if req.Effort != llm.EffortDefault || req.ShowThinking {
		r := map[string]any{}
		if req.Effort != llm.EffortDefault {
			eff := string(req.Effort)
			if req.Effort == llm.EffortMax {
				eff = "high"
			}
			r["effort"] = eff
		}
		if req.ShowThinking {
			r["summary"] = "auto"
		}
		out.Reasoning = r
	}
	for _, m := range req.Messages {
		out.Input = append(out.Input, responsesItems(m)...)
	}
	for _, t := range req.Tools {
		schema := t.Schema
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out.Tools = append(out.Tools, respTool{Type: "function", Name: t.Name, Description: t.Description, Parameters: schema})
	}
	return out
}

// responsesItems maps one neutral message to input items.
func responsesItems(m llm.Message) []respItem {
	var out []respItem
	if m.Role == llm.RoleAssistant {
		var text []string
		flush := func() {
			if len(text) > 0 {
				out = append(out, respItem{Type: "message", Role: "assistant",
					Content: []respPart{{Type: "output_text", Text: strings.Join(text, "\n")}}})
				text = nil
			}
		}
		for _, part := range m.Parts {
			switch part.Kind {
			case llm.PartThinking:
				var r replay
				if part.Provider != reasoningTag || json.Unmarshal([]byte(part.Signature), &r) != nil || r.Encrypted == "" {
					continue // reasoning from another API can't be replayed here
				}
				it := respItem{Type: "reasoning", ID: r.ID, Encrypted: r.Encrypted, Summary: []respSummary{}}
				if part.Text != "" {
					it.Summary = []respSummary{{Type: "summary_text", Text: part.Text}}
				}
				out = append(out, it)
			case llm.PartText:
				text = append(text, part.Text)
			case llm.PartToolCall:
				flush()
				args := string(part.Args)
				if args == "" {
					args = "{}"
				}
				out = append(out, respItem{Type: "function_call", CallID: part.ToolCallID, Name: part.ToolName, Arguments: args})
			}
		}
		flush()
		return out
	}

	var parts []respPart
	for _, part := range m.Parts {
		switch part.Kind {
		case llm.PartToolResult:
			text := part.Text
			if part.IsError {
				text = "ERROR: " + text
			}
			out = append(out, respItem{Type: "function_call_output", CallID: part.ToolCallID, Output: &text})
		case llm.PartText:
			parts = append(parts, respPart{Type: "input_text", Text: part.Text})
		case llm.PartImage:
			url := part.URL
			if url == "" && len(part.Data) > 0 {
				url = "data:" + part.MediaType + ";base64," + base64.StdEncoding.EncodeToString(part.Data)
			}
			if url != "" {
				parts = append(parts, respPart{Type: "input_image", ImageURL: url})
			}
		case llm.PartDocument:
			if len(part.Data) > 0 && part.MediaType == "application/pdf" {
				name := part.Name
				if name == "" {
					name = "document.pdf"
				}
				parts = append(parts, respPart{Type: "input_file", Filename: name,
					FileData: "data:application/pdf;base64," + base64.StdEncoding.EncodeToString(part.Data)})
			} else if t := llm.DocumentText(part); t != "" {
				parts = append(parts, respPart{Type: "input_text", Text: t})
			}
		}
	}
	if len(parts) > 0 {
		out = append(out, respItem{Type: "message", Role: "user", Content: parts})
	}
	return out
}

// Stream implements llm.Provider.
func (p *Responses) Stream(ctx context.Context, req *llm.Request, on llm.EventFunc) (*llm.Response, error) {
	raw, err := json.Marshal(p.buildRequest(req))
	if err == nil && len(p.cfg.ExtraBody) > 0 {
		var m map[string]any
		if err = json.Unmarshal(raw, &m); err == nil {
			for k, v := range p.cfg.ExtraBody {
				m[k] = v
			}
			raw, err = json.Marshal(m)
		}
	}
	if err != nil {
		return nil, &llm.Error{Kind: llm.ErrInvalidRequest, Provider: p.cfg.Name, Model: req.Model, Err: err}
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.BaseURL+"/responses", bytes.NewReader(raw))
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
		e := &llm.Error{Kind: llm.ClassifyStatus(resp.StatusCode), Provider: p.cfg.Name, Model: req.Model,
			Status: resp.StatusCode, Err: fmt.Errorf("%s", strings.TrimSpace(string(msg)))}
		if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
			e.RetryAfter = time.Duration(s) * time.Second
		}
		low := strings.ToLower(string(msg))
		if e.Kind == llm.ErrInvalidRequest && (strings.Contains(low, "context_length") || strings.Contains(low, "context window")) {
			e.Kind = llm.ErrContextLength
		}
		return nil, e
	}
	return p.readStream(resp.Body, req.Model, on)
}

type respEvent struct {
	Type     string          `json:"type"`
	Delta    string          `json:"delta"`
	Item     json.RawMessage `json:"item"`
	Response *struct {
		Status            string `json:"status"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Usage *struct {
			InputTokens        int `json:"input_tokens"`
			OutputTokens       int `json:"output_tokens"`
			InputTokensDetails *struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"input_tokens_details"`
		} `json:"usage"`
	} `json:"response"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

type doneItem struct {
	Type      string        `json:"type"`
	ID        string        `json:"id"`
	CallID    string        `json:"call_id"`
	Name      string        `json:"name"`
	Arguments string        `json:"arguments"`
	Summary   []respSummary `json:"summary"`
	Encrypted string        `json:"encrypted_content"`
	Content   []struct {
		Type    string `json:"type"`
		Text    string `json:"text"`
		Refusal string `json:"refusal"`
	} `json:"content"`
}

func (p *Responses) readStream(body io.Reader, model string, on llm.EventFunc) (*llm.Response, error) {
	var (
		msg      = llm.Message{Role: llm.RoleAssistant}
		usage    llm.Usage
		stop     = llm.StopEnd
		calls    bool
		refused  bool
		finished bool
		data     strings.Builder
	)
	fail := func(kind llm.ErrorKind, format string, a ...any) error {
		return &llm.Error{Kind: kind, Provider: p.cfg.Name, Model: model, Err: fmt.Errorf(format, a...)}
	}
	handle := func(raw string) error {
		var ev respEvent
		if json.Unmarshal([]byte(raw), &ev) != nil {
			return nil
		}
		switch ev.Type {
		case "response.output_text.delta":
			on(llm.Event{Type: llm.EventTextDelta, Text: ev.Delta})
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			on(llm.Event{Type: llm.EventThinkingDelta, Text: ev.Delta})
		case "response.output_item.added":
			var it doneItem
			if json.Unmarshal(ev.Item, &it) == nil && it.Type == "function_call" {
				on(llm.Event{Type: llm.EventToolCallStart, ToolName: it.Name})
			}
		case "response.output_item.done":
			var it doneItem
			if json.Unmarshal(ev.Item, &it) != nil {
				return nil
			}
			switch it.Type {
			case "message":
				var text []string
				for _, c := range it.Content {
					switch {
					case c.Type == "output_text":
						text = append(text, c.Text)
					case c.Type == "refusal":
						text = append(text, c.Refusal)
						refused = true
					}
				}
				if t := strings.Join(text, ""); t != "" {
					msg.Parts = append(msg.Parts, llm.Text(t))
				}
			case "function_call":
				args := it.Arguments
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				calls = true
				msg.Parts = append(msg.Parts, llm.Part{Kind: llm.PartToolCall, ToolCallID: it.CallID, ToolName: it.Name, Args: json.RawMessage(args)})
			case "reasoning":
				var sum []string
				for _, s := range it.Summary {
					sum = append(sum, s.Text)
				}
				part := llm.Part{Kind: llm.PartThinking, Text: strings.Join(sum, "\n\n"), Provider: reasoningTag}
				if it.Encrypted != "" {
					b, _ := json.Marshal(replay{ID: it.ID, Encrypted: it.Encrypted})
					part.Signature = string(b)
				}
				if part.Text != "" || part.Signature != "" {
					msg.Parts = append(msg.Parts, part)
				}
			}
		case "response.completed", "response.incomplete":
			finished = true
			if r := ev.Response; r != nil {
				if u := r.Usage; u != nil {
					usage.InputTokens, usage.OutputTokens = u.InputTokens, u.OutputTokens
					if u.InputTokensDetails != nil {
						usage.CacheReadTokens = u.InputTokensDetails.CachedTokens
					}
				}
				if r.IncompleteDetails != nil {
					switch r.IncompleteDetails.Reason {
					case "max_output_tokens":
						stop = llm.StopMaxTokens
					case "content_filter":
						stop = llm.StopRefusal
					default:
						stop = llm.StopOther
					}
				}
			}
		case "response.failed":
			if r := ev.Response; r != nil && r.Error != nil {
				kind := llm.ErrServer
				if strings.Contains(r.Error.Code, "context") {
					kind = llm.ErrContextLength
				}
				return fail(kind, "%s: %s", r.Error.Code, r.Error.Message)
			}
			return fail(llm.ErrServer, "the response failed")
		case "error":
			kind := llm.ErrServer
			if strings.Contains(ev.Code, "context") {
				kind = llm.ErrContextLength
			} else if strings.Contains(ev.Code, "rate") {
				kind = llm.ErrRateLimit
			}
			return fail(kind, "%s %s", ev.Code, ev.Message)
		}
		return nil
	}

	sc := bufio.NewScanner(body)
	sc.Buffer(make([]byte, 64*1024), 32<<20)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "data:"):
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		case line == "" && data.Len() > 0:
			d := data.String()
			data.Reset()
			if d == "[DONE]" {
				continue
			}
			if err := handle(d); err != nil {
				return nil, err
			}
		}
	}
	if data.Len() > 0 && data.String() != "[DONE]" {
		if err := handle(data.String()); err != nil {
			return nil, err
		}
	}
	if err := sc.Err(); err != nil {
		return nil, llm.AsError(err, p.cfg.Name, model)
	}
	if !finished {
		return nil, fail(llm.ErrServer, "the stream ended before the response was complete")
	}
	switch {
	case calls && stop == llm.StopEnd:
		stop = llm.StopToolUse
	case refused && stop == llm.StopEnd:
		stop = llm.StopRefusal
	}
	return &llm.Response{Message: msg, StopReason: stop, Usage: usage, Model: model}, nil
}

// ListModels implements llm.ModelLister (the same /models listing).
func (p *Responses) ListModels(ctx context.Context) ([]llm.ModelInfo, error) {
	return (&Provider{cfg: p.cfg, http: p.http}).ListModels(ctx)
}
