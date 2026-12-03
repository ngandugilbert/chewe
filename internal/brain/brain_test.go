package brain

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/chewe-ai/chewe/internal/llm"
	"github.com/chewe-ai/chewe/internal/store"
	"github.com/chewe-ai/chewe/internal/tools"
)

type cannedModel struct {
	reply string
	seen  string
}

func (c *cannedModel) Name() string { return "canned" }
func (c *cannedModel) Stream(_ context.Context, req *llm.Request, _ llm.EventFunc) (*llm.Response, error) {
	c.seen = req.Messages[0].TextContent()
	return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text(c.reply)}}, StopReason: llm.StopEnd}, nil
}

func newBrain(t *testing.T) (*Brain, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	b, err := New(Config{Name: "Test"}, &Workspace{Root: filepath.Join(dir, "ws")}, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	return b, st
}

func TestLearnerAppliesReflection(t *testing.T) {
	b, st := newBrain(t)
	ctx := context.Background()
	oldID, _ := st.AddMemory(ctx, store.Memory{Kind: store.KindFact, Content: "Owner lives in Lusaka"})

	sess, _ := st.EnsureSession(ctx, store.Session{ID: "s", Channel: "cli", ChatID: "t", UserID: "local"})
	st.AppendMessage(ctx, sess.ID, llm.UserText("<turn_context>\nNow: x\n</turn_context>\nI moved to Ndola last month. And please stop using tables, they break on my phone."))
	st.AppendMessage(ctx, sess.ID, llm.Message{Role: llm.RoleAssistant, Parts: []llm.Part{llm.Text("Got it.")}})
	st.AddFeedback(ctx, store.Feedback{SessionID: sess.ID, Signal: -1, Excerpt: "| a | b |"})

	model := &cannedModel{reply: "```json\n" + `{
	  "memories": [
	    {"op": "update", "id": ` + itoa(oldID) + `, "kind": "fact", "content": "Owner lives in Ndola (moved from Lusaka)", "confidence": 0.9},
	    {"op": "add", "kind": "preference", "content": "Avoid markdown tables; they render badly on the owner's phone", "confidence": 0.9},
	    {"op": "add", "kind": "bogus", "content": "ignored"}
	  ],
	  "skills": [{"name": "Bad Name!", "description": "x", "body": "y"}, {"name": "move-checklist", "description": "Help plan a home move", "body": "1. ..."}]
	}` + "\n```"}
	l := &Learner{Brain: b, Store: st, Provider: model, Model: "m", Log: b.log,
		IsOwnerSession: func(context.Context, *store.Session) bool { return true }}
	if err := l.ReflectSession(ctx, sess.ID); err != nil {
		t.Fatal(err)
	}

	if strings.Contains(model.seen, "<turn_context>") {
		t.Error("per-turn context must be stripped from the transcript")
	}
	if !strings.Contains(model.seen, "negative") || !strings.Contains(model.seen, "#"+itoa(oldID)) {
		t.Error("reflection prompt should include feedback and existing memories")
	}
	prefs, _ := st.ListMemories(ctx, store.KindPreference, 10)
	if len(prefs) != 1 {
		t.Fatalf("prefs=%+v", prefs)
	}
	facts, _ := st.SearchMemories(ctx, "Ndola", 5)
	if len(facts) != 1 || facts[0].ID != oldID {
		t.Fatalf("fact should be updated in place: %+v", facts)
	}
	if !b.ws.SkillExists("move-checklist") || b.ws.SkillExists("Bad Name!") {
		t.Error("skill validation failed")
	}

	// Learned preferences reach the owner's system prompt, never a stranger's.
	owner := joinBlocks(b.System(ctx, tools.Caller{IsOwner: true}))
	stranger := joinBlocks(b.System(ctx, tools.Caller{IsOwner: false}))
	if !strings.Contains(owner, "markdown tables") || strings.Contains(stranger, "markdown tables") {
		t.Error("preference visibility is wrong")
	}

	// Nothing new: second pass is a no-op.
	model.seen = ""
	if err := l.ReflectSession(ctx, sess.ID); err != nil || model.seen != "" {
		t.Fatalf("already-reflected messages were reviewed again (err=%v)", err)
	}
}

func joinBlocks(bs []llm.SystemBlock) string {
	var s []string
	for _, b := range bs {
		s = append(s, b.Text)
	}
	return strings.Join(s, "\n")
}

func itoa(i int64) string { return strconv.FormatInt(i, 10) }

type fakeCatalog struct{}

func (fakeCatalog) Catalog() string      { return "<available_skills>pdf-from-plugin</available_skills>" }
func (fakeCatalog) SkillNames() []string { return []string{"pdf-from-plugin"} }

func TestSystemListsSkillsFromTheCatalog(t *testing.T) {
	b, _ := newBrain(t)
	ctx := context.Background()
	// Without a catalog, the workspace's own skills are listed.
	if owner := joinBlocks(b.System(ctx, tools.Caller{IsOwner: true})); !strings.Contains(owner, "skill-authoring") {
		t.Errorf("workspace skill missing:\n%s", owner)
	}
	b.SetSkills(fakeCatalog{})
	owner := joinBlocks(b.System(ctx, tools.Caller{IsOwner: true}))
	if !strings.Contains(owner, "pdf-from-plugin") || !strings.Contains(owner, "skill_load") {
		t.Errorf("catalog or guidance missing:\n%s", owner)
	}
	if stranger := joinBlocks(b.System(ctx, tools.Caller{})); strings.Contains(stranger, "pdf-from-plugin") {
		t.Error("skills shown to a stranger")
	}
	if names := b.SkillNames(); len(names) != 1 || names[0] != "pdf-from-plugin" {
		t.Errorf("names %v", names)
	}
}
