package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chewe-ai/chewe/internal/llm"
)

// sse writes server-sent events the way the Messages API streams them.
func sse(w http.ResponseWriter, events ...string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	for _, data := range events {
		var head struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal([]byte(data), &head)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", head.Type, data)
	}
}

// fakeAPI serves one canned reply and records each request body.
type fakeAPI struct {
	mu      sync.Mutex
	bodies  []map[string]any
	headers []http.Header
	reply   func(w http.ResponseWriter)
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	_ = json.Unmarshal(raw, &body)
	f.mu.Lock()
	f.bodies = append(f.bodies, body)
	f.headers = append(f.headers, r.Header.Clone())
	f.mu.Unlock()
	f.reply(w)
}

func (f *fakeAPI) last() (map[string]any, http.Header) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[len(f.bodies)-1], f.headers[len(f.headers)-1]
}

func newTest(t *testing.T, cfg Config, reply func(w http.ResponseWriter)) (*Provider, *fakeAPI) {
	t.Helper()
	api := &fakeAPI{reply: reply}
	srv := httptest.NewServer(api)
	t.Cleanup(srv.Close)
	cfg.BaseURL = srv.URL
	if cfg.APIKey == "" && cfg.AuthToken == "" {
		cfg.APIKey = "sk-test"
	}
	return New(cfg), api
}

const (
	msgStart = `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"stop_reason":null,"usage":{"input_tokens":12,"output_tokens":0,"cache_read_input_tokens":7,"cache_creation_input_tokens":3}}}`
	msgStop  = `{"type":"message_stop"}`
)

func textReply(w http.ResponseWriter) {
	sse(w, msgStart,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":", world"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
		msgStop)
}

func TestStreamText(t *testing.T) {
	p, _ := newTest(t, Config{}, textReply)
	var deltas []string
	resp, err := p.Stream(context.Background(), &llm.Request{Model: "claude-opus-5-5", Messages: []llm.Message{llm.UserText("hi")}},
		func(e llm.Event) {
			if e.Type == llm.EventTextDelta {
				deltas = append(deltas, e.Text)
			}
		})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(deltas, "|") != "Hello|, world" {
		t.Fatalf("deltas %q", deltas)
	}
	if resp.Message.TextContent() != "Hello, world" || resp.StopReason != llm.StopEnd || resp.Model != "claude-opus-5-5" {
		t.Fatalf("response %+v", resp)
	}
	if u := resp.Usage; u.InputTokens != 12 || u.OutputTokens != 5 || u.CacheReadTokens != 7 || u.CacheWriteTokens != 3 {
		t.Fatalf("usage %+v", u)
	}
}

func TestStreamToolCallAndThinking(t *testing.T) {
	p, _ := newTest(t, Config{}, func(w http.ResponseWriter) {
		sse(w, msgStart,
			`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"let me check"}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig123"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"current_time","input":{}}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"timezone\":"}}`,
			`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"UTC\"}"}}`,
			`{"type":"content_block_stop","index":1}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":20}}`,
			msgStop)
	})
	var started, thought string
	resp, err := p.Stream(context.Background(), &llm.Request{Model: "claude-opus-5-5", Messages: []llm.Message{llm.UserText("time?")}},
		func(e llm.Event) {
			switch e.Type {
			case llm.EventToolCallStart:
				started = e.ToolName
			case llm.EventThinkingDelta:
				thought += e.Text
			}
		})
	if err != nil {
		t.Fatal(err)
	}
	if started != "current_time" || thought != "let me check" || resp.StopReason != llm.StopToolUse {
		t.Fatalf("started %q thought %q stop %v", started, thought, resp.StopReason)
	}
	var call, think *llm.Part
	for i := range resp.Message.Parts {
		switch resp.Message.Parts[i].Kind {
		case llm.PartToolCall:
			call = &resp.Message.Parts[i]
		case llm.PartThinking:
			think = &resp.Message.Parts[i]
		}
	}
	if call == nil || call.ToolCallID != "toolu_1" || call.ToolName != "current_time" {
		t.Fatalf("tool call %+v", call)
	}
	var args map[string]string
	if err := json.Unmarshal(call.Args, &args); err != nil || args["timezone"] != "UTC" {
		t.Fatalf("args %s (%v)", call.Args, err)
	}
	if think == nil || think.Signature != "sig123" || think.Provider != "anthropic" {
		t.Fatalf("thinking part %+v", think)
	}
}

func TestRequestShape(t *testing.T) {
	p, api := newTest(t, Config{}, textReply)
	_, err := p.Stream(context.Background(), &llm.Request{
		Model:  "claude-opus-5-5",
		System: []llm.SystemBlock{{Text: "persona", Cache: true}, {Text: "  "}, {Text: "volatile"}},
		Tools:  []llm.ToolSpec{{Name: "t", Description: "d", Schema: json.RawMessage(`{"type":"object","properties":{"x":{"type":"string"}},"required":["x"],"additionalProperties":false}`)}},
		Messages: []llm.Message{
			llm.UserText("hi"),
			{Role: llm.RoleAssistant, Parts: []llm.Part{
				{Kind: llm.PartThinking, Text: "mine", Signature: "s1", Provider: "anthropic"},
				{Kind: llm.PartThinking, Text: "theirs", Signature: "s2", Provider: "openai"}, // never replayed to another provider
				{Kind: llm.PartToolCall, ToolCallID: "c1", ToolName: "t", Args: json.RawMessage(`{"x":"1"}`)},
			}},
			{Role: llm.RoleUser, Parts: []llm.Part{{Kind: llm.PartToolResult, ToolCallID: "c1"}}},
			{Role: llm.RoleUser}, // empty: dropped
		},
		Effort:       llm.EffortLow,
		ShowThinking: true,
		MaxTokens:    1000,
	}, func(llm.Event) {})
	if err != nil {
		t.Fatal(err)
	}
	body, hdr := api.last()
	if hdr.Get("Authorization") != "Bearer sk-test" { // SDK v2 sends API keys as a bearer token
		t.Fatalf("auth header %q", hdr.Get("Authorization"))
	}
	if !strings.Contains(hdr.Get("Anthropic-Beta"), "server-side-fallback") || body["fallbacks"] != "default" {
		t.Fatalf("fallbacks not requested: beta %q fallbacks %v", hdr.Get("Anthropic-Beta"), body["fallbacks"])
	}
	sys := body["system"].([]any)
	if len(sys) != 2 || sys[0].(map[string]any)["cache_control"] == nil || sys[1].(map[string]any)["cache_control"] != nil {
		t.Fatalf("system blocks %v", sys)
	}
	if body["cache_control"] == nil {
		t.Fatal("no automatic cache breakpoint on the conversation")
	}
	tool := body["tools"].([]any)[0].(map[string]any)
	schema := tool["input_schema"].(map[string]any)
	if tool["eager_input_streaming"] != true || schema["additionalProperties"] != false || schema["type"] != "object" {
		t.Fatalf("tool %v", tool)
	}
	if oc := body["output_config"].(map[string]any); oc["effort"] != "low" {
		t.Fatalf("output_config %v", oc)
	}
	if th := body["thinking"].(map[string]any); th["type"] != "adaptive" || th["display"] != "summarized" {
		t.Fatalf("thinking %v", th)
	}
	msgs := body["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("want 3 messages (empty one dropped), got %d", len(msgs))
	}
	asst := msgs[1].(map[string]any)["content"].([]any)
	if len(asst) != 2 || asst[0].(map[string]any)["signature"] != "s1" {
		t.Fatalf("assistant content %v", asst)
	}
	result := msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)
	if result["type"] != "tool_result" || fmt.Sprint(result["content"]) == "" || !strings.Contains(fmt.Sprint(result["content"]), "(no output)") {
		t.Fatalf("tool result %v", result)
	}
}

func TestProxyModeSendsCoreAPIOnly(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-real-anthropic-key")
	p, api := newTest(t, Config{Proxy: true, AuthToken: "copilot-token"}, textReply)
	if _, err := p.Stream(context.Background(), &llm.Request{Model: "claude-opus-5-5", Messages: []llm.Message{llm.UserText("hi")}}, func(llm.Event) {}); err != nil {
		t.Fatal(err)
	}
	body, hdr := api.last()
	if hdr.Get("X-Api-Key") != "" || hdr.Get("Authorization") != "Bearer copilot-token" {
		t.Fatalf("proxy got Anthropic credentials: x-api-key=%q auth=%q", hdr.Get("X-Api-Key"), hdr.Get("Authorization"))
	}
	if body["fallbacks"] != nil || body["cache_control"] != nil {
		t.Fatalf("proxy request used extensions: %v", body)
	}
}

func TestErrorsAreClassified(t *testing.T) {
	cases := []struct {
		name  string
		reply func(w http.ResponseWriter)
		kind  llm.ErrorKind
		after time.Duration
	}{
		{"rate limit", func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(429)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`))
		}, llm.ErrRateLimit, 7 * time.Second},
		{"prompt too long", func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 1200000 tokens > 1000000 maximum"}}`))
		}, llm.ErrContextLength, 0},
		{"overloaded mid-stream", func(w http.ResponseWriter) {
			sse(w, msgStart, `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`)
		}, llm.ErrOverloaded, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, _ := newTest(t, Config{}, c.reply)
			_, err := p.Stream(context.Background(), &llm.Request{Model: "claude-opus-5-5", Messages: []llm.Message{llm.UserText("hi")}}, func(llm.Event) {})
			var le *llm.Error
			if !errors.As(err, &le) {
				t.Fatalf("not an llm.Error: %v", err)
			}
			if le.Kind != c.kind || le.RetryAfter != c.after || le.Provider != "anthropic" {
				t.Fatalf("got kind %v retry %v provider %q (%v)", le.Kind, le.RetryAfter, le.Provider, err)
			}
		})
	}
}

func TestBadToolSchemaIsInvalidRequest(t *testing.T) {
	p, _ := newTest(t, Config{}, textReply)
	_, err := p.Stream(context.Background(), &llm.Request{Model: "claude-opus-5-5", Tools: []llm.ToolSpec{{Name: "t", Schema: json.RawMessage(`{bad`)}}}, func(llm.Event) {})
	var le *llm.Error
	if !errors.As(err, &le) || le.Kind != llm.ErrInvalidRequest {
		t.Fatalf("got %v", err)
	}
}

func TestListModels(t *testing.T) {
	p, _ := newTest(t, Config{}, func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"type":"model","id":"claude-opus-5-5","display_name":"Claude Opus 5.5","created_at":"2026-10-01T00:00:00Z","max_input_tokens":1000000}],"has_more":false,"first_id":"claude-opus-5-5","last_id":"claude-opus-5-5"}`))
	})
	ms, err := p.ListModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 1 || ms[0].ID != "claude-opus-5-5" || ms[0].ContextWindow != 1_000_000 {
		t.Fatalf("models %+v", ms)
	}
}
