// Package store is the durable state of the assistant: sessions and their
// transcripts, long-term memories, identities (who may talk to the agent),
// scheduled jobs, feedback and usage. It is a single SQLite file in WAL mode.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

// Store wraps the database.
type Store struct {
	db *sql.DB
}

// Open opens (and migrates) the database at path.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	dsn := "file:" + filepath.ToSlash(path) +
		"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// One connection serialises writes and avoids SQLITE_BUSY between goroutines.
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// DB exposes the handle for packages that own their own tables.
func (s *Store) DB() *sql.DB { return s.db }

var migrations = []string{
	// 1: core schema
	`
CREATE TABLE sessions (
  id          TEXT PRIMARY KEY,
  channel     TEXT NOT NULL,
  chat_id     TEXT NOT NULL,
  thread_id   TEXT NOT NULL DEFAULT '',
  user_id     TEXT NOT NULL DEFAULT '',
  model       TEXT NOT NULL DEFAULT '',
  summary     TEXT NOT NULL DEFAULT '',
  epoch       INTEGER NOT NULL DEFAULT 0,
  reflected_seq INTEGER NOT NULL DEFAULT 0,
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL
);

CREATE TABLE messages (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id  TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  epoch       INTEGER NOT NULL DEFAULT 0,
  role        TEXT NOT NULL,
  parts       TEXT NOT NULL,
  compacted   INTEGER NOT NULL DEFAULT 0,
  created_at  INTEGER NOT NULL
);
CREATE INDEX messages_session ON messages(session_id, epoch, id);

CREATE TABLE memories (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  kind        TEXT NOT NULL,
  content     TEXT NOT NULL,
  source      TEXT NOT NULL DEFAULT '',
  confidence  REAL NOT NULL DEFAULT 0.7,
  uses        INTEGER NOT NULL DEFAULT 0,
  archived    INTEGER NOT NULL DEFAULT 0,
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL,
  last_used_at INTEGER NOT NULL DEFAULT 0
);
CREATE VIRTUAL TABLE memories_fts USING fts5(content, kind, content='memories', content_rowid='id', tokenize='porter unicode61');
CREATE TRIGGER memories_ai AFTER INSERT ON memories BEGIN
  INSERT INTO memories_fts(rowid, content, kind) VALUES (new.id, new.content, new.kind);
END;
CREATE TRIGGER memories_ad AFTER DELETE ON memories BEGIN
  INSERT INTO memories_fts(memories_fts, rowid, content, kind) VALUES ('delete', old.id, old.content, old.kind);
END;
CREATE TRIGGER memories_au AFTER UPDATE OF content, kind ON memories BEGIN
  INSERT INTO memories_fts(memories_fts, rowid, content, kind) VALUES ('delete', old.id, old.content, old.kind);
  INSERT INTO memories_fts(rowid, content, kind) VALUES (new.id, new.content, new.kind);
END;

CREATE TABLE identities (
  channel     TEXT NOT NULL,
  user_id     TEXT NOT NULL,
  display     TEXT NOT NULL DEFAULT '',
  status      TEXT NOT NULL,           -- owner | allowed | pending | blocked
  code        TEXT NOT NULL DEFAULT '',
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL,
  PRIMARY KEY (channel, user_id)
);

CREATE TABLE jobs (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  name        TEXT NOT NULL DEFAULT '',
  schedule    TEXT NOT NULL,           -- "at <rfc3339>" | "every <dur>" | "daily HH:MM"
  prompt      TEXT NOT NULL,
  channel     TEXT NOT NULL,
  chat_id     TEXT NOT NULL,
  thread_id   TEXT NOT NULL DEFAULT '',
  next_run    INTEGER NOT NULL,
  last_run    INTEGER NOT NULL DEFAULT 0,
  enabled     INTEGER NOT NULL DEFAULT 1,
  created_at  INTEGER NOT NULL
);
CREATE INDEX jobs_due ON jobs(enabled, next_run);

CREATE TABLE feedback (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id  TEXT NOT NULL,
  signal      INTEGER NOT NULL,        -- +1 / -1
  note        TEXT NOT NULL DEFAULT '',
  excerpt     TEXT NOT NULL DEFAULT '',
  processed   INTEGER NOT NULL DEFAULT 0,
  created_at  INTEGER NOT NULL
);

CREATE TABLE usage (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id  TEXT NOT NULL,
  provider    TEXT NOT NULL,
  model       TEXT NOT NULL,
  input_tokens INTEGER NOT NULL,
  output_tokens INTEGER NOT NULL,
  cache_read_tokens INTEGER NOT NULL,
  cache_write_tokens INTEGER NOT NULL,
  created_at  INTEGER NOT NULL
);
`,
	// 2: several conversations per chat, with titles and forks
	`
ALTER TABLE sessions ADD COLUMN slot TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN title TEXT NOT NULL DEFAULT '';
ALTER TABLE sessions ADD COLUMN parent_id TEXT NOT NULL DEFAULT '';
UPDATE sessions SET slot = id;
CREATE INDEX sessions_slot ON sessions(slot, updated_at);
CREATE TABLE active_sessions (
  slot       TEXT PRIMARY KEY,
  session_id TEXT NOT NULL
);
`,
	// 3: small pieces of state (e.g. when knowledge was last consolidated)
	`
CREATE TABLE kv (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
`,
	// 4: observational memory replaces the single rolling summary. Existing
	// summaries become the first reflection of their conversation.
	`
CREATE TABLE observations (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  session_id   TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
  epoch        INTEGER NOT NULL DEFAULT 0,
  kind         TEXT NOT NULL,            -- observation | reflection
  content      TEXT NOT NULL,
  current_task TEXT NOT NULL DEFAULT '',
  first_msg_id INTEGER NOT NULL DEFAULT 0,
  last_msg_id  INTEGER NOT NULL DEFAULT 0,
  tokens       INTEGER NOT NULL DEFAULT 0,
  status       INTEGER NOT NULL DEFAULT 0, -- 0 buffered | 1 active | 2 superseded
  created_at   INTEGER NOT NULL
);
CREATE INDEX observations_session ON observations(session_id, epoch, status, last_msg_id);
INSERT INTO observations(session_id, epoch, kind, content, first_msg_id, last_msg_id, tokens, status, created_at)
SELECT s.id, s.epoch, 'reflection', s.summary,
  COALESCE((SELECT MIN(m.id) FROM messages m WHERE m.session_id = s.id AND m.epoch = s.epoch AND m.compacted = 1), 0),
  COALESCE((SELECT MAX(m.id) FROM messages m WHERE m.session_id = s.id AND m.epoch = s.epoch AND m.compacted = 1), 0),
  length(s.summary) / 4, 1, s.updated_at
FROM sessions s WHERE s.summary != '';
UPDATE sessions SET summary = '';
`,
}

func (s *Store) migrate(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	for i := version; i < len(migrations); i++ {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", i+1)); err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func now() int64 { return time.Now().Unix() }
