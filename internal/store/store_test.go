package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/chewe-ai/chewe/internal/llm"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestMemorySearchRanksRelevant(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	s.AddMemory(ctx, Memory{Kind: KindFact, Content: "Owner's daughter Mwila plays football on Saturdays"})
	s.AddMemory(ctx, Memory{Kind: KindPreference, Content: "Prefers short answers with bullet points"})
	s.AddMemory(ctx, Memory{Kind: KindFact, Content: "Works as a backend engineer writing Go"})

	got, err := s.SearchMemories(ctx, "when does Mwila have football?", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) == 0 || got[0].Content != "Owner's daughter Mwila plays football on Saturdays" {
		t.Fatalf("got %+v", got)
	}

	if err := s.ArchiveMemory(ctx, got[0].ID); err != nil {
		t.Fatal(err)
	}
	got, _ = s.SearchMemories(ctx, "Mwila football", 5)
	if len(got) != 0 {
		t.Fatalf("archived memory still recalled: %+v", got)
	}
}

func TestSearchSurvivesFTSSyntax(t *testing.T) {
	s := open(t)
	if _, err := s.SearchMemories(context.Background(), `"unbalanced AND (OR* NEAR`, 5); err != nil {
		t.Fatalf("query text must be escaped: %v", err)
	}
}

func TestSessionEpochsAndObservations(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	sess, _ := s.EnsureSession(ctx, Session{ID: "x", Channel: "cli", ChatID: "t"})
	id1, _ := s.AppendMessage(ctx, sess.ID, llm.UserText("one"))
	s.AppendMessage(ctx, sess.ID, llm.UserText("two"))
	oid, err := s.AddObservation(ctx, Observation{SessionID: sess.ID, Content: "- 🔴 said one", CurrentTask: "counting", FirstMsgID: id1, LastMsgID: id1})
	if err != nil {
		t.Fatal(err)
	}
	if h, _ := s.History(ctx, sess.ID); len(h) != 2 {
		t.Fatal("a buffered observation must not remove messages")
	}
	if err := s.ActivateObservations(ctx, sess.ID, []int64{oid}, id1); err != nil {
		t.Fatal(err)
	}
	h, _ := s.History(ctx, sess.ID)
	if len(h) != 1 || h[0].Message.TextContent() != "two" {
		t.Fatalf("history after activation: %+v", h)
	}
	if task, _ := s.CurrentTask(ctx, sess.ID); task != "counting" {
		t.Fatalf("task %q", task)
	}
	rid, err := s.Reflect(ctx, sess.ID, []int64{oid}, Observation{Content: "condensed", FirstMsgID: id1, LastMsgID: id1})
	if err != nil {
		t.Fatal(err)
	}
	active, _ := s.Observations(ctx, sess.ID, ObsActive)
	if len(active) != 1 || active[0].ID != rid || active[0].Kind != ObsKindReflection {
		t.Fatalf("after reflection: %+v", active)
	}
	s.ResetSession(ctx, sess.ID)
	h, _ = s.History(ctx, sess.ID)
	if len(h) != 0 {
		t.Fatal("reset should start an empty epoch")
	}
	if active, _ := s.Observations(ctx, sess.ID, ObsActive); len(active) != 0 {
		t.Fatal("reset should leave observations behind")
	}
	all, _ := s.MessagesSince(ctx, sess.ID, 0)
	if len(all) != 2 {
		t.Fatal("old messages must remain for audit and learning")
	}
}

func TestPairing(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	code, err := s.RequestPairing(ctx, "discord", "u1", "alice")
	if err != nil || len(code) != 8 {
		t.Fatalf("code=%q err=%v", code, err)
	}
	again, _ := s.RequestPairing(ctx, "discord", "u1", "alice")
	if again != code {
		t.Fatal("repeat requests should return the same code")
	}
	id, _ := s.ApprovePairing(ctx, code)
	if id == nil || id.UserID != "u1" {
		t.Fatalf("approve: %+v", id)
	}
	got, _ := s.GetIdentity(ctx, "discord", "u1")
	if got.Status != StatusAllowed {
		t.Fatalf("status=%s", got.Status)
	}
}

func TestUpgradeTurnsSummariesIntoReflections(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path))
	if err != nil {
		t.Fatal(err)
	}
	for i, m := range migrations[:3] {
		if _, err := db.Exec(m); err != nil {
			t.Fatalf("migration %d: %v", i+1, err)
		}
	}
	for _, q := range []string{
		`PRAGMA user_version = 3`,
		`INSERT INTO sessions(id, slot, channel, chat_id, summary, created_at, updated_at) VALUES ('s', 's', 'cli', 't', 'old summary', 1, 1)`,
		`INSERT INTO messages(session_id, role, parts, compacted, created_at) VALUES ('s', 'user', '[]', 1, 1), ('s', 'user', '[]', 1, 1), ('s', 'user', '[]', 0, 1)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()

	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	active, _ := s.Observations(context.Background(), "s", ObsActive)
	if len(active) != 1 || active[0].Content != "old summary" || active[0].Kind != ObsKindReflection || active[0].FirstMsgID != 1 || active[0].LastMsgID != 2 {
		t.Fatalf("after upgrade: %+v", active)
	}
}
