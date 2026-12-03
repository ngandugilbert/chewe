// Package anthropic adapts Claude models (via the official Go SDK) to llm.Provider.
package anthropic

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/chewe-ai/chewe/internal/llm"
)

// Config for the Anthropic provider.
type Config struct {
	Name    string // provider name used in model refs; default "anthropic"
	APIKey  string // empty: SDK resolves credentials from the environment
	BaseURL string
	// ServerFallbacks enables Anthropic's server-side refusal fallback on the
	// models that support it, so a policy decline is re-served by another
	// Claude model inside the same call. On by default.
	ServerFallbacks *bool
	// AuthToken sends "Authorization: Bearer" instead of an API key.
	AuthToken string
	// Proxy is for Claude served by another platform (GitHub Copilot): only
	// the core Messages API is used (no server fallbacks or automatic
	// cache breakpoint), and nothing is taken from ANTHROPIC_* variables,
	// so an Anthropic key is never sent to the proxy.
	Proxy bool
	// Prepare, when set, adjusts each request before it is sent. req is
	// nil for model listing.
	Prepare func(r *http.Request, req *llm.Request)
}

// Provider implements llm.Provider for Claude.
type Provider struct {
	name      string
	client    sdk.Client
	fallbacks bool
	proxy     bool
	prepare   func(r *http.Request, req *llm.Request)
}

type requestKey struct{}

// New constructs the provider.
func New(cfg Config) *Provider {
	opts := []option.RequestOption{
		// The router owns retries and fallbacks; avoid multiplying them.
		option.WithMaxRetries(0),
	}
	if cfg.Proxy {
		opts = append(opts, option.WithoutEnvironmentDefaults())
	}
	if cfg.APIKey != "" {
		opts = append(opts, option.WithAPIKey(cfg.APIKey))
	}
	if cfg.AuthToken != "" {
		opts = append(opts, option.WithAuthToken(cfg.AuthToken))
	}
	if cfg.Prepare != nil {
		prepare := cfg.Prepare
		opts = append(opts, option.WithMiddleware(func(r *http.Request, next option.MiddlewareNext) (*http.Response, error) {
			req, _ := r.Context().Value(requestKey{}).(*llm.Request)
			prepare(r, req)
			return next(r)
		}))
	}
	if cfg.BaseURL != "" {
		opts = append(opts, option.WithBaseURL(cfg.BaseURL))
	}
	name := cfg.Name
	if name == "" {
		name = "anthropic"
	}
	fb := (cfg.ServerFallbacks == nil || *cfg.ServerFallbacks) && !cfg.Proxy
	return &Provider{name: name, client: sdk.NewClient(opts...), fallbacks: fb, proxy: cfg.Proxy, prepare: cfg.Prepare}
}

// Name implements llm.Provider.
func (p *Provider) Name() string { return p.name }

// Stream implements llm.Provider.
func (p *Provider) Stream(ctx context.Context, req *llm.Request, on llm.EventFunc) (*llm.Response, error) {
	params, err := p.buildParams(req)
	if err != nil {
		return nil, &llm.Error{Kind: llm.ErrInvalidRequest, Provider: p.name, Model: req.Model, Err: err}
	}

	stream := p.client.Beta.Messages.NewStreaming(context.WithValue(ctx, requestKey{}, req), params)
	defer stream.Close()

	msg := sdk.BetaMessage{}
	for stream.Next() {
		ev := stream.Current()
		if err := msg.Accumulate(ev); err != nil {
			return nil, &llm.Error{Kind: llm.ErrServer, Provider: p.name, Model: req.Model, Err: err}
		}
		switch e := ev.AsAny().(type) {
		case sdk.BetaRawContentBlockStartEvent:
			if e.ContentBlock.Type == "tool_use" {
				on(llm.Event{Type: llm.EventToolCallStart, ToolName: e.ContentBlock.Name})
			}
		case sdk.BetaRawContentBlockDeltaEvent:
			switch d := e.Delta.AsAny().(type) {
			case sdk.BetaTextDelta:
				on(llm.Event{Type: llm.EventTextDelta, Text: d.Text})
			case sdk.BetaThinkingDelta:
				on(llm.Event{Type: llm.EventThinkingDelta, Text: d.Thinking})
			}
		}
	}
	if err := stream.Err(); err != nil {
		return nil, p.classify(err, req.Model)
	}
	return p.toResponse(&msg), nil
}

func (p *Provider) buildParams(req *llm.Request) (sdk.BetaMessageNewParams, error) {
	maxTokens := req.MaxTokens
	if maxTokens <= 0 {
		maxTokens = 64000
	}
	params := sdk.BetaMessageNewParams{
		Model:     sdk.Model(req.Model),
		MaxTokens: int64(maxTokens),
	}

	// System prompt: stable blocks first; a cache breakpoint on the last
	// stable block caches tools + system together across turns.
	lastCache := -1
	for i, b := range req.System {
		if b.Cache {
			lastCache = i
		}
	}
	for i, b := range req.System {
		if strings.TrimSpace(b.Text) == "" {
			continue
		}
		tb := sdk.BetaTextBlockParam{Text: b.Text}
		if i == lastCache {
			tb.CacheControl = sdk.NewBetaCacheControlEphemeralParam()
		}
		params.System = append(params.System, tb)
	}
	// Automatic breakpoint on the conversation tail, so history is cached too.
	if !p.proxy {
		params.CacheControl = sdk.NewBetaCacheControlEphemeralParam()
	}

	for _, t := range req.Tools {
		tp, err := toolParam(t)
		if err != nil {
			return params, err
		}
		params.Tools = append(params.Tools, sdk.BetaToolUnionParam{OfTool: tp})
	}

	for _, m := range req.Messages {
		mp, ok := p.messageParam(m)
		if ok {
			params.Messages = append(params.Messages, mp)
		}
	}

	if req.Effort != llm.EffortDefault {
		params.OutputConfig = sdk.BetaOutputConfigParam{Effort: sdk.BetaOutputConfigEffort(req.Effort)}
	}
	if req.ShowThinking {
		params.Thinking = sdk.BetaThinkingConfigParamUnion{OfAdaptive: &sdk.BetaThinkingConfigAdaptiveParam{
			Display: sdk.BetaThinkingConfigAdaptiveDisplaySummarized,
		}}
	}
	if p.fallbacks && supportsServerFallback(req.Model) {
		params.Fallbacks = sdk.BetaFallbacksParamOfDefault()
		params.Betas = append(params.Betas, sdk.AnthropicBetaServerSideFallback2026_07_01)
	}
	return params, nil
}

// supportsServerFallback lists the model families that accept server-side refusal fallbacks.
func supportsServerFallback(model string) bool {
	return slices.Contains([]string{"claude-fable-5-2", "claude-fable-5-1", "claude-opus-5-5", "claude-opus-5", "claude-sonnet-5-5"}, model)
}

func toolParam(t llm.ToolSpec) (*sdk.BetaToolParam, error) {
	var schema map[string]any
	if len(t.Schema) > 0 {
		if err := json.Unmarshal(t.Schema, &schema); err != nil {
			return nil, fmt.Errorf("tool %s: bad schema: %w", t.Name, err)
		}
	}
	in := sdk.BetaToolInputSchemaParam{}
	extra := map[string]any{}
	for k, v := range schema {
		switch k {
		case "type":
		case "properties":
			in.Properties = v
		case "required":
			if arr, ok := v.([]any); ok {
				for _, r := range arr {
					if s, ok := r.(string); ok {
						in.Required = append(in.Required, s)
					}
				}
			}
		default:
			extra[k] = v
		}
	}
	if len(extra) > 0 {
		in.ExtraFields = extra
	}
	return &sdk.BetaToolParam{
		Name:        t.Name,
		Description: sdk.String(t.Description),
		InputSchema: in,
		// Stream large tool inputs as they are generated; the harness
		// validates the assembled JSON before running the tool.
		EagerInputStreaming: sdk.Bool(true),
	}, nil
}

func (p *Provider) messageParam(m llm.Message) (sdk.BetaMessageParam, bool) {
	var blocks []sdk.BetaContentBlockParamUnion
	for _, part := range m.Parts {
		switch part.Kind {
		case llm.PartText:
			if part.Text != "" {
				blocks = append(blocks, sdk.NewBetaTextBlock(part.Text))
			}
		case llm.PartImage:
			if part.URL != "" {
				blocks = append(blocks, sdk.NewBetaImageBlock(sdk.BetaURLImageSourceParam{URL: part.URL}))
			} else if len(part.Data) > 0 {
				blocks = append(blocks, sdk.NewBetaImageBlock(sdk.BetaBase64ImageSourceParam{
					Data:      base64.StdEncoding.EncodeToString(part.Data),
					MediaType: sdk.BetaBase64ImageSourceMediaType(part.MediaType),
				}))
			}
		case llm.PartDocument:
			// PDFs are read natively (text and page images); oversized ones
			// arrive without Data and fall back to their extracted text.
			if len(part.Data) > 0 {
				blk := sdk.NewBetaDocumentBlock(sdk.BetaBase64PDFSourceParam{Data: base64.StdEncoding.EncodeToString(part.Data)})
				if part.Name != "" {
					blk.OfDocument.Title = sdk.String(part.Name)
				}
				blocks = append(blocks, blk)
			} else if t := llm.DocumentText(part); t != "" {
				blocks = append(blocks, sdk.NewBetaTextBlock(t))
			}
		case llm.PartThinking:
			// Thinking blocks are replayed unchanged, and only to the provider that made them.
			if part.Provider != p.name {
				continue
			}
			if part.Redacted != "" {
				blocks = append(blocks, sdk.NewBetaRedactedThinkingBlock(part.Redacted))
			} else if part.Signature != "" {
				blocks = append(blocks, sdk.NewBetaThinkingBlock(part.Signature, part.Text))
			}
		case llm.PartToolCall:
			var input any = map[string]any{}
			if len(part.Args) > 0 && json.Valid(part.Args) {
				input = json.RawMessage(part.Args)
			}
			blocks = append(blocks, sdk.NewBetaToolUseBlock(part.ToolCallID, input, part.ToolName))
		case llm.PartToolResult:
			text := part.Text
			if text == "" {
				text = "(no output)"
			}
			blocks = append(blocks, sdk.NewBetaToolResultBlock(part.ToolCallID, text, part.IsError))
		}
	}
	if len(blocks) == 0 {
		return sdk.BetaMessageParam{}, false
	}
	if m.Role == llm.RoleAssistant {
		return sdk.BetaMessageParam{OfAssistant: &sdk.BetaAssistantMessageParam{Content: blocks}}, true
	}
	return sdk.NewBetaUserMessage(blocks...), true
}

func (p *Provider) toResponse(msg *sdk.BetaMessage) *llm.Response {
	out := llm.Message{Role: llm.RoleAssistant}
	for _, block := range msg.Content {
		switch b := block.AsAny().(type) {
		case sdk.BetaTextBlock:
			out.Parts = append(out.Parts, llm.Text(b.Text))
		case sdk.BetaThinkingBlock:
			out.Parts = append(out.Parts, llm.Part{Kind: llm.PartThinking, Text: b.Thinking, Signature: b.Signature, Provider: p.name})
		case sdk.BetaRedactedThinkingBlock:
			out.Parts = append(out.Parts, llm.Part{Kind: llm.PartThinking, Redacted: b.Data, Provider: p.name})
		case sdk.BetaToolUseBlock:
			args := json.RawMessage(b.JSON.Input.Raw())
			if len(args) == 0 {
				if raw, err := json.Marshal(b.Input); err == nil {
					args = raw
				}
			}
			out.Parts = append(out.Parts, llm.Part{Kind: llm.PartToolCall, ToolCallID: b.ID, ToolName: b.Name, Args: args})
		}
	}
	stop := llm.StopOther
	switch msg.StopReason {
	case sdk.BetaStopReasonEndTurn, sdk.BetaStopReasonStopSequence:
		stop = llm.StopEnd
	case sdk.BetaStopReasonToolUse:
		stop = llm.StopToolUse
	case sdk.BetaStopReasonMaxTokens:
		stop = llm.StopMaxTokens
	case sdk.BetaStopReasonRefusal:
		stop = llm.StopRefusal
	}
	return &llm.Response{
		Message:    out,
		StopReason: stop,
		Model:      string(msg.Model),
		Usage: llm.Usage{
			InputTokens:      int(msg.Usage.InputTokens),
			OutputTokens:     int(msg.Usage.OutputTokens),
			CacheReadTokens:  int(msg.Usage.CacheReadInputTokens),
			CacheWriteTokens: int(msg.Usage.CacheCreationInputTokens),
		},
	}
}

func (p *Provider) classify(err error, model string) error {
	if apiErr, ok := errors.AsType[*sdk.Error](err); ok {
		e := &llm.Error{Kind: llm.ClassifyStatus(apiErr.StatusCode), Provider: p.name, Model: model, Status: apiErr.StatusCode, Err: err}
		if apiErr.StatusCode < 400 {
			// An "error" event inside a 200 stream: the HTTP status says
			// nothing, the error type says what happened.
			e.Kind = streamErrorKind(err.Error())
		}
		if apiErr.Response != nil {
			e.RetryAfter = retryAfter(apiErr.Response.Header)
			if apiErr.Response.Header.Get("x-should-retry") == "false" && e.Retryable() {
				e.Kind = llm.ErrInvalidRequest
			}
		}
		if e.Kind == llm.ErrInvalidRequest && strings.Contains(strings.ToLower(err.Error()), "prompt is too long") {
			e.Kind = llm.ErrContextLength
		}
		return e
	}
	// Errors delivered as SSE "error" events (e.g. overloaded) arrive without a status.
	if strings.Contains(err.Error(), "overloaded") {
		return &llm.Error{Kind: llm.ErrOverloaded, Provider: p.name, Model: model, Err: err}
	}
	return llm.AsError(err, p.name, model)
}

// streamErrorKind classifies an error event sent mid-stream by its type.
func streamErrorKind(msg string) llm.ErrorKind {
	switch {
	case strings.Contains(msg, "overloaded_error"):
		return llm.ErrOverloaded
	case strings.Contains(msg, "rate_limit_error"):
		return llm.ErrRateLimit
	case strings.Contains(msg, "invalid_request_error"):
		if strings.Contains(strings.ToLower(msg), "prompt is too long") {
			return llm.ErrContextLength
		}
		return llm.ErrInvalidRequest
	}
	return llm.ErrServer // api_error and anything unknown: the stream broke on their side
}

func retryAfter(h http.Header) time.Duration {
	if v := h.Get("retry-after"); v != "" {
		if secs, err := strconv.Atoi(v); err == nil {
			return time.Duration(secs) * time.Second
		}
	}
	return 0
}

// ListModels implements llm.ModelLister.
func (p *Provider) ListModels(ctx context.Context) ([]llm.ModelInfo, error) {
	pager := p.client.Models.ListAutoPaging(ctx, sdk.ModelListParams{})
	var out []llm.ModelInfo
	for pager.Next() {
		m := pager.Current()
		out = append(out, llm.ModelInfo{ID: m.ID, Name: m.DisplayName, OwnedBy: "anthropic", ContextWindow: int(m.MaxInputTokens)})
	}
	if err := pager.Err(); err != nil {
		return nil, p.classify(err, "")
	}
	return out, nil
}
