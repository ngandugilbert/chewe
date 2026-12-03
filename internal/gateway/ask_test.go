package gateway

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chewe-ai/chewe/internal/brain"
	"github.com/chewe-ai/chewe/internal/channel"
	"github.com/chewe-ai/chewe/internal/harness"
	"github.com/chewe-ai/chewe/internal/llm"
	"github.com/chewe-ai/chewe/internal/permissions"
	"github.com/chewe-ai/chewe/internal/store"
	"github.com/chewe-ai/chewe/internal/tools"
)

// askingModel calls ask_user once, then records the tool's result.
type askingModel struct {
	mu      sync.Mutex
	last    string
	results []string // every tool result, in order
}

// answered reports whether any tool result contains s.
func (a *askingModel) answered(s string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, r := range a.results {
		if strings.Contains(r, s) {
			return true
		}
	}
	return false
}

func (*askingModel) Name() string { return "m" }
func (a *askingModel) Stream(_ context.Context, req *llm.Request, on llm.EventFunc) (*llm.Response, error) {
	msgs := req.Messages
	for _, p := range msgs[len(msgs)-1].Parts {
		if p.Kind == llm.PartToolResult {
			a.mu.Lock()
			a.last = p.Text
			a.results = append(a.results, p.Text)
			a.mu.Unlock()
			on(llm.Event{Type: llm.EventTextDelta, Text: "thanks"})
			return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text("thanks")}}, StopReason: llm.StopEnd}, nil
		}
	}
	if len(req.System) > 0 && strings.Contains(req.System[0].Text, "You name conversations") {
		return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text("Title")}}, StopReason: llm.StopEnd}, nil
	}
	args, _ := json.Marshal(map[string]any{"question": "Which colour?", "options": []map[string]string{{"label": "Blue"}, {"label": "Red"}}})
	call := llm.Part{Kind: llm.PartToolCall, ToolCallID: "c1", ToolName: "ask_user", Args: args}
	return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{call}}, StopReason: llm.StopToolUse}, nil
}

func TestAskUserInChat(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	br, err := brain.New(brain.Config{Name: "Chewe"}, &brain.Workspace{Root: filepath.Join(dir, "ws")}, st, log)
	if err != nil {
		t.Fatal(err)
	}
	model := &askingModel{}
	router := llm.NewRouter(llm.RouterConfig{}, log, model)
	reg := tools.NewRegistry(tools.Policy{})
	reg.Register(permissions.AskUser())
	policy, _ := permissions.New(permissions.Settings{Mode: permissions.ModeAsk})
	runner := harness.New(harness.Config{Model: "m/x", Gate: policy}, router, st, reg, br, log)
	ch := &termChannel{}
	g := New(Config{Channels: map[string]ChannelPolicy{"cli": {Owners: []string{"me"}, DMPolicy: PolicyOpen}}, Concurrency: 2},
		runner, router, st, br, log, ch)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go g.Run(ctx)
	time.Sleep(30 * time.Millisecond)

	owner := channel.Inbound{Channel: "cli", ChatID: "c", UserID: "me", IsDM: true, Text: "pick a colour"}
	g.OnMessage(ctx, owner)
	waitFor(t, func() bool {
		ch.mu.Lock()
		defer ch.mu.Unlock()
		return strings.Contains(strings.Join(ch.events, "\n"), "Which colour?")
	})
	ch.mu.Lock()
	sent := strings.Join(ch.events, "\n")
	ch.mu.Unlock()
	if !strings.Contains(sent, "1. Blue") || !strings.Contains(sent, "2. Red") {
		t.Fatalf("question sent as %q", sent)
	}

	// Someone else in the chat can't answer for the owner.
	g.OnMessage(ctx, channel.Inbound{Channel: "cli", ChatID: "c", UserID: "guest", IsDM: true, Text: "1"})
	time.Sleep(30 * time.Millisecond)
	model.mu.Lock()
	early := model.last
	model.mu.Unlock()
	if early != "" {
		t.Fatalf("a stranger's reply answered: %q", early)
	}

	reply := owner
	reply.Text = "2"
	g.OnMessage(ctx, reply)
	// The owner's answer reaches their question. (The guest's "1" is a turn
	// of its own, queued behind the owner's; it can't use ask_user, so its
	// result may land after the owner's: look at every result.)
	waitFor(t, func() bool { return model.answered("Red") })
	if model.answered("Blue") {
		t.Fatal("the guest's \"1\" was taken as an answer")
	}
}

func TestFormatQuestion(t *testing.T) {
	out := formatQuestion(tools.Question{Approval: true, Text: "Run this command?", Detail: "rm -rf build", Options: []tools.Option{{Label: "Allow"}, {Label: "Deny", Description: "or type"}}})
	for _, want := range []string{"🔐 Run this command?", "rm -rf build", "1. Allow", "2. Deny (or type)", "Reply with a number"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
}
