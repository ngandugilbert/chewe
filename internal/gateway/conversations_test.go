package gateway

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/chewe-ai/chewe/internal/channel"
	"github.com/chewe-ai/chewe/internal/llm"
	"github.com/chewe-ai/chewe/internal/store"
)

var term = Slot{Channel: "cli", ChatID: "terminal", UserID: "me"}

func say(t *testing.T, g *Gateway, ctx context.Context, model *echoModel, text string) {
	t.Helper()
	model.mu.Lock()
	n := len(model.reqs)
	model.mu.Unlock()
	g.OnMessage(ctx, channel.Inbound{Channel: "cli", ChatID: "terminal", UserID: "me", Text: text, IsDM: true, Mentioned: true})
	if strings.HasPrefix(text, "/") {
		return
	}
	waitFor(t, func() bool { model.mu.Lock(); defer model.mu.Unlock(); return len(model.reqs) > n })
	waitFor(t, func() bool { return !g.lanes.Busy(term.Key()) })
}

// lastRequestText is what the model was sent last, as one string.
func lastRequestText(m *echoModel) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var b strings.Builder
	for _, msg := range m.reqs[len(m.reqs)-1] {
		fmt.Fprintf(&b, "%s:%s\n", msg.Role, msg.TextContent())
	}
	return b.String()
}

func TestConversationsNewResumeFork(t *testing.T) {
	g, model, _, _, ctx := newFileGateway(t)

	say(t, g, ctx, model, "plan a trip to Lisbon")
	say(t, g, ctx, model, "make it a week")
	first, _ := g.ActiveConversation(ctx, term)
	if first.Title == "" {
		t.Fatal("no title after the first exchange")
	}

	// New: the next message starts from nothing, and the old one is listed.
	if _, err := g.NewConversation(ctx, term); err != nil {
		t.Fatal(err)
	}
	say(t, g, ctx, model, "when are taxes due?")
	if strings.Contains(lastRequestText(model), "Lisbon") {
		t.Fatalf("new conversation saw the old one:\n%s", lastRequestText(model))
	}
	list, err := g.Conversations(ctx, term)
	if err != nil || len(list) != 2 || !list[0].Active || list[1].Prompts != 2 {
		t.Fatalf("list: %+v %v", list, err)
	}
	if list[1].Preview != "make it a week" {
		t.Fatalf("preview %q", list[1].Preview)
	}

	// Resume by number: the old context is back.
	if _, err := g.ResumeConversation(ctx, term, "2"); err != nil {
		t.Fatal(err)
	}
	say(t, g, ctx, model, "and the budget?")
	if !strings.Contains(lastRequestText(model), "plan a trip to Lisbon") || strings.Contains(lastRequestText(model), "taxes") {
		t.Fatalf("resumed context:\n%s", lastRequestText(model))
	}

	// Fork from before "make it a week": only the first exchange is kept.
	msgs, _ := g.Transcript(ctx, term, "")
	var weekID int64
	for _, m := range msgs {
		if store.PromptText(m.Message) == "make it a week" {
			weekID = m.ID
		}
	}
	fork, resend, err := g.ForkConversation(ctx, term, "", weekID)
	if err != nil || resend != "make it a week" || fork.ParentID != first.ID || !strings.HasSuffix(fork.Title, "(fork)") {
		t.Fatalf("fork: %+v resend=%q err=%v", fork, resend, err)
	}
	say(t, g, ctx, model, "make it a weekend")
	req := lastRequestText(model)
	if !strings.Contains(req, "plan a trip to Lisbon") || strings.Contains(req, "make it a week\n") || strings.Contains(req, "budget") {
		t.Fatalf("fork context:\n%s", req)
	}
	orig, _ := g.store.Transcript(ctx, first.ID)
	if len(orig) != 6 { // three exchanges, untouched
		t.Fatalf("original changed: %d messages", len(orig))
	}

	// Delete the active fork: the chat gets a fresh conversation.
	if err := g.DeleteConversation(ctx, term, ""); err != nil {
		t.Fatal(err)
	}
	now, _ := g.ActiveConversation(ctx, term)
	if now.ID == fork.ID || now.Title != "" {
		t.Fatalf("after delete: %+v", now)
	}
	if list, _ := g.Conversations(ctx, term); len(list) != 2 {
		t.Fatalf("after delete: %d conversations", len(list))
	}
}

func TestForkKeepsObservationsThatFit(t *testing.T) {
	g, _, _, _, ctx := newFileGateway(t)
	sess, _ := g.session(ctx, term)
	var ids []int64
	for _, s := range []string{"a", "b", "c", "d"} {
		id, err := g.store.AppendMessage(ctx, sess.ID, llm.UserText(s))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	// "a b" are observed and out of context; "c" has a buffered observation.
	ab, _ := g.store.AddObservation(ctx, store.Observation{SessionID: sess.ID, Content: "notes on a and b", FirstMsgID: ids[0], LastMsgID: ids[1]})
	if err := g.store.ActivateObservations(ctx, sess.ID, []int64{ab}, ids[1]); err != nil {
		t.Fatal(err)
	}
	g.store.AddObservation(ctx, store.Observation{SessionID: sess.ID, Content: "notes on c", FirstMsgID: ids[2], LastMsgID: ids[2]})
	sess, _ = g.store.GetSession(ctx, sess.ID)

	check := func(before int64, wantActive string, wantBuffered, wantLive int) {
		t.Helper()
		id := "fork-" + string(rune('0'+before))
		if err := g.store.ForkSession(ctx, sess, id, "f", before); err != nil {
			t.Fatal(err)
		}
		f, _ := g.store.GetSession(ctx, id)
		live, _ := g.store.History(ctx, id)
		active, _ := g.store.Observations(ctx, id, store.ObsActive)
		buffered, _ := g.store.Observations(ctx, id, store.ObsBuffered)
		got := ""
		for _, o := range active {
			got += o.Content
		}
		if got != wantActive || len(buffered) != wantBuffered || len(live) != wantLive || f.ReflectedSeq == 0 {
			t.Fatalf("before=%d active=%q buffered=%d live=%d reflected=%d", before, got, len(buffered), len(live), f.ReflectedSeq)
		}
		// Observations point at the fork's own messages.
		for _, o := range append(active, buffered...) {
			if o.LastMsgID != 0 && o.LastMsgID <= ids[3] {
				t.Fatalf("observation still points at the original's messages: %+v", o)
			}
		}
	}
	check(0, "notes on a and b", 1, 2)      // everything: notes + c, d
	check(ids[3], "notes on a and b", 1, 1) // before d: notes + c
	check(ids[2], "notes on a and b", 0, 0) // before c: just the notes
	check(ids[1], "", 0, 1)                 // before b: the notes cover b, so a is live again
}

func TestConversationChatCommands(t *testing.T) {
	g, model, ch, _, ctx := newFileGateway(t)
	say(t, g, ctx, model, "plan a trip to Lisbon")
	say(t, g, ctx, model, "/new")
	say(t, g, ctx, model, "taxes question")

	replies := func() string {
		ch.mu.Lock()
		defer ch.mu.Unlock()
		return strings.Join(ch.events, "\n")
	}
	say(t, g, ctx, model, "/conversations")
	waitFor(t, func() bool { return strings.Contains(replies(), "Use !resume") })
	if !strings.Contains(replies(), "1. taxes question") || !strings.Contains(replies(), "2. plan a trip") || !strings.Contains(replies(), "← current") {
		t.Fatalf("list:\n%s", replies())
	}
	say(t, g, ctx, model, "/resume trip")
	waitFor(t, func() bool { return strings.Contains(replies(), "Back to") })
	cur, _ := g.ActiveConversation(ctx, term)
	if !strings.Contains(strings.ToLower(cur.Title), "trip") {
		t.Fatalf("resumed %q", cur.Title)
	}
	say(t, g, ctx, model, "/rename Portugal")
	waitFor(t, func() bool { return strings.Contains(replies(), "Renamed") })
	cur, _ = g.ActiveConversation(ctx, term)
	if cur.Title != "Portugal" {
		t.Fatalf("title %q", cur.Title)
	}
}

func TestCleanTitle(t *testing.T) {
	for in, want := range map[string]string{
		"\"Trip to Lisbon.\"\nextra": "Trip to Lisbon",
		"Title: Weekly plan":         "Weekly plan",
		strings.Repeat("word ", 30):  strings.TrimSpace(strings.Repeat("word ", 12)) + "…",
	} {
		if got := cleanTitle(in); got != want {
			t.Errorf("cleanTitle(%q) = %q, want %q", in, got, want)
		}
	}
}
