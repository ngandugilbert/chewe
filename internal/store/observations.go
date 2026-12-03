package store

import (
	"context"
	"errors"
	"time"
)

// Observation kinds.
const (
	ObsKindObservation = "observation" // notes the observer wrote about a span of messages
	ObsKindReflection  = "reflection"  // the reflector's condensed rewrite of earlier notes
)

// Observation states.
const (
	ObsBuffered   = 0 // written ahead of time; its messages are still in context
	ObsActive     = 1 // stands in for its messages, which have left the context
	ObsSuperseded = 2 // folded into a later reflection; kept for audit
)

// Observation is one block of a conversation's observational memory: dated
// notes standing in for the messages FirstMsgID..LastMsgID.
type Observation struct {
	ID          int64
	SessionID   string
	Kind        string
	Content     string
	CurrentTask string // what was in progress when the notes were written
	FirstMsgID  int64
	LastMsgID   int64
	Tokens      int
	Status      int
	CreatedAt   time.Time
}

// AddObservation stores an observation in the epoch of the messages it
// covers, so notes finished after /new never leak into the new context.
func (s *Store) AddObservation(ctx context.Context, o Observation) (int64, error) {
	if o.Kind == "" {
		o.Kind = ObsKindObservation
	}
	res, err := s.db.ExecContext(ctx, `
INSERT INTO observations(session_id, epoch, kind, content, current_task, first_msg_id, last_msg_id, tokens, status, created_at)
SELECT ?, COALESCE((SELECT epoch FROM messages WHERE id = ? AND session_id = ?), epoch), ?, ?, ?, ?, ?, ?, ?, ? FROM sessions WHERE id = ?`,
		o.SessionID, o.LastMsgID, o.SessionID, o.Kind, o.Content, o.CurrentTask, o.FirstMsgID, o.LastMsgID, o.Tokens, o.Status, now(), o.SessionID)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// Observations returns the session's observations in one state (current
// epoch), oldest first.
func (s *Store) Observations(ctx context.Context, sessionID string, status int) ([]Observation, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT o.id, o.session_id, o.kind, o.content, o.current_task, o.first_msg_id, o.last_msg_id, o.tokens, o.status, o.created_at
FROM observations o JOIN sessions s ON s.id = o.session_id
WHERE o.session_id = ? AND o.epoch = s.epoch AND o.status = ? ORDER BY o.last_msg_id, o.id`, sessionID, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Observation
	for rows.Next() {
		var o Observation
		var at int64
		if err := rows.Scan(&o.ID, &o.SessionID, &o.Kind, &o.Content, &o.CurrentTask, &o.FirstMsgID, &o.LastMsgID, &o.Tokens, &o.Status, &at); err != nil {
			return nil, err
		}
		o.CreatedAt = time.Unix(at, 0)
		out = append(out, o)
	}
	return out, rows.Err()
}

// CurrentTask is the task recorded by the newest active observation ("" if none).
func (s *Store) CurrentTask(ctx context.Context, sessionID string) (string, error) {
	var task string
	err := s.db.QueryRowContext(ctx, `
SELECT o.current_task FROM observations o JOIN sessions s ON s.id = o.session_id
WHERE o.session_id = ? AND o.epoch = s.epoch AND o.status = 1 AND o.current_task != ''
ORDER BY o.id DESC LIMIT 1`, sessionID).Scan(&task)
	if err != nil {
		return "", nil //nolint:nilerr // no task yet is not an error
	}
	return task, nil
}

// ActivateObservations makes the given buffered observations active and
// takes their messages (every message up to uptoMsgID) out of the context.
// Buffered observations that end at or before uptoMsgID but were not
// activated are covered by the activated ones and are deleted.
func (s *Store) ActivateObservations(ctx context.Context, sessionID string, ids []int64, uptoMsgID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE observations SET status = 1 WHERE id = ? AND session_id = ? AND status = 0`, id, sessionID); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM observations WHERE session_id = ? AND status = 0 AND last_msg_id <= ?`, sessionID, uptoMsgID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE messages SET compacted = 1 WHERE session_id = ? AND id <= ?
AND epoch = (SELECT epoch FROM sessions WHERE id = ?)`, sessionID, uptoMsgID, sessionID); err != nil {
		return err
	}
	return tx.Commit()
}

// ErrObservationsChanged means the observations a reflection was built from
// changed while it was being written; the reflection is discarded.
var ErrObservationsChanged = errors.New("observations changed during reflection")

// Reflect replaces the given active observations with one reflection, in
// their epoch.
func (s *Store) Reflect(ctx context.Context, sessionID string, covered []int64, r Observation) (int64, error) {
	if len(covered) == 0 {
		return 0, errors.New("nothing to reflect")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var epoch int
	if err := tx.QueryRowContext(ctx, `SELECT epoch FROM observations WHERE id = ? AND session_id = ?`, covered[0], sessionID).Scan(&epoch); err != nil {
		return 0, err
	}
	for _, id := range covered {
		res, err := tx.ExecContext(ctx, `UPDATE observations SET status = 2 WHERE id = ? AND session_id = ? AND status = 1`, id, sessionID)
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return 0, ErrObservationsChanged
		}
	}
	res, err := tx.ExecContext(ctx, `
INSERT INTO observations(session_id, epoch, kind, content, current_task, first_msg_id, last_msg_id, tokens, status, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, ?)`,
		sessionID, epoch, ObsKindReflection, r.Content, r.CurrentTask, r.FirstMsgID, r.LastMsgID, r.Tokens, now())
	if err != nil {
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}
