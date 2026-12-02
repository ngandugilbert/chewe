package gateway

import (
	"context"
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
	"github.com/chewe-ai/chewe/internal/store"
	"github.com/chewe-ai/chewe/internal/tools"
)

// essayModel streams the start of an essay and stalls until cancelled; any
// later request gets a short answer. It records what it was sent.
type essayModel struct {
	mu       sync.Mutex
	calls    int
	requests [][]llm.Message
}

func (*essayModel) Name() string { return "m" }

func (e *essayModel) Stream(ctx context.Context, req *llm.Request, on llm.EventFunc) (*llm.Response, error) {
	e.mu.Lock()
	e.calls++
	n := e.calls
	e.requests = append(e.requests, append([]llm.Message(nil), req.Messages...))
	e.mu.Unlock()
	if n == 1 {
		on(llm.Event{Type: llm.EventTextDelta, Text: "Chapter one. It was a dark"})
		<-ctx.Done()
		return nil, ctx.Err()
	}
	on(llm.Event{Type: llm.EventTextDelta, Text: "A poem about the sea."})
	return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text("A poem about the sea.")}},
		StopReason: llm.StopEnd, Provider: "m", Model: "x"}, nil
}

// termChannel records what a terminal-style interface receives.
type termChannel struct {
	mu     sync.Mutex
	events []string
	done   int
}

func (c *termChannel) rec(s string)                                     { c.mu.Lock(); c.events = append(c.events, s); c.mu.Unlock() }
func (*termChannel) Name() string                                       { return "cli" }
func (*termChannel) MaxMessageLen() int                                 { return 1 << 20 }
func (*termChannel) Start(ctx context.Context, _ channel.Handler) error { <-ctx.Done(); return nil }
func (c *termChannel) Send(_ context.Context, _ channel.Target, text string) (string, error) {
	c.rec("reply:" + text)
	return "", nil
}
func (c *termChannel) WriteDelta(_ channel.Target, t string)    { c.rec("delta:" + t) }
func (*termChannel) EndStream(channel.Target)                   {}
func (*termChannel) Thinking(channel.Target, string)            {}
func (*termChannel) Reset(channel.Target)                       {}
func (*termChannel) ToolStarted(channel.Target, string)         {}
func (*termChannel) ToolFinished(channel.Target, string, error) {}
func (c *termChannel) Stopped(channel.Target)                   { c.rec("stopped") }
func (c *termChannel) Done()                                    { c.mu.Lock(); c.done++; c.mu.Unlock() }

func TestSendNowInterruptsAndKeepsContext(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	br, err := brain.New(brain.Config{Name: "Chewe"}, &brain.Workspace{Root: filepath.Join(dir, "ws")}, st, log)
	if err != nil {
		t.Fatal(err)
	}
	model := &essayModel{}
	router := llm.NewRouter(llm.RouterConfig{}, log, model)
	runner := harness.New(harness.Config{Model: "m/x"}, router, st, tools.NewRegistry(tools.Policy{}), br, log)
	ch := &termChannel{}
	g := New(Config{Channels: map[string]ChannelPolicy{"cli": {Owners: []string{"me"}, DMPolicy: PolicyOwner}}, Concurrency: 2},
		runner, router, st, br, log, ch)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go g.Run(ctx)
	time.Sleep(50 * time.Millisecond)

	msg := func(text string, interrupt bool) channel.Inbound {
		return channel.Inbound{Channel: "cli", ChatID: "terminal", UserID: "me", Text: text, IsDM: true, Mentioned: true, Interrupt: interrupt}
	}
	g.OnMessage(ctx, msg("write a long essay", false))
	waitFor(t, func() bool { model.mu.Lock(); defer model.mu.Unlock(); return model.calls == 1 })
	time.Sleep(20 * time.Millisecond)
	g.OnMessage(ctx, msg("actually, a poem about the sea", true))

	waitFor(t, func() bool { ch.mu.Lock(); defer ch.mu.Unlock(); return ch.done == 2 })
	ch.mu.Lock()
	events := strings.Join(ch.events, "|")
	ch.mu.Unlock()
	if !strings.Contains(events, "stopped") || !strings.Contains(events, "reply:A poem about the sea.") ||
		strings.Index(events, "stopped") > strings.Index(events, "reply:A poem") {
		t.Fatalf("events: %s", events)
	}

	// The second request carries the interrupted partial reply, then the new message.
	model.mu.Lock()
	second := model.requests[1]
	model.mu.Unlock()
	var roles []string
	for _, m := range second {
		roles = append(roles, string(m.Role))
	}
	n := len(second)
	if n < 3 || !strings.Contains(second[n-2].TextContent(), "It was a dark") ||
		!strings.Contains(second[n-2].TextContent(), harness.InterruptedMark) ||
		!strings.Contains(second[n-1].TextContent(), "a poem about the sea") {
		t.Fatalf("second request roles=%v last=%q / %q", roles, second[n-2].TextContent(), second[n-1].TextContent())
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
