package harness

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chewe-ai/chewe/internal/llm"
	"github.com/chewe-ai/chewe/internal/tools"
)

// slowModel streams some text, then blocks until cancelled.
type slowModel struct{ started chan struct{} }

func (slowModel) Name() string { return "slow" }

func (s slowModel) Stream(ctx context.Context, _ *llm.Request, on llm.EventFunc) (*llm.Response, error) {
	on(llm.Event{Type: llm.EventTextDelta, Text: "Chapter one. It was a dark"})
	close(s.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestInterruptedReplyIsRecorded(t *testing.T) {
	_, st, sess := setup(t, &fakeModel{})
	sm := slowModel{started: make(chan struct{})}
	r := New(Config{Model: "slow/m"}, sm, st, tools.NewRegistry(tools.Policy{}), staticBrain{}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-sm.started; cancel() }()
	if _, err := r.Run(ctx, Turn{Session: sess, Input: llm.UserText("write an essay")}); err == nil {
		t.Fatal("expected cancellation error")
	}
	hist, err := st.History(context.Background(), sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	last := hist[len(hist)-1].Message
	if last.Role != llm.RoleAssistant || !strings.Contains(last.TextContent(), "It was a dark") ||
		!strings.HasSuffix(last.TextContent(), InterruptedMark) {
		t.Fatalf("last message: %s %q", last.Role, last.TextContent())
	}
}

func TestLanesInterruptKeepsQueueAndRunsNow(t *testing.T) {
	var mu sync.Mutex
	var batches [][]int
	cancelled := make(chan struct{})
	l := NewLanes(context.Background(), 2, func(ctx context.Context, _ string, items []int) {
		if items[0] == 1 {
			<-ctx.Done() // a long reply, cut short
			close(cancelled)
		}
		mu.Lock()
		batches = append(batches, items)
		mu.Unlock()
	})
	l.Enqueue("k", 1)
	time.Sleep(20 * time.Millisecond)
	l.Enqueue("k", 2) // queued behind the reply
	if !l.Interrupt("k", 3) {
		t.Fatal("Interrupt should report it interrupted running work")
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("running work was not cancelled")
	}
	deadline := time.Now().Add(2 * time.Second)
	for l.Busy("k") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(batches) != 2 || len(batches[1]) != 2 || batches[1][0] != 2 || batches[1][1] != 3 {
		t.Fatalf("batches=%v, want [[1] [2 3]]", batches)
	}
	if l.Interrupt("idle", 9) {
		t.Fatal("Interrupt on an idle lane should just enqueue")
	}
}

func TestLanesCancelReturnsDropped(t *testing.T) {
	release := make(chan struct{})
	l := NewLanes(context.Background(), 1, func(ctx context.Context, _ string, _ []int) {
		select {
		case <-ctx.Done():
		case <-release:
		}
	})
	l.Enqueue("k", 1)
	time.Sleep(20 * time.Millisecond)
	l.Enqueue("k", 2)
	l.Enqueue("k", 3)
	running, dropped := l.Cancel("k")
	close(release)
	if !running || len(dropped) != 2 {
		t.Fatalf("running=%v dropped=%v", running, dropped)
	}
	l.Wait()
}
