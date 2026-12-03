package harness

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chewe-ai/chewe/internal/llm"
	"github.com/chewe-ai/chewe/internal/store"
	"github.com/chewe-ai/chewe/internal/tools"
)

// memModel answers the observer, the reflector and the conversation
// differently, and records what each saw.
type memModel struct {
	mu          sync.Mutex
	observed    int            // observer calls
	reflected   int            // reflector calls
	main        []llm.Request  // conversation requests
	observedAt  []int          // observer calls made before each conversation request
	overflowFor func(int) bool // reject the n-th conversation call as too long
	reflection  string         // reflector reply
	observerIn  []string       // observer prompts
}

func (m *memModel) Name() string { return "mem" }

func (m *memModel) Stream(_ context.Context, req *llm.Request, _ llm.EventFunc) (*llm.Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	reply := func(s string) (*llm.Response, error) {
		return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text(s)}}, StopReason: llm.StopEnd}, nil
	}
	system := ""
	if len(req.System) > 0 {
		system = req.System[0].Text
	}
	switch {
	case strings.HasPrefix(system, "You are the observer"):
		m.observed++
		m.observerIn = append(m.observerIn, req.Messages[0].TextContent())
		return reply("<observations>\nDate: 2026-12-03 (Thu)\n- 🔴 10:00 OBS-" + itoa(m.observed) + " user said things\n</observations>\n<current_task>\nTASK-" + itoa(m.observed) + "\n</current_task>")
	case strings.HasPrefix(system, "You are the reflector"):
		m.reflected++
		return reply(cmpOr(m.reflection, "<observations>\nDate: 2026-12-03 (Thu)\n- 🔴 10:00 REFLECTED\n</observations>"))
	}
	n := len(m.main)
	cp := *req
	cp.Messages = append([]llm.Message(nil), req.Messages...)
	m.main = append(m.main, cp)
	m.observedAt = append(m.observedAt, m.observed)
	if m.overflowFor != nil && m.overflowFor(n) {
		return nil, &llm.Error{Kind: llm.ErrContextLength, Provider: "mem", Model: "m", Status: 400}
	}
	return reply("ok")
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func itoa(n int) string { return strconv.Itoa(n) }

func memSetup(t *testing.T, mc MemoryConfig) (*Runner, *store.Store, *store.Session, *memModel) {
	t.Helper()
	model := &memModel{}
	r, st, sess := setup(t, &fakeModel{})
	r.provider = model
	mc.defaults()
	r.SetMemory(mc)
	return r, st, sess, model
}

// seedTurns stores n finished turns, each with a tool exchange, of about
// 2×size characters of text.
func seedTurns(t *testing.T, st *store.Store, sessID string, n, size int) {
	t.Helper()
	ctx := context.Background()
	big := strings.Repeat("x", size)
	for range n {
		st.AppendMessage(ctx, sessID, llm.UserText(big))
		st.AppendMessage(ctx, sessID, llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{call("c", "echo", `{}`)}})
		st.AppendMessage(ctx, sessID, llm.Message{Role: llm.RoleUser, Parts: []llm.Part{{Kind: llm.PartToolResult, ToolCallID: "c", Text: "ok"}}})
		st.AppendMessage(ctx, sessID, llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text(big)}})
	}
}

func owner() tools.Caller { return tools.Caller{IsOwner: true} }

func TestBlockingObservationKeepsRecentTurnsAndToolPairs(t *testing.T) {
	// No background buffering: the observer runs when history passes the limit.
	r, st, sess, model := memSetup(t, MemoryConfig{ObserveAtTokens: 500, BufferEveryTokens: -1, KeepRecentTokens: 150})
	ctx := context.Background()
	seedTurns(t, st, sess.ID, 6, 400) // ~1200 tokens
	if _, err := r.Run(ctx, Turn{Session: sess, Caller: owner(), Input: llm.UserText("next")}); err != nil {
		t.Fatal(err)
	}
	r.WaitBackground()
	if model.observed == 0 {
		t.Fatal("observer never ran")
	}
	msgs := model.main[0].Messages
	if !strings.Contains(msgs[0].TextContent(), "OBS-1") || !strings.Contains(msgs[0].TextContent(), "TASK-1") {
		t.Fatalf("observation prefix missing: %q", msgs[0].TextContent())
	}
	if !isTurnStart(msgs[2]) {
		t.Fatalf("history resumed mid tool exchange: %+v", msgs[2])
	}
	live := msgs[2 : len(msgs)-1]
	if got := EstimateTokens(live); got < 150 || len(live) >= 24 {
		t.Fatalf("recent turns kept: %d tokens in %d messages", got, len(live))
	}
	// The messages left the context but stay stored.
	all, _ := st.Transcript(ctx, sess.ID)
	if len(all) != 24+2 {
		t.Fatalf("transcript has %d messages", len(all))
	}
}

func TestBackgroundObservationsActivateWithoutBlocking(t *testing.T) {
	r, st, sess, model := memSetup(t, MemoryConfig{ObserveAtTokens: 800, BufferEveryTokens: 150, KeepRecentTokens: 150})
	ctx := context.Background()
	big := strings.Repeat("y", 800) // ~200 tokens per user message
	var activatedAt int
	for i := range 8 {
		before := model.observed
		if _, err := r.Run(ctx, Turn{Session: sess, Caller: owner(), Input: llm.UserText(big)}); err != nil {
			t.Fatal(err)
		}
		if model.observedAt[len(model.observedAt)-1] != before {
			t.Fatalf("turn %d waited for the observer", i)
		}
		r.WaitBackground()
		if activatedAt == 0 && strings.Contains(model.main[len(model.main)-1].Messages[0].TextContent(), "conversation_observations") {
			activatedAt = i
		}
	}
	if model.observed < 2 {
		t.Fatalf("background observer ran %d times", model.observed)
	}
	if activatedAt == 0 {
		t.Fatal("observations never replaced old messages")
	}
	// The observer continues the log rather than starting over.
	if !strings.Contains(model.observerIn[len(model.observerIn)-1], "<previous_observations>") {
		t.Fatal("observer did not see the previous observations")
	}
	// Live history stays bounded.
	h, _ := st.History(ctx, sess.ID)
	if got := storedTokens(h); got > r.Memory().BlockAtTokens {
		t.Fatalf("live history is %d tokens", got)
	}
}

func TestReflectionCondensesTheLog(t *testing.T) {
	r, st, sess, model := memSetup(t, MemoryConfig{ObserveAtTokens: 500, ReflectAtTokens: 200})
	ctx := context.Background()
	for range 3 {
		id, _ := st.AddObservation(ctx, store.Observation{SessionID: sess.ID, Content: strings.Repeat("- 🟡 note ", 40), Tokens: 100, CurrentTask: "T"})
		st.ActivateObservations(ctx, sess.ID, []int64{id}, 0)
	}
	if _, err := r.Run(ctx, Turn{Session: sess, Caller: owner(), Input: llm.UserText("hi")}); err != nil {
		t.Fatal(err)
	}
	r.WaitBackground()
	if model.reflected == 0 {
		t.Fatal("reflector never ran")
	}
	active, _ := st.Observations(ctx, sess.ID, store.ObsActive)
	if len(active) != 1 || active[0].Kind != store.ObsKindReflection || !strings.Contains(active[0].Content, "REFLECTED") || active[0].CurrentTask != "T" {
		t.Fatalf("after reflection: %+v", active)
	}
	// A reflection that doesn't condense anything is rejected.
	model.reflection = "<observations>\n" + strings.Repeat("- 🟡 longer note ", 400) + "\n</observations>"
	if err := r.reflect(ctx, sess.ID); err == nil {
		t.Fatal("a longer rewrite must not replace the log")
	}
}

func TestContextOverflowObservesAndRetries(t *testing.T) {
	r, st, sess, model := memSetup(t, MemoryConfig{ObserveAtTokens: 100_000})
	ctx := context.Background()
	seedTurns(t, st, sess.ID, 3, 400)
	model.overflowFor = func(n int) bool { return n == 0 }
	res, err := r.Run(ctx, Turn{Session: sess, Caller: owner(), Input: llm.UserText("now")})
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "ok" || len(model.main) != 2 {
		t.Fatalf("text=%q calls=%d", res.Text, len(model.main))
	}
	retry := model.main[1].Messages
	if !strings.Contains(retry[0].TextContent(), "OBS-") || len(retry) != 3 {
		t.Fatalf("retry should be observations + the current turn, got %d messages", len(retry))
	}
	if !strings.Contains(retry[2].TextContent(), "now") {
		t.Fatalf("current turn lost: %+v", retry[2])
	}
}

func TestActivationNeverBreaksTheChain(t *testing.T) {
	r, st, sess, _ := memSetup(t, MemoryConfig{ObserveAtTokens: 100})
	ctx := context.Background()
	seedTurns(t, st, sess.ID, 3, 400)
	h, _ := st.History(ctx, sess.ID)
	// A buffered block that starts after the first live message would drop
	// unobserved messages if activated.
	st.AddObservation(ctx, store.Observation{SessionID: sess.ID, Content: "x", FirstMsgID: h[4].ID, LastMsgID: h[7].ID})
	next, err := r.activateBuffered(ctx, sess.ID, 0)
	if err != nil || next != nil {
		t.Fatalf("activated across a gap: %v %v", next, err)
	}
	// One that ends mid tool exchange can't be activated on its own.
	st2, _ := st.EnsureSession(ctx, store.Session{ID: "s2", Channel: "test", ChatID: "c2"})
	seedTurns(t, st, st2.ID, 2, 400)
	h, _ = st.History(ctx, st2.ID)
	st.AddObservation(ctx, store.Observation{SessionID: st2.ID, Content: "a", FirstMsgID: h[0].ID, LastMsgID: h[1].ID})
	if next, _ := r.activateBuffered(ctx, st2.ID, 0); next != nil {
		t.Fatal("activated a block that ends before its tool result")
	}
	st.AddObservation(ctx, store.Observation{SessionID: st2.ID, Content: "b", FirstMsgID: h[2].ID, LastMsgID: h[3].ID})
	next, _ = r.activateBuffered(ctx, st2.ID, 0)
	if next == nil || len(next) != 4 || !isTurnStart(next[0].Message) {
		t.Fatalf("chained activation: %+v", next)
	}
}

func TestParseObserverOutput(t *testing.T) {
	notes, task := parseObserverOutput("<observations>\nDate: x\n- 🔴 a\n</observations>\n<current_task>\ndo y\n</current_task>")
	if notes != "Date: x\n- 🔴 a" || task != "do y" {
		t.Fatalf("%q %q", notes, task)
	}
	notes, task = parseObserverOutput("Date: x\n- 🔴 untagged")
	if notes != "Date: x\n- 🔴 untagged" || task != "" {
		t.Fatalf("%q %q", notes, task)
	}
}

func TestObserverTranscriptIsDated(t *testing.T) {
	loc := time.FixedZone("CAT", 2*3600)
	at := time.Date(2026, 12, 3, 8, 5, 0, 0, time.UTC)
	out := ObserverTranscript([]store.StoredMessage{
		{Message: llm.UserText(ContextTag + "\nNow: x\n</turn_context>\nhello"), At: at},
		{Message: llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text("hi")}}, At: at.Add(25 * time.Hour)},
	}, loc)
	if !strings.Contains(out, "Date: 2026-12-03 (Thu)\n[10:05] User: hello") || !strings.Contains(out, "Date: 2026-12-04 (Fri)\n[11:05] Assistant: hi") {
		t.Fatalf("transcript:\n%s", out)
	}
	if strings.Contains(out, "Now: x") {
		t.Fatal("turn context leaked into the transcript")
	}
}

func TestNotesFinishedAfterNewStayInTheOldConversation(t *testing.T) {
	r, st, sess, _ := memSetup(t, MemoryConfig{ObserveAtTokens: 100})
	ctx := context.Background()
	seedTurns(t, st, sess.ID, 2, 400)
	old, _ := st.History(ctx, sess.ID)
	st.ResetSession(ctx, sess.ID) // /new while the observer was busy
	st.AddObservation(ctx, store.Observation{SessionID: sess.ID, Content: "old notes", FirstMsgID: old[0].ID, LastMsgID: old[3].ID})
	if bufs, _ := st.Observations(ctx, sess.ID, store.ObsBuffered); len(bufs) != 0 {
		t.Fatalf("old notes leaked into the new conversation: %+v", bufs)
	}
	// A stale buffered block never blocks newer ones.
	seedTurns(t, st, sess.ID, 2, 400)
	h, _ := st.History(ctx, sess.ID)
	st.AddObservation(ctx, store.Observation{SessionID: sess.ID, Content: "new", FirstMsgID: h[0].ID, LastMsgID: h[3].ID})
	if next, err := r.activateBuffered(ctx, sess.ID, 0); err != nil || len(next) != 4 {
		t.Fatalf("activation after a reset: %d %v", len(next), err)
	}
}
