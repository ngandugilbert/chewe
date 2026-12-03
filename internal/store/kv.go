package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
	"time"
)

// GetValue reads a stored value ("" when unset).
func (s *Store) GetValue(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM kv WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// SetValue stores a value.
func (s *Store) SetValue(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO kv(key, value) VALUES (?, ?)
ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// GetTime reads a time stored with SetTime (zero when unset).
func (s *Store) GetTime(ctx context.Context, key string) (time.Time, error) {
	v, err := s.GetValue(ctx, key)
	if err != nil || v == "" {
		return time.Time{}, err
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return time.Time{}, nil
	}
	return time.Unix(n, 0), nil
}

// SetTime stores a time (to the second).
func (s *Store) SetTime(ctx context.Context, key string, t time.Time) error {
	return s.SetValue(ctx, key, strconv.FormatInt(t.Unix(), 10))
}
