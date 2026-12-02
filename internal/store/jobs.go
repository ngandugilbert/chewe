package store

import (
	"context"
	"time"
)

// Job is a scheduled prompt the agent runs on its own (reminders, routines).
type Job struct {
	ID       int64
	Name     string
	Schedule string
	Prompt   string
	Channel  string
	ChatID   string
	ThreadID string
	NextRun  time.Time
	LastRun  time.Time
	Enabled  bool
}

// AddJob stores a job.
func (s *Store) AddJob(ctx context.Context, j Job) (int64, error) {
	res, err := s.db.ExecContext(ctx, `
INSERT INTO jobs(name, schedule, prompt, channel, chat_id, thread_id, next_run, enabled, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?)`,
		j.Name, j.Schedule, j.Prompt, j.Channel, j.ChatID, j.ThreadID, j.NextRun.Unix(), now())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// DueJobs returns enabled jobs whose next run is at or before t.
func (s *Store) DueJobs(ctx context.Context, t time.Time) ([]Job, error) {
	return s.queryJobs(ctx, jobColumns+` WHERE enabled = 1 AND next_run <= ? ORDER BY next_run`, t.Unix())
}

// ListJobs returns enabled jobs.
func (s *Store) ListJobs(ctx context.Context) ([]Job, error) {
	return s.queryJobs(ctx, jobColumns+` WHERE enabled = 1 ORDER BY next_run`)
}

const jobColumns = `SELECT id, name, schedule, prompt, channel, chat_id, thread_id, next_run, last_run, enabled FROM jobs`

// queryJobs runs a constant query (callers pass literals, never user input).
func (s *Store) queryJobs(ctx context.Context, query string, args ...any) ([]Job, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		var j Job
		var next, last int64
		if err := rows.Scan(&j.ID, &j.Name, &j.Schedule, &j.Prompt, &j.Channel, &j.ChatID, &j.ThreadID, &next, &last, &j.Enabled); err != nil {
			return nil, err
		}
		j.NextRun, j.LastRun = time.Unix(next, 0), time.Unix(last, 0)
		out = append(out, j)
	}
	return out, rows.Err()
}

// MarkJobRun records a run and schedules the next one (zero next disables the job).
func (s *Store) MarkJobRun(ctx context.Context, id int64, ran, next time.Time) error {
	enabled := 1
	if next.IsZero() {
		enabled = 0
	}
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET last_run = ?, next_run = ?, enabled = ? WHERE id = ?`, ran.Unix(), next.Unix(), enabled, id)
	return err
}

// DisableJob cancels a job.
func (s *Store) DisableJob(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET enabled = 0 WHERE id = ?`, id)
	return err
}

// Feedback is a reaction or correction signal from the owner.
type Feedback struct {
	ID        int64
	SessionID string
	Signal    int
	Note      string
	Excerpt   string
}

// AddFeedback stores a feedback signal.
func (s *Store) AddFeedback(ctx context.Context, f Feedback) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO feedback(session_id, signal, note, excerpt, created_at) VALUES (?, ?, ?, ?, ?)`,
		f.SessionID, f.Signal, f.Note, f.Excerpt, now())
	return err
}

// UnprocessedFeedback returns feedback the learning loop has not consumed.
func (s *Store) UnprocessedFeedback(ctx context.Context, limit int) ([]Feedback, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, session_id, signal, note, excerpt FROM feedback WHERE processed = 0 ORDER BY id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Feedback
	for rows.Next() {
		var f Feedback
		if err := rows.Scan(&f.ID, &f.SessionID, &f.Signal, &f.Note, &f.Excerpt); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// MarkFeedbackProcessed flags feedback as consumed.
func (s *Store) MarkFeedbackProcessed(ctx context.Context, ids []int64) error {
	for _, id := range ids {
		if _, err := s.db.ExecContext(ctx, `UPDATE feedback SET processed = 1 WHERE id = ?`, id); err != nil {
			return err
		}
	}
	return nil
}
