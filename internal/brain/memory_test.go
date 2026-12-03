package brain

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/chewe-ai/chewe/internal/llm"
	"github.com/chewe-ai/chewe/internal/store"
	"github.com/chewe-ai/chewe/internal/tools"
)

// scriptedModel answers each call with the next reply and records prompts.
type scriptedModel struct {
	mu      sync.Mutex
	replies []string
	prompts []string
}

func (s *scriptedModel) Name() string { return "scripted" }
func (s *scriptedModel) Stream(_ context.Context, req *llm.Request, _ llm.EventFunc) (*llm.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prompts = append(s.prompts, req.Messages[0].TextContent())
	reply := `{}`
	if len(s.replies) > 0 {
		reply, s.replies = s.replies[0], s.replies[1:]
	}
	return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text(reply)}}, StopReason: llm.StopEnd}, nil
}

func TestLongConversationsAreLearnedInChunks(t *testing.T) {
	b, st := newBrain(t)
	ctx := context.Background()
	sess, _ := st.EnsureSession(ctx, store.Session{ID: "s", Channel: "cli", ChatID: "t"})
	// ~300k characters: the old single pass kept only the last 120k.
	for i := range 30 {
		marker := "TOPIC" + itoa(int64(i)) + " "
		st.AppendMessage(ctx, sess.ID, llm.UserText(marker+strings.Repeat("u", 5000)))
		st.AppendMessage(ctx, sess.ID, assistantMsg(strings.Repeat("a", 5000)))
	}
	model := &scriptedModel{}
	l := &Learner{Brain: b, Store: st, Provider: model, Model: "m", Log: b.log}
	if err := l.ReflectSession(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	if len(model.prompts) < 3 {
		t.Fatalf("reviewed in %d passes", len(model.prompts))
	}
	all := strings.Join(model.prompts, "\n")
	for _, want := range []string{"TOPIC0 ", "TOPIC15 ", "TOPIC29 "} {
		if strings.Count(all, want) != 1 {
			t.Fatalf("%s reviewed %d times", want, strings.Count(all, want))
		}
	}
	for _, p := range model.prompts {
		if i := strings.Index(p, "<transcript>"); i < 0 || len(p[i:]) > reflectChunkChars+200 {
			t.Fatalf("a pass exceeded the chunk size: %d", len(p))
		}
	}
	if s, _ := st.GetSession(ctx, sess.ID); s.ReflectedSeq == 0 {
		t.Fatal("progress not recorded")
	}
}

func TestBusyConversationsAreLearnedWithoutGoingQuiet(t *testing.T) {
	_, st := newBrain(t)
	ctx := context.Background()
	sess, _ := st.EnsureSession(ctx, store.Session{ID: "s", Channel: "cli", ChatID: "t"})
	for range 5 {
		st.AppendMessage(ctx, sess.ID, llm.UserText("hi"))
	}
	if got, _ := st.SessionsToReflect(ctx, 1<<40, 0); len(got) != 0 {
		t.Fatal("an active, small conversation was picked up")
	}
	if got, _ := st.SessionsToReflect(ctx, 1<<40, 5); len(got) != 1 {
		t.Fatal("a busy conversation was not picked up")
	}
}

func TestFullProfileIsCondensedInsteadOfDroppingUpdates(t *testing.T) {
	b, st := newBrain(t)
	ctx := context.Background()
	// Fill Work close to the limit.
	if _, err := b.ws.EditSection(SectionEdit{File: UserFile, Section: "Basics", Mode: EditAppend, Content: "- Name: Gilbert"}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ws.EditSection(SectionEdit{File: UserFile, Section: "Work", Mode: EditAppend, Content: manyLines(330)}); err != nil {
		t.Fatal(err)
	}
	model := &scriptedModel{replies: []string{
		// The reflection adds a person; it doesn't fit.
		`{"profile":[{"section":"People","mode":"append","content":"- Wife: Mwila, a nurse at UTH"}]}`,
		// The condenser shortens Work and moves the detail to memory.
		`{"profile":[{"section":"Work","content":"- Software engineer; many projects (details in memory)"}],
		  "memories":[{"kind":"fact","content":"Gilbert's project list: details 0 to 329"}]}`,
	}}
	sess, _ := st.EnsureSession(ctx, store.Session{ID: "s", Channel: "cli", ChatID: "t"})
	st.AppendMessage(ctx, sess.ID, userMsg("My wife Mwila is a nurse at UTH."))
	st.AppendMessage(ctx, sess.ID, assistantMsg("Noted."))
	l := &Learner{Brain: b, Store: st, Provider: model, Model: "m", Log: b.log}
	if err := l.ReflectSession(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}
	profile := b.ws.Read(UserFile)
	if !strings.Contains(profile, "Mwila") || !strings.Contains(profile, "- Name: Gilbert") || strings.Contains(profile, "detail number 5") {
		t.Fatalf("profile:\n%s", profile)
	}
	ms, _ := st.SearchMemories(ctx, "project list", 5)
	if len(ms) != 1 {
		t.Fatalf("detail not moved to memory: %+v", ms)
	}
	if len(profile) > MaxProfileChars*85/100 {
		t.Fatalf("profile still %d characters", len(profile))
	}
}

func TestCondenseRejectsARewriteThatIsNotShorter(t *testing.T) {
	b, st := newBrain(t)
	ctx := context.Background()
	b.ws.EditSection(SectionEdit{File: UserFile, Section: "Work", Mode: EditAppend, Content: "- Engineer"})
	before := b.ws.Read(UserFile)
	model := &scriptedModel{replies: []string{`{"profile":[{"section":"Work","content":"` + strings.Repeat("- longer line\\n", 50) + `"}]}`}}
	l := &Learner{Brain: b, Store: st, Provider: model, Model: "m", Log: b.log}
	if err := l.condenseProfile(ctx); err == nil {
		t.Fatal("expected the longer rewrite to be rejected")
	}
	if b.ws.Read(UserFile) != before {
		t.Fatal("profile changed")
	}
}

func TestRecallUsesTheCurrentTaskForShortFollowUps(t *testing.T) {
	b, st := newBrain(t)
	ctx := context.Background()
	st.AddMemory(ctx, store.Memory{Kind: store.KindFact, Content: "The Xero migration needs Mutale's approval of the chart of accounts"})
	sess, _ := st.EnsureSession(ctx, store.Session{ID: "s", Channel: "cli", ChatID: "t"})
	id, _ := st.AddObservation(ctx, store.Observation{SessionID: sess.ID, Content: "- 🔴 notes", CurrentTask: "Xero migration paused at step 4"})
	st.ActivateObservations(ctx, sess.ID, []int64{id}, 0)
	got := b.TurnContext(ctx, sess, tools.Caller{IsOwner: true}, llm.UserText("ok, go ahead"))
	if !strings.Contains(got, "Mutale") {
		t.Fatalf("turn context:\n%s", got)
	}
}

func TestSystemPromptListsAreBounded(t *testing.T) {
	b, st := newBrain(t)
	ctx := context.Background()
	for i := range 40 {
		st.AddMemory(ctx, store.Memory{Kind: store.KindLesson, Content: "When X" + itoa(int64(i)) + ", " + strings.Repeat("do Y ", 60)})
	}
	if got := b.memoryList(ctx, store.KindLesson, 40); len(got) > maxListChars {
		t.Fatalf("lesson list is %d characters", len(got))
	}
}
