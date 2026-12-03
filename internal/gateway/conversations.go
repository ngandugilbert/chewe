package gateway

import (
	"context"
	"crypto/rand"
	"encoding/base32"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/chewe-ai/chewe/internal/channel"
	"github.com/chewe-ai/chewe/internal/llm"
	"github.com/chewe-ai/chewe/internal/store"
)

// Slot identifies a chat that holds conversations: a DM, a channel, a
// thread or the terminal.
type Slot struct {
	Channel, ChatID, ThreadID, UserID string
}

// SlotOf is the chat a message belongs to.
func SlotOf(in channel.Inbound) Slot {
	return Slot{Channel: in.Channel, ChatID: in.ChatID, ThreadID: in.ThreadID, UserID: in.UserID}
}

// Key is the slot's id (also its lane: one reply at a time per chat).
func (s Slot) Key() string {
	return sessionKey(channel.Inbound{Channel: s.Channel, ChatID: s.ChatID, ThreadID: s.ThreadID})
}

// Conversation describes one conversation for listing.
type Conversation struct {
	store.Conversation
	Short  string // short reference, e.g. "k3f9qa"
	Active bool
}

// ErrNoConversation is returned when a reference matches nothing.
var ErrNoConversation = errors.New("no such conversation")

// session returns the slot's active conversation, creating it if needed.
func (g *Gateway) session(ctx context.Context, s Slot) (*store.Session, error) {
	id, err := g.store.ActiveSession(ctx, s.Key())
	if err != nil {
		return nil, err
	}
	return g.store.EnsureSession(ctx, store.Session{ID: id, Slot: s.Key(),
		Channel: s.Channel, ChatID: s.ChatID, ThreadID: s.ThreadID, UserID: s.UserID})
}

// ActiveConversation returns the slot's active conversation.
func (g *Gateway) ActiveConversation(ctx context.Context, s Slot) (*store.Session, error) {
	return g.session(ctx, s)
}

// Conversations lists the slot's conversations, most recent first.
func (g *Gateway) Conversations(ctx context.Context, s Slot) ([]Conversation, error) {
	active, err := g.store.ActiveSession(ctx, s.Key())
	if err != nil {
		return nil, err
	}
	list, err := g.store.ListConversations(ctx, s.Key(), 500)
	if err != nil {
		return nil, err
	}
	out := make([]Conversation, len(list))
	for i, c := range list {
		out[i] = Conversation{Conversation: c, Short: shortID(c.ID), Active: c.ID == active}
	}
	return out, nil
}

// NewConversation starts a fresh conversation in the slot. The old one is
// kept and can be resumed. Memory is shared by all conversations.
func (g *Gateway) NewConversation(ctx context.Context, s Slot) (*store.Session, error) {
	g.stopSlot(s)
	cur, err := g.session(ctx, s)
	if err != nil {
		return nil, err
	}
	if n, _ := g.prompts(ctx, cur.ID); n == 0 {
		return cur, nil // already fresh
	}
	id := s.Key() + "/" + newShortID()
	sess, err := g.store.EnsureSession(ctx, store.Session{ID: id, Slot: s.Key(), Model: cur.Model,
		Channel: s.Channel, ChatID: s.ChatID, ThreadID: s.ThreadID, UserID: s.UserID})
	if err != nil {
		return nil, err
	}
	if cur.Model != "" {
		_ = g.store.SetSessionModel(ctx, id, cur.Model) // keep a model chosen for this chat
	}
	return sess, g.store.SetActiveSession(ctx, s.Key(), id)
}

// ResumeConversation makes a conversation active again. ref is an id, a
// short id, a number from the list (1 = most recent) or words of its title.
func (g *Gateway) ResumeConversation(ctx context.Context, s Slot, ref string) (*store.Session, error) {
	c, err := g.findConversation(ctx, s, ref)
	if err != nil {
		return nil, err
	}
	g.stopSlot(s)
	if err := g.store.SetActiveSession(ctx, s.Key(), c.ID); err != nil {
		return nil, err
	}
	return g.store.GetSession(ctx, c.ID)
}

// ForkConversation copies a conversation (ref "" = the active one) into a
// new one and switches to it. With before > 0 the fork keeps only the
// messages before that message id, so the conversation can take another
// turn from there; the message itself is returned so it can be edited and
// sent again.
func (g *Gateway) ForkConversation(ctx context.Context, s Slot, ref string, before int64) (*store.Session, string, error) {
	var src *store.Session
	var err error
	if ref == "" {
		src, err = g.session(ctx, s)
	} else {
		var c Conversation
		if c, err = g.findConversation(ctx, s, ref); err == nil {
			src, err = g.store.GetSession(ctx, c.ID)
		}
	}
	if err != nil {
		return nil, "", err
	}
	if src == nil {
		return nil, "", ErrNoConversation
	}
	var resend string
	if before > 0 {
		msgs, err := g.store.Transcript(ctx, src.ID)
		if err != nil {
			return nil, "", err
		}
		found := false
		for _, m := range msgs {
			if m.ID == before {
				found, resend = true, store.PromptText(m.Message)
			}
		}
		if !found {
			return nil, "", fmt.Errorf("that message isn't in this conversation")
		}
	}
	g.stopSlot(s)
	title := forkTitle(src.Title)
	id := s.Key() + "/" + newShortID()
	if err := g.store.ForkSession(ctx, src, id, title, before); err != nil {
		return nil, "", err
	}
	if err := g.store.SetActiveSession(ctx, s.Key(), id); err != nil {
		return nil, "", err
	}
	sess, err := g.store.GetSession(ctx, id)
	return sess, resend, err
}

// RenameConversation titles a conversation (ref "" = the active one).
func (g *Gateway) RenameConversation(ctx context.Context, s Slot, ref, title string) error {
	title = cleanTitle(title)
	if title == "" {
		return fmt.Errorf("the title is empty")
	}
	id, err := g.refID(ctx, s, ref)
	if err != nil {
		return err
	}
	return g.store.SetTitle(ctx, id, title)
}

// DeleteConversation removes a conversation (ref "" = the active one). If it
// was active, the chat starts a fresh one.
func (g *Gateway) DeleteConversation(ctx context.Context, s Slot, ref string) error {
	id, err := g.refID(ctx, s, ref)
	if err != nil {
		return err
	}
	active, err := g.store.ActiveSession(ctx, s.Key())
	if err != nil {
		return err
	}
	if id == active {
		g.stopSlot(s)
	}
	if err := g.store.DeleteSession(ctx, id); err != nil {
		return err
	}
	if id == active {
		return g.store.SetActiveSession(ctx, s.Key(), s.Key()+"/"+newShortID())
	}
	return nil
}

// Transcript is everything said in a conversation (ref "" = the active one).
// Attached files are referenced by path; their data is not loaded.
func (g *Gateway) Transcript(ctx context.Context, s Slot, ref string) ([]store.StoredMessage, error) {
	id, err := g.refID(ctx, s, ref)
	if err != nil {
		return nil, err
	}
	return g.store.Transcript(ctx, id)
}

func (g *Gateway) refID(ctx context.Context, s Slot, ref string) (string, error) {
	if ref == "" {
		sess, err := g.session(ctx, s)
		if err != nil {
			return "", err
		}
		return sess.ID, nil
	}
	c, err := g.findConversation(ctx, s, ref)
	return c.ID, err
}

func (g *Gateway) findConversation(ctx context.Context, s Slot, ref string) (Conversation, error) {
	ref = strings.TrimSpace(ref)
	list, err := g.Conversations(ctx, s)
	if err != nil {
		return Conversation{}, err
	}
	if n, err := strconv.Atoi(ref); err == nil && n >= 1 && n <= len(list) {
		return list[n-1], nil
	}
	low := strings.ToLower(ref)
	for _, c := range list {
		if c.ID == ref || strings.EqualFold(c.Short, ref) {
			return c, nil
		}
	}
	var matches []Conversation
	for _, c := range list {
		if low != "" && strings.Contains(strings.ToLower(c.Title), low) {
			matches = append(matches, c)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return Conversation{}, ErrNoConversation
	}
	return Conversation{}, fmt.Errorf("%d conversations match %q; use its number or id", len(matches), ref)
}

func (g *Gateway) prompts(ctx context.Context, id string) (int, error) {
	msgs, err := g.store.Transcript(ctx, id)
	n := 0
	for _, m := range msgs {
		if m.Message.Role == llm.RoleUser && !isToolResults(m.Message) {
			n++
		}
	}
	return n, err
}

// stopSlot cancels the reply in progress in a chat (and drops queued messages).
func (g *Gateway) stopSlot(s Slot) {
	_, dropped := g.lanes.Cancel(s.Key())
	for _, d := range dropped {
		g.done(d)
	}
}

func isToolResults(m llm.Message) bool {
	return len(m.Parts) > 0 && m.Parts[0].Kind == llm.PartToolResult
}

// ---- titles ----

// titleAfterTurn names a conversation from its first message, then asks
// the background model for a better title.
func (g *Gateway) titleAfterTurn(ctx context.Context, sess *store.Session, input llm.Message) {
	if sess == nil || sess.Title != "" {
		return
	}
	quick := cleanTitle(store.PromptText(input))
	if quick == "" {
		quick = "Untitled"
	}
	if err := g.store.ReplaceTitle(ctx, sess.ID, "", quick); err != nil {
		return
	}
	sess.Title = quick
	text := store.PromptText(input)
	if utf8.RuneCountInString(text) < 4 {
		return
	}
	go func() {
		tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
		defer cancel()
		resp, err := g.router.Stream(tctx, &llm.Request{
			Background: true,
			Model:      g.runner.BackgroundModel(),
			System: []llm.SystemBlock{{Text: "You name conversations. Reply with only a short title (2 to 6 words, " +
				"no quotes, no trailing punctuation) for a conversation that starts with the user's message."}},
			Messages:  []llm.Message{llm.UserText(clipRunes(text, 2000))},
			MaxTokens: 600,
			Effort:    llm.EffortLow,
		}, nil)
		if err != nil {
			return
		}
		if t := cleanTitle(resp.Message.TextContent()); t != "" && t != quick {
			_ = g.store.ReplaceTitle(tctx, sess.ID, quick, t)
		}
	}()
}

// cleanTitle turns text into a one-line title of at most 60 characters.
func cleanTitle(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	s = strings.Trim(strings.TrimSpace(s), "\"'`*#")
	s = strings.TrimPrefix(s, "Title: ")
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > 60 {
		s = clipRunes(s, 59)
	}
	return strings.TrimRight(s, ".")
}

func forkTitle(t string) string {
	if t == "" {
		return "Fork"
	}
	if strings.HasSuffix(t, " (fork)") {
		return t
	}
	return cleanTitle(t) + " (fork)"
}

var b32 = base32.NewEncoding("abcdefghijkmnpqrstuvwxyz23456789").WithPadding(base32.NoPadding)

func newShortID() string {
	var b [5]byte
	_, _ = rand.Read(b[:])
	return b32.EncodeToString(b[:])[:6]
}

// shortID is the part of an id a person types: the suffix after the slot,
// or "main" for the chat's first conversation.
func shortID(id string) string {
	if i := strings.LastIndexByte(id, '/'); i >= 0 {
		return id[i+1:]
	}
	return "main"
}
