package store

import (
	"context"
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

func TestSessionEpochsAndCompaction(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	sess, _ := s.EnsureSession(ctx, Session{ID: "x", Channel: "cli", ChatID: "t"})
	id1, _ := s.AppendMessage(ctx, sess.ID, llm.UserText("one"))
	s.AppendMessage(ctx, sess.ID, llm.UserText("two"))
	if err := s.Compact(ctx, sess.ID, id1, "sum"); err != nil {
		t.Fatal(err)
	}
	h, _ := s.History(ctx, sess.ID)
	if len(h) != 1 || h[0].Message.TextContent() != "two" {
		t.Fatalf("history after compact: %+v", h)
	}
	s.ResetSession(ctx, sess.ID)
	h, _ = s.History(ctx, sess.ID)
	if len(h) != 0 {
		t.Fatal("reset should start an empty epoch")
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
