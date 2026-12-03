package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/chewe-ai/chewe/internal/llm"
)

// A chat (a DM, a channel, a thread, the terminal) is a slot that can hold
// several conversations; one of them is active and receives new messages.
// A slot that was never switched uses the conversation whose id is the slot.

// Conversation summarises one conversation for listing.
type Conversation struct {
	ID       string
	Title    string
	ParentID string
	Prompts  int    // messages the person sent
	Preview  string // the last thing they said
	Created  time.Time
	Updated  time.Time
}

// notToolResult matches stored user messages that are prompts rather than
// tool results.
const notToolResult = `role = 'user' AND parts NOT LIKE '[{"kind":"tool_result"%'`

// ActiveSession returns the id of the slot's active conversation.
func (s *Store) ActiveSession(ctx context.Context, slot string) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT session_id FROM active_sessions WHERE slot = ?`, slot).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return slot, nil
	}
	return id, err
}

// SetActiveSession makes id the slot's active conversation.
func (s *Store) SetActiveSession(ctx context.Context, slot, id string) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO active_sessions(slot, session_id) VALUES (?, ?)
ON CONFLICT(slot) DO UPDATE SET session_id = excluded.session_id`, slot, id)
	return err
}

// ListConversations returns the slot's conversations, most recent first.
// Conversations with nothing in them are left out.
func (s *Store) ListConversations(ctx context.Context, slot string, limit int) ([]Conversation, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT s.id, s.title, s.parent_id, s.created_at, s.updated_at,
  (SELECT COUNT(*) FROM messages m WHERE m.session_id = s.id AND m.epoch = s.epoch AND m.`+notToolResult+`) AS prompts,
  COALESCE((SELECT m.parts FROM messages m WHERE m.session_id = s.id AND m.epoch = s.epoch AND m.`+notToolResult+`
            ORDER BY m.id DESC LIMIT 1), '')
FROM sessions s WHERE s.slot = ?
ORDER BY s.updated_at DESC, s.created_at DESC LIMIT ?`, slot, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Conversation
	for rows.Next() {
		var c Conversation
		var created, updated int64
		var last string
		if err := rows.Scan(&c.ID, &c.Title, &c.ParentID, &created, &updated, &c.Prompts, &last); err != nil {
			return nil, err
		}
		if c.Prompts == 0 {
			continue
		}
		c.Created, c.Updated = time.Unix(created, 0), time.Unix(updated, 0)
		var parts []llm.Part
		if json.Unmarshal([]byte(last), &parts) == nil {
			c.Preview = PromptText(llm.Message{Role: llm.RoleUser, Parts: parts})
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// PromptText is what the person wrote in a message, without attachment
// labels, inlined files or the context block the harness adds to each turn.
func PromptText(m llm.Message) string {
	for _, p := range m.Parts {
		if p.Kind == llm.PartText && p.Text != "" && !IsAttachmentLabel(p.Text) && !IsTurnContext(p.Text) {
			return p.Text
		}
	}
	return ""
}

// IsTurnContext reports whether a text part is the per-turn context block
// (time, channel) rather than something the person wrote.
func IsTurnContext(s string) bool { return strings.HasPrefix(s, "<turn_context>") }

// IsAttachmentLabel reports whether a text part describes an attachment
// (see the attach package) rather than being typed by the person.
func IsAttachmentLabel(s string) bool {
	return len(s) > 13 && (s[:13] == "[attachment: " || s[:12] == "[attachment ")
}

// SetTitle names a conversation.
func (s *Store) SetTitle(ctx context.Context, id, title string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET title = ? WHERE id = ?`, title, id)
	return err
}

// DeleteSession removes a conversation and its messages.
func (s *Store) DeleteSession(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []string{
		`DELETE FROM messages WHERE session_id = ?`,
		`DELETE FROM active_sessions WHERE session_id = ?`,
		`DELETE FROM sessions WHERE id = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Transcript returns everything said in a conversation (including what has
// been compacted out of the model's context), oldest first.
func (s *Store) Transcript(ctx context.Context, id string) ([]StoredMessage, error) {
	return s.queryMessages(ctx, `
SELECT m.id, m.role, m.parts, m.created_at FROM messages m JOIN sessions s ON s.id = m.session_id
WHERE m.session_id = ? AND m.epoch = s.epoch ORDER BY m.id`, id)
}

// ForkSession copies src into a new conversation, newID, in the same slot.
// With before > 0 only messages older than that message id are copied (the
// fork starts again from there); otherwise everything is.
func (s *Store) ForkSession(ctx context.Context, src *Session, newID, title string, before int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	limit := int64(1<<62 - 1)
	if before > 0 {
		limit = before - 1
	}
	// The summary covers the compacted messages. It still applies when every
	// compacted message is inside the fork; otherwise the fork starts
	// uncompacted and the harness compacts it again when needed.
	var lastCompacted sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(id) FROM messages WHERE session_id = ? AND epoch = ? AND compacted = 1`,
		src.ID, src.Epoch).Scan(&lastCompacted); err != nil {
		return err
	}
	summary, keepCompacted := src.Summary, true
	if lastCompacted.Valid && lastCompacted.Int64 > limit {
		summary, keepCompacted = "", false
	}

	t := now()
	if _, err := tx.ExecContext(ctx, `
INSERT INTO sessions(id, slot, title, parent_id, channel, chat_id, thread_id, user_id, model, summary, epoch, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?)`,
		newID, cmp.Or(src.Slot, src.ID), title, src.ID, src.Channel, src.ChatID, src.ThreadID, src.UserID, src.Model, summary, t, t); err != nil {
		return fmt.Errorf("fork: %w", err)
	}
	compacted := "compacted"
	if !keepCompacted {
		compacted = "0"
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO messages(session_id, epoch, role, parts, compacted, created_at)
SELECT ?, 0, role, parts, `+compacted+`, created_at FROM messages
WHERE session_id = ? AND epoch = ? AND id <= ? ORDER BY id`, newID, src.ID, src.Epoch, limit); err != nil {
		return err
	}
	// Copied messages were already learned from in the original.
	if _, err := tx.ExecContext(ctx, `
UPDATE sessions SET reflected_seq = COALESCE((SELECT MAX(id) FROM messages WHERE session_id = ?), 0) WHERE id = ?`, newID, newID); err != nil {
		return err
	}
	return tx.Commit()
}

// ReplaceTitle sets a title only if it is still old (so a title written in
// the background never overwrites a name the person chose).
func (s *Store) ReplaceTitle(ctx context.Context, id, old, title string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET title = ? WHERE id = ? AND title = ?`, title, id, old)
	return err
}
