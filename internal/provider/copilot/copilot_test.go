package copilot

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/chewe-ai/chewe/internal/llm"
)

type seen struct {
	path, initiator, auth, apiKey, version, vision, query string
	body                                                  map[string]any
}

func fakeCopilot(t *testing.T) (*httptest.Server, func() []seen) {
	var mu sync.Mutex
	var reqs []seen
	mux := http.NewServeMux()
	record := func(r *http.Request) map[string]any {
		var body map[string]any
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		mu.Lock()
		reqs = append(reqs, seen{path: r.URL.Path, initiator: r.Header.Get("X-Initiator"), auth: r.Header.Get("Authorization"),
			apiKey: r.Header.Get("X-Api-Key"), version: r.Header.Get("X-GitHub-Api-Version"), vision: r.Header.Get("Copilot-Vision-Request"),
			query: r.URL.RawQuery, body: body})
		mu.Unlock()
		return body
	}
	sse := func(w http.ResponseWriter, events ...string) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range events {
			fmt.Fprintf(w, "data: %s\n\n", e)
		}
	}
	mux.HandleFunc("/models", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `{"data":[
		 {"id":"claude-sonnet-4.5","name":"Claude Sonnet 4.5","vendor":"Anthropic","model_picker_enabled":true,"supported_endpoints":["/v1/messages","/chat/completions"],
		  "capabilities":{"type":"chat","family":"claude","limits":{"max_context_window_tokens":200000,"max_output_tokens":32000,"max_prompt_tokens":128000},"supports":{"tool_calls":true,"vision":true}}},
		 {"id":"gpt-5.2","name":"GPT-5.2","vendor":"OpenAI","model_picker_enabled":true,"supported_endpoints":["/responses"],
		  "capabilities":{"type":"chat","limits":{"max_output_tokens":64000,"max_prompt_tokens":272000},"supports":{"tool_calls":true,"reasoning_effort":["low","medium","high","xhigh"]}}},
		 {"id":"gemini-2.5-pro","name":"Gemini 2.5 Pro","model_picker_enabled":false,
		  "capabilities":{"type":"chat","limits":{"max_output_tokens":8000,"max_prompt_tokens":100000},"supports":{"tool_calls":true}}},
		 {"id":"text-embedding-3-small","capabilities":{"type":"embeddings","supports":{}}},
		 {"id":"o-disabled","policy":{"state":"disabled"},"capabilities":{"type":"chat","supports":{"tool_calls":true}}}
		]}`)
	})
	mux.HandleFunc("/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		sse(w, `{"choices":[{"delta":{"content":"from chat"}}]}`, `{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`, "[DONE]")
	})
	mux.HandleFunc("/responses", func(w http.ResponseWriter, r *http.Request) {
		body := record(r)
		input, _ := body["input"].([]any)
		last, _ := input[len(input)-1].(map[string]any)
		if last["type"] == "function_call_output" {
			sse(w, `{"type":"response.output_text.delta","delta":"done"}`,
				`{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":"done"}]}}`,
				`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":9,"output_tokens":1}}}`)
			return
		}
		sse(w, `{"type":"response.output_item.added","item":{"type":"function_call","name":"lookup","call_id":"c1"}}`,
			`{"type":"response.output_item.done","item":{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"thinking"}],"encrypted_content":"ENC"}}`,
			`{"type":"response.function_call_arguments.delta","delta":"{\"q\":"}`,
			`{"type":"response.output_item.done","item":{"type":"function_call","name":"lookup","call_id":"c1","arguments":"{\"q\":1}"}}`,
			`{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":5,"output_tokens":4,"input_tokens_details":{"cached_tokens":2}}}}`)
	})
	mux.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, ev := range []struct{ name, data string }{
			{"message_start", `{"type":"message_start","message":{"id":"m1","type":"message","role":"assistant","model":"claude-sonnet-4.5","content":[],"stop_reason":null,"usage":{"input_tokens":4,"output_tokens":0}}}`},
			{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
			{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"from claude"}}`},
			{"content_block_stop", `{"type":"content_block_stop","index":0}`},
			{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":3}}`},
			{"message_stop", `{"type":"message_stop"}`},
		} {
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.name, ev.data)
		}
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, func() []seen { mu.Lock(); defer mu.Unlock(); return append([]seen(nil), reqs...) }
}

func TestRoutingAndHeaders(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-secret") // must never reach GitHub
	srv, requests := fakeCopilot(t)
	p := New(Config{Token: "tok", BaseURL: srv.URL, UserAgent: "chewe/test"})
	ctx := context.Background()

	models, err := p.ListModels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range models {
		ids = append(ids, m.ID)
	}
	if strings.Join(ids, ",") != "claude-sonnet-4.5,gpt-5.2,gemini-2.5-pro" {
		t.Fatalf("models %v (picker models first, no embeddings or disabled)", ids)
	}

	tools := []llm.ToolSpec{{Name: "lookup", Description: "d", Schema: json.RawMessage(`{"type":"object"}`)}}
	user := []llm.Message{llm.UserText("hi")}
	noop := func(llm.Event) {}

	// Claude goes to Anthropic Messages.
	resp, err := p.Stream(ctx, &llm.Request{Model: "claude-sonnet-4.5", Messages: user, Tools: tools, MaxTokens: 100000}, noop)
	if err != nil || resp.Message.TextContent() != "from claude" {
		t.Fatalf("claude: %v %+v", err, resp)
	}
	// Gemini goes to Chat Completions.
	resp, err = p.Stream(ctx, &llm.Request{Model: "gemini-2.5-pro", Messages: user}, noop)
	if err != nil || resp.Message.TextContent() != "from chat" {
		t.Fatalf("gemini: %v %+v", err, resp)
	}
	// GPT-5 goes to Responses, with a tool call and reasoning to replay.
	var started []string
	resp, err = p.Stream(ctx, &llm.Request{Model: "gpt-5.2", Messages: user, Tools: tools, Effort: llm.EffortMax},
		func(e llm.Event) {
			if e.Type == llm.EventToolCallStart {
				started = append(started, e.ToolName)
			}
		})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StopReason != llm.StopToolUse || len(resp.Message.ToolCalls()) != 1 || string(resp.Message.ToolCalls()[0].Args) != `{"q":1}` || len(started) != 1 {
		t.Fatalf("responses: %+v %v", resp, started)
	}
	if resp.Usage.InputTokens != 5 || resp.Usage.CacheReadTokens != 2 {
		t.Fatalf("usage %+v", resp.Usage)
	}
	// The follow-up after the tool result is agent-initiated and replays reasoning.
	conv := append(append([]llm.Message{}, user...), resp.Message,
		llm.Message{Role: llm.RoleUser, Parts: []llm.Part{{Kind: llm.PartToolResult, ToolCallID: "c1", Text: "42"}}})
	resp, err = p.Stream(ctx, &llm.Request{Model: "gpt-5.2", Messages: conv, Tools: tools}, noop)
	if err != nil || resp.Message.TextContent() != "done" || resp.StopReason != llm.StopEnd {
		t.Fatalf("follow-up: %v %+v", err, resp)
	}
	// A background call with an image.
	img := llm.Message{Role: llm.RoleUser, Parts: []llm.Part{llm.Text("what is this"), {Kind: llm.PartImage, MediaType: "image/png", Data: []byte{1}}}}
	if _, err := p.Stream(ctx, &llm.Request{Model: "gemini-2.5-pro", Messages: []llm.Message{img}, Background: true}, noop); err != nil {
		t.Fatal(err)
	}

	got := requests()
	if len(got) != 5 {
		t.Fatalf("%d requests", len(got))
	}
	for _, r := range got {
		if r.auth != "Bearer tok" || r.apiKey != "" || r.version != APIVersion {
			t.Errorf("%s: auth %q x-api-key %q version %q", r.path, r.auth, r.apiKey, r.version)
		}
	}
	claude, chat, gpt, follow, bg := got[0], got[1], got[2], got[3], got[4]
	if claude.path != "/v1/messages" || claude.query != "" || claude.body["max_tokens"].(float64) != 32000 {
		t.Errorf("claude request %s?%s max_tokens %v", claude.path, claude.query, claude.body["max_tokens"])
	}
	if _, ok := claude.body["cache_control"]; ok {
		t.Error("top-level cache_control sent to a proxy")
	}
	if chat.path != "/chat/completions" || chat.initiator != "user" {
		t.Errorf("chat %s initiator %s", chat.path, chat.initiator)
	}
	if gpt.path != "/responses" || gpt.initiator != "user" || gpt.body["store"] != false {
		t.Errorf("responses %+v", gpt)
	}
	if r, _ := gpt.body["reasoning"].(map[string]any); r["effort"] != "xhigh" {
		t.Errorf("max effort should map to the deepest offered: %v", gpt.body["reasoning"])
	}
	if follow.initiator != "agent" {
		t.Errorf("tool follow-up initiator %q", follow.initiator)
	}
	input, _ := follow.body["input"].([]any)
	var types []string
	for _, it := range input {
		m := it.(map[string]any)
		types = append(types, fmt.Sprint(m["type"]))
		if m["type"] == "reasoning" && m["encrypted_content"] != "ENC" {
			t.Error("reasoning not replayed")
		}
	}
	if strings.Join(types, ",") != "message,reasoning,function_call,function_call_output" {
		t.Errorf("follow-up input %v", types)
	}
	if bg.initiator != "agent" || bg.vision != "true" {
		t.Errorf("background call initiator %q vision %q", bg.initiator, bg.vision)
	}
}

func TestAuthErrorsExplain(t *testing.T) {
	srv, _ := fakeCopilot(t)
	p := New(Config{Token: "wrong", BaseURL: srv.URL})
	_, err := p.ListModels(context.Background())
	if err == nil || !strings.Contains(err.Error(), "/login github-copilot") {
		t.Fatalf("%v", err)
	}
}

func TestFallbackEndpoint(t *testing.T) {
	for id, want := range map[string]string{"gpt-5.1-codex": "responses", "gpt-5-mini": "chat", "gpt-4.1": "chat",
		"claude-opus-4.5": "messages", "grok-code-fast-1": "responses", "gemini-3-pro": "chat"} {
		if got := fallbackEndpoint(id); got != want {
			t.Errorf("%s: %s, want %s", id, got, want)
		}
	}
}
