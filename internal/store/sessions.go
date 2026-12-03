package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/chewe-ai/chewe/internal/llm"
)

// Session is one conversation thread on one channel.
type Session struct {
	ID           string
	Slot         string // the chat it belongs to (channel:chat[:thread]); one is active at a time
	Title        string
	ParentID     string // the conversation this was forked from
	Channel      string
	ChatID       string
	ThreadID     string
	UserID       string
	Model        string // per-session model override ("" = agent default)
	Summary      string // rolling summary of compacted history
	Epoch        int    // bumped by /new: older messages stay for audit but leave context
	ReflectedSeq int64  // last message id the learning loop has processed
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// StoredMessage is a transcript entry.
type StoredMessage struct {
	ID      int64
	Message llm.Message
	At      time.Time
}

// EnsureSession returns the session, creating it if needed.
func (s *Store) EnsureSession(ctx context.Context, sess Session) (*Session, error) {
	t := now()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO sessions(id, slot, title, parent_id, channel, chat_id, thread_id, user_id, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO NOTHING`,
		sess.ID, cmp.Or(sess.Slot, sess.ID), sess.Title, sess.ParentID, sess.Channel, sess.ChatID, sess.ThreadID, sess.UserID, t, t)
	if err != nil {
		return nil, err
	}
	return s.GetSession(ctx, sess.ID)
}

// GetSession loads a session by id.
func (s *Store) GetSession(ctx context.Context, id string) (*Session, error) {
	var out Session
	var c, u int64
	err := s.db.QueryRowContext(ctx, `
SELECT id, slot, title, parent_id, channel, chat_id, thread_id, user_id, model, summary, epoch, reflected_seq, created_at, updated_at
FROM sessions WHERE id = ?`, id).Scan(&out.ID, &out.Slot, &out.Title, &out.ParentID, &out.Channel, &out.ChatID, &out.ThreadID, &out.UserID,
		&out.Model, &out.Summary, &out.Epoch, &out.ReflectedSeq, &c, &u)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out.CreatedAt, out.UpdatedAt = time.Unix(c, 0), time.Unix(u, 0)
	return &out, nil
}

// SetSessionModel sets the per-session model override.
func (s *Store) SetSessionModel(ctx context.Context, id, model string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET model = ?, updated_at = ? WHERE id = ?`, model, now(), id)
	return err
}

// ResetSession starts a fresh context window: bumps the epoch and clears the summary.
func (s *Store) ResetSession(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET epoch = epoch + 1, summary = '', updated_at = ? WHERE id = ?`, now(), id)
	return err
}

// AppendMessage persists one message in the session's current epoch.
func (s *Store) AppendMessage(ctx context.Context, sessionID string, m llm.Message) (int64, error) {
	raw, err := json.Marshal(m.Parts)
	if err != nil {
		return 0, err
	}
	t := now()
	res, err := s.db.ExecContext(ctx, `
INSERT INTO messages(session_id, epoch, role, parts, created_at)
SELECT ?, epoch, ?, ?, ? FROM sessions WHERE id = ?`, sessionID, string(m.Role), string(raw), t, sessionID)
	if err != nil {
		return 0, err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, t, sessionID); err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// History returns the live (non-compacted) messages of the current epoch, oldest first.
func (s *Store) History(ctx context.Context, sessionID string) ([]StoredMessage, error) {
	return s.queryMessages(ctx, `
SELECT m.id, m.role, m.parts, m.created_at FROM messages m JOIN sessions s ON s.id = m.session_id
WHERE m.session_id = ? AND m.epoch = s.epoch AND m.compacted = 0 ORDER BY m.id`, sessionID)
}

// MessagesSince returns all messages (any epoch, compacted or not) with id > after.
func (s *Store) MessagesSince(ctx context.Context, sessionID string, after int64) ([]StoredMessage, error) {
	return s.queryMessages(ctx, `
SELECT id, role, parts, created_at FROM messages WHERE session_id = ? AND id > ? ORDER BY id`, sessionID, after)
}

func (s *Store) queryMessages(ctx context.Context, q string, args ...any) ([]StoredMessage, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoredMessage
	for rows.Next() {
		var (
			sm    StoredMessage
			role  string
			parts string
			at    int64
		)
		if err := rows.Scan(&sm.ID, &role, &parts, &at); err != nil {
			return nil, err
		}
		sm.Message.Role = llm.Role(role)
		if err := json.Unmarshal([]byte(parts), &sm.Message.Parts); err != nil {
			return nil, err
		}
		sm.At = time.Unix(at, 0)
		out = append(out, sm)
	}
	return out, rows.Err()
}

// Compact marks messages up to and including uptoID as compacted and stores the new summary.
func (s *Store) Compact(ctx context.Context, sessionID string, uptoID int64, summary string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET compacted = 1 WHERE session_id = ? AND id <= ?`, sessionID, uptoID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET summary = ?, updated_at = ? WHERE id = ?`, summary, now(), sessionID); err != nil {
		return err
	}
	return tx.Commit()
}

// SetReflected records the last message id processed by the learning loop.
func (s *Store) SetReflected(ctx context.Context, sessionID string, upto int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET reflected_seq = ? WHERE id = ?`, upto, sessionID)
	return err
}

// SessionsToReflect lists sessions idle for at least idle with unreflected messages.
func (s *Store) SessionsToReflect(ctx context.Context, idle time.Duration) ([]Session, error) {
	cutoff := time.Now().Add(-idle).Unix()
	rows, err := s.db.QueryContext(ctx, `
SELECT s.id, s.reflected_seq FROM sessions s
WHERE s.updated_at <= ? AND EXISTS (SELECT 1 FROM messages m WHERE m.session_id = s.id AND m.id > s.reflected_seq)
ORDER BY s.updated_at LIMIT 20`, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Session
	for rows.Next() {
		var sess Session
		if err := rows.Scan(&sess.ID, &sess.ReflectedSeq); err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

// RecordUsage stores token usage for one model call.
func (s *Store) RecordUsage(ctx context.Context, sessionID string, resp *llm.Response) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO usage(session_id, provider, model, input_tokens, output_tokens, cache_read_tokens, cache_write_tokens, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, sessionID, resp.Provider, resp.Model, resp.Usage.InputTokens, resp.Usage.OutputTokens,
		resp.Usage.CacheReadTokens, resp.Usage.CacheWriteTokens, now())
	return err
}

// UsageSince sums usage since t (all sessions when sessionID is empty).
func (s *Store) UsageSince(ctx context.Context, sessionID string, t time.Time) (llm.Usage, error) {
	var u llm.Usage
	q := `SELECT COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0), COALESCE(SUM(cache_read_tokens),0), COALESCE(SUM(cache_write_tokens),0) FROM usage WHERE created_at >= ?`
	args := []any{t.Unix()}
	if sessionID != "" {
		q += ` AND session_id = ?`
		args = append(args, sessionID)
	}
	err := s.db.QueryRowContext(ctx, q, args...).Scan(&u.InputTokens, &u.OutputTokens, &u.CacheReadTokens, &u.CacheWriteTokens)
	return u, err
}

// ClearSessionModels drops per-session model overrides on a channel, so its
// conversations follow the default model.
func (s *Store) ClearSessionModels(ctx context.Context, channel string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET model = '' WHERE channel = ? AND model != ''`, channel)
	return err
}
