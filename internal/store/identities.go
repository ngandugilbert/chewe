package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Identity statuses.
const (
	StatusOwner   = "owner"
	StatusAllowed = "allowed"
	StatusPending = "pending"
	StatusBlocked = "blocked"
)

// Identity is a channel user known to the assistant.
type Identity struct {
	Channel   string
	UserID    string
	Display   string
	Status    string
	Code      string
	CreatedAt time.Time
}

// GetIdentity returns nil when the user is unknown.
func (s *Store) GetIdentity(ctx context.Context, channel, userID string) (*Identity, error) {
	var id Identity
	var c int64
	err := s.db.QueryRowContext(ctx, `SELECT channel, user_id, display, status, code, created_at FROM identities WHERE channel = ? AND user_id = ?`,
		channel, userID).Scan(&id.Channel, &id.UserID, &id.Display, &id.Status, &id.Code, &c)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	id.CreatedAt = time.Unix(c, 0)
	return &id, nil
}

// SetIdentity upserts a user's status.
func (s *Store) SetIdentity(ctx context.Context, id Identity) error {
	t := now()
	_, err := s.db.ExecContext(ctx, `
INSERT INTO identities(channel, user_id, display, status, code, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(channel, user_id) DO UPDATE SET display = excluded.display, status = excluded.status, code = excluded.code, updated_at = excluded.updated_at`,
		id.Channel, id.UserID, id.Display, id.Status, id.Code, t, t)
	return err
}

// RequestPairing registers an unknown user as pending and returns their pairing code.
// Calling it again returns the existing code.
func (s *Store) RequestPairing(ctx context.Context, channel, userID, display string) (string, error) {
	existing, err := s.GetIdentity(ctx, channel, userID)
	if err != nil {
		return "", err
	}
	if existing != nil && existing.Status == StatusPending && existing.Code != "" {
		return existing.Code, nil
	}
	code := pairingCode()
	return code, s.SetIdentity(ctx, Identity{Channel: channel, UserID: userID, Display: display, Status: StatusPending, Code: code})
}

// ApprovePairing approves the pending identity holding code.
func (s *Store) ApprovePairing(ctx context.Context, code string) (*Identity, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	var id Identity
	err := s.db.QueryRowContext(ctx, `SELECT channel, user_id, display FROM identities WHERE status = ? AND code = ?`,
		StatusPending, code).Scan(&id.Channel, &id.UserID, &id.Display)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	id.Status = StatusAllowed
	return &id, s.SetIdentity(ctx, id)
}

// PendingIdentities lists users awaiting approval.
func (s *Store) PendingIdentities(ctx context.Context) ([]Identity, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT channel, user_id, display, code, created_at FROM identities WHERE status = ? ORDER BY created_at`, StatusPending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Identity
	for rows.Next() {
		var id Identity
		var c int64
		if err := rows.Scan(&id.Channel, &id.UserID, &id.Display, &id.Code, &c); err != nil {
			return nil, err
		}
		id.Status, id.CreatedAt = StatusPending, time.Unix(c, 0)
		out = append(out, id)
	}
	return out, rows.Err()
}

// pairingCode is 8 characters from an alphabet without look-alikes.
func pairingCode() string {
	const alphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}
