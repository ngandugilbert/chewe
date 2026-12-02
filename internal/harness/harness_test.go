package harness

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chewe-ai/chewe/internal/llm"
	"github.com/chewe-ai/chewe/internal/store"
	"github.com/chewe-ai/chewe/internal/tools"
)

// fakeModel replays scripted assistant messages and records requests.
type fakeModel struct {
	mu       sync.Mutex
	replies  []llm.Message
	requests []llm.Request
}

func (f *fakeModel) Name() string { return "fake" }

func (f *fakeModel) Stream(_ context.Context, req *llm.Request, on llm.EventFunc) (*llm.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := *req
	cp.Messages = append([]llm.Message(nil), req.Messages...)
	f.requests = append(f.requests, cp)
	if len(f.replies) == 0 {
		return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text("done")}}, StopReason: llm.StopEnd}, nil
	}
	m := f.replies[0]
	f.replies = f.replies[1:]
	stop := llm.StopEnd
	if len(m.ToolCalls()) > 0 {
		stop = llm.StopToolUse
	}
	if on != nil {
		on(llm.Event{Type: llm.EventTextDelta, Text: m.TextContent()})
	}
	return &llm.Response{Message: m, StopReason: stop, Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}}, nil
}

type staticBrain struct{}

func (staticBrain) System(context.Context, tools.Caller) []llm.SystemBlock {
	return []llm.SystemBlock{{Text: "be helpful", Cache: true}}
}
func (staticBrain) TurnContext(context.Context, *store.Session, tools.Caller, llm.Message) string {
	return "Now: test"
}

func call(id, name, args string) llm.Part {
	return llm.Part{Kind: llm.PartToolCall, ToolCallID: id, ToolName: name, Args: json.RawMessage(args)}
}

func setup(t *testing.T, model *fakeModel) (*Runner, *store.Store, *store.Session) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	reg := tools.NewRegistry(tools.Policy{})
	type echoArgs struct {
		Text string `json:"text"`
	}
	reg.Register(tools.New("echo", "echo text", `{"type":"object","properties":{"text":{"type":"string"}}}`, tools.RiskSafe,
		func(_ context.Context, _ tools.Caller, a echoArgs) (string, error) { return "echo:" + a.Text, nil }))
	reg.Register(tools.New("secret", "owner only", `{"type":"object"}`, tools.RiskOwner,
		func(context.Context, tools.Caller, struct{}) (string, error) { return "secret", nil }))
	r := New(Config{Model: "fake/m", ToolTimeout: time.Second}, model, st, reg, staticBrain{}, nil)
	sess, err := st.EnsureSession(context.Background(), store.Session{ID: "s1", Channel: "test", ChatID: "c"})
	if err != nil {
		t.Fatal(err)
	}
	return r, st, sess
}

func TestRunExecutesToolsAndPersists(t *testing.T) {
	model := &fakeModel{replies: []llm.Message{
		{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text("checking"), call("c1", "echo", `{"text":"a"}`), call("c2", "echo", `{"text":"b"}`)}},
		{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text("all done")}},
	}}
	r, st, sess := setup(t, model)
	res, err := r.Run(context.Background(), Turn{Session: sess, Caller: tools.Caller{IsOwner: true}, Input: llm.UserText("hi")})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "all done" || res.Steps != 2 {
		t.Fatalf("res=%+v", res)
	}
	// Both results come back in ONE user message, in call order.
	second := model.requests[1].Messages
	results := second[len(second)-1]
	if results.Role != llm.RoleUser || len(results.Parts) != 2 || results.Parts[0].Text != "echo:a" || results.Parts[1].Text != "echo:b" {
		t.Fatalf("tool results message wrong: %+v", results)
	}
	// Turn context is prepended to the input and persisted with it.
	if first := model.requests[0].Messages[0]; !strings.HasPrefix(first.Parts[0].Text, ContextTag) {
		t.Fatalf("missing turn context: %+v", first)
	}
	hist, _ := st.History(context.Background(), sess.ID)
	if len(hist) != 4 { // user, assistant(calls), user(results), assistant
		t.Fatalf("persisted %d messages, want 4", len(hist))
	}
}

func TestToolPolicyAndBadArgs(t *testing.T) {
	model := &fakeModel{replies: []llm.Message{
		{Role: llm.RoleAssistant, Parts: []llm.Part{call("c1", "secret", `{}`), call("c2", "echo", `{"nope":1}`), call("c3", "echo", `{bad json`)}},
	}}
	r, _, sess := setup(t, model)
	if _, err := r.Run(context.Background(), Turn{Session: sess, Caller: tools.Caller{IsOwner: false}, Input: llm.UserText("hi")}); err != nil {
		t.Fatal(err)
	}
	for _, spec := range model.requests[0].Tools {
		if spec.Name == "secret" {
			t.Fatal("owner-only tool offered to a non-owner")
		}
	}
	res := model.requests[1].Messages[len(model.requests[1].Messages)-1].Parts
	for i, p := range res {
		if !p.IsError {
			t.Errorf("result %d should be an error: %+v", i, p)
		}
	}
}

func TestDanglingToolCallIsRepaired(t *testing.T) {
	model := &fakeModel{}
	r, st, sess := setup(t, model)
	ctx := context.Background()
	st.AppendMessage(ctx, sess.ID, llm.UserText("do it"))
	st.AppendMessage(ctx, sess.ID, llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{call("c9", "echo", `{}`)}})
	// crash here: no tool result was stored

	if _, err := r.Run(ctx, Turn{Session: sess, Caller: tools.Caller{IsOwner: true}, Input: llm.UserText("hello?")}); err != nil {
		t.Fatal(err)
	}
	msgs := model.requests[0].Messages
	repair := msgs[2]
	if repair.Parts[0].Kind != llm.PartToolResult || repair.Parts[0].ToolCallID != "c9" || !repair.Parts[0].IsError {
		t.Fatalf("expected synthetic tool result, got %+v", repair)
	}
}

func TestCompactionKeepsToolPairsTogether(t *testing.T) {
	model := &fakeModel{}
	r, st, sess := setup(t, model)
	r.cfg.CompactAtTokens = 10
	r.cfg.KeepRecentMessages = 3
	ctx := context.Background()
	big := strings.Repeat("x", 400)
	for i := 0; i < 4; i++ {
		st.AppendMessage(ctx, sess.ID, llm.UserText(big))
		st.AppendMessage(ctx, sess.ID, llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{call("c", "echo", `{}`)}})
		st.AppendMessage(ctx, sess.ID, llm.Message{Role: llm.RoleUser, Parts: []llm.Part{{Kind: llm.PartToolResult, ToolCallID: "c", Text: "ok"}}})
		st.AppendMessage(ctx, sess.ID, llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text(big)}})
	}
	model.replies = []llm.Message{{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text("SUMMARY")}}}
	if _, err := r.Run(ctx, Turn{Session: sess, Caller: tools.Caller{IsOwner: true}, Input: llm.UserText("next")}); err != nil {
		t.Fatal(err)
	}
	turn := model.requests[1].Messages
	if !strings.Contains(turn[0].TextContent(), "SUMMARY") {
		t.Fatalf("summary prefix missing: %+v", turn[0])
	}
	// After the synthetic pair, history must resume at a real user turn.
	if !isTurnStart(turn[2]) {
		t.Fatalf("history resumed mid tool exchange: %+v", turn[2])
	}
}

func TestLanesCollectBursts(t *testing.T) {
	var mu sync.Mutex
	var batches [][]int
	release := make(chan struct{})
	l := NewLanes(context.Background(), 2, func(_ context.Context, _ string, items []int) {
		if items[0] == 1 {
			<-release
		}
		mu.Lock()
		batches = append(batches, items)
		mu.Unlock()
	})
	l.Enqueue("k", 1)
	time.Sleep(20 * time.Millisecond)
	l.Enqueue("k", 2)
	l.Enqueue("k", 3)
	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for l.Busy("k") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(batches) != 2 || len(batches[1]) != 2 {
		t.Fatalf("batches=%v, want [[1] [2 3]]", batches)
	}
}
