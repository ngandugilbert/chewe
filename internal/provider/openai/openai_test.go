package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chewe-ai/chewe/internal/llm"
)

func TestStreamAssemblesTextAndToolCalls(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &got)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, ev := range []string{
			`{"choices":[{"delta":{"content":"Let me "}}]}`,
			`{"choices":[{"delta":{"content":"check."}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"web_fetch","arguments":"{\"url\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"https://x.io\"}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":42,"completion_tokens":7,"prompt_tokens_details":{"cached_tokens":30}}}`,
		} {
			fmt.Fprintf(w, "data: %s\n\n", ev)
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	p := New(Config{Name: "local", BaseURL: srv.URL})
	var streamed strings.Builder
	resp, err := p.Stream(context.Background(), &llm.Request{
		Model:  "m",
		System: []llm.SystemBlock{{Text: "sys"}},
		Messages: []llm.Message{
			llm.UserText("hi"),
			{Role: llm.RoleAssistant, Parts: []llm.Part{{Kind: llm.PartToolCall, ToolCallID: "a", ToolName: "t", Args: json.RawMessage(`{}`)}}},
			{Role: llm.RoleUser, Parts: []llm.Part{{Kind: llm.PartToolResult, ToolCallID: "a", Text: "ok"}}},
		},
		Tools: []llm.ToolSpec{{Name: "web_fetch", Schema: json.RawMessage(`{"type":"object"}`)}},
	}, func(e llm.Event) {
		if e.Type == llm.EventTextDelta {
			streamed.WriteString(e.Text)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if streamed.String() != "Let me check." || resp.Message.TextContent() != "Let me check." {
		t.Fatalf("text: %q / %q", streamed.String(), resp.Message.TextContent())
	}
	calls := resp.Message.ToolCalls()
	if len(calls) != 1 || calls[0].ToolName != "web_fetch" || string(calls[0].Args) != `{"url":"https://x.io"}` {
		t.Fatalf("calls: %+v", calls)
	}
	if resp.StopReason != llm.StopToolUse || resp.Usage.InputTokens != 42 || resp.Usage.CacheReadTokens != 30 {
		t.Fatalf("resp: %+v", resp)
	}
	msgs := got["messages"].([]any)
	if len(msgs) != 4 || msgs[0].(map[string]any)["role"] != "system" || msgs[3].(map[string]any)["role"] != "tool" {
		t.Fatalf("wire messages: %v", msgs)
	}
}

func TestErrorClassification(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"message":"slow down"}}`)
	}))
	defer srv.Close()
	_, err := New(Config{BaseURL: srv.URL}).Stream(context.Background(), &llm.Request{Model: "m"}, func(llm.Event) {})
	e := llm.AsError(err, "", "")
	if e.Kind != llm.ErrRateLimit || e.RetryAfter.Seconds() != 3 || !e.Retryable() {
		t.Fatalf("got %+v", e)
	}
}

func TestExtraBodyAndMaxTokensParam(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		json.Unmarshal(body, &got)
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"hmm\"}}]}\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	p := New(Config{BaseURL: srv.URL, MaxTokensParam: "max_tokens", ExtraBody: map[string]any{
		"temperature": 1, "chat_template_kwargs": map[string]any{"enable_thinking": true},
	}})
	resp, err := p.Stream(context.Background(), &llm.Request{Model: "m", MaxTokens: 100, Messages: []llm.Message{llm.UserText("x")}}, func(llm.Event) {})
	if err != nil {
		t.Fatal(err)
	}
	if got["max_tokens"] != float64(100) || got["max_completion_tokens"] != nil {
		t.Fatalf("token param not renamed: %v", got)
	}
	if kw, _ := got["chat_template_kwargs"].(map[string]any); kw["enable_thinking"] != true || got["temperature"] != float64(1) {
		t.Fatalf("extra body not merged: %v", got)
	}
	if resp.Message.Parts[0].Kind != llm.PartThinking || resp.Message.TextContent() != "hi" {
		t.Fatalf("reasoning not separated from the answer: %+v", resp.Message)
	}
}
