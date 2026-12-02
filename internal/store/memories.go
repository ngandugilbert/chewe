package store

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Memory kinds. Kinds shape how a memory is used in the prompt.
const (
	KindFact       = "fact"       // something true about the owner or their world
	KindPreference = "preference" // how the owner likes things done
	KindLesson     = "lesson"     // guidance learned from feedback or mistakes
	KindNote       = "note"       // anything else worth keeping
)

// Memory is one long-term memory.
type Memory struct {
	ID         int64
	Kind       string
	Content    string
	Source     string
	Confidence float64
	Uses       int
	CreatedAt  time.Time
	UpdatedAt  time.Time
	Score      float64 // search relevance, set by SearchMemories
}

// AddMemory stores a memory and returns its id.
func (s *Store) AddMemory(ctx context.Context, m Memory) (int64, error) {
	if m.Kind == "" {
		m.Kind = KindNote
	}
	if m.Confidence == 0 {
		m.Confidence = 0.7
	}
	t := now()
	res, err := s.db.ExecContext(ctx, `
INSERT INTO memories(kind, content, source, confidence, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?)`,
		m.Kind, strings.TrimSpace(m.Content), m.Source, m.Confidence, t, t)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateMemory replaces a memory's content (used when a fact is superseded).
func (s *Store) UpdateMemory(ctx context.Context, id int64, content string, confidence float64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE memories SET content = ?, confidence = ?, updated_at = ? WHERE id = ?`,
		strings.TrimSpace(content), confidence, now(), id)
	return err
}

// ArchiveMemory hides a memory from recall without destroying it.
func (s *Store) ArchiveMemory(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `UPDATE memories SET archived = 1, updated_at = ? WHERE id = ?`, now(), id)
	return err
}

// TouchMemories records that memories were used in a prompt (reinforcement).
func (s *Store) TouchMemories(ctx context.Context, ids []int64) error {
	t := now()
	for _, id := range ids {
		if _, err := s.db.ExecContext(ctx, `UPDATE memories SET uses = uses + 1, last_used_at = ? WHERE id = ?`, t, id); err != nil {
			return err
		}
	}
	return nil
}

// ListMemories returns active memories of a kind ("" = all), most confident and recent first.
func (s *Store) ListMemories(ctx context.Context, kind string, limit int) ([]Memory, error) {
	q := `SELECT id, kind, content, source, confidence, uses, created_at, updated_at FROM memories WHERE archived = 0`
	var args []any
	if kind != "" {
		q += ` AND kind = ?`
		args = append(args, kind)
	}
	q += ` ORDER BY confidence DESC, updated_at DESC LIMIT ?`
	args = append(args, limit)
	return s.scanMemories(ctx, q, args...)
}

// SearchMemories runs full-text search and re-ranks by relevance, confidence,
// reinforcement and recency. Returns at most limit results.
func (s *Store) SearchMemories(ctx context.Context, query string, limit int) ([]Memory, error) {
	match := ftsQuery(query)
	if match == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT m.id, m.kind, m.content, m.source, m.confidence, m.uses, m.created_at, m.updated_at, bm25(memories_fts) AS rank
FROM memories_fts JOIN memories m ON m.id = memories_fts.rowid
WHERE memories_fts MATCH ? AND m.archived = 0
ORDER BY rank LIMIT ?`, match, limit*4)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Memory
	nowT := time.Now()
	for rows.Next() {
		var (
			m    Memory
			c, u int64
			rank float64
		)
		if err := rows.Scan(&m.ID, &m.Kind, &m.Content, &m.Source, &m.Confidence, &m.Uses, &c, &u, &rank); err != nil {
			return nil, err
		}
		m.CreatedAt, m.UpdatedAt = time.Unix(c, 0), time.Unix(u, 0)
		// bm25 is lower-is-better and negative; flip it.
		relevance := -rank
		ageDays := nowT.Sub(m.UpdatedAt).Hours() / 24
		recency := math.Exp(-ageDays / 90)
		reinforcement := math.Log1p(float64(m.Uses)) * 0.1
		m.Score = relevance*(0.6+0.4*m.Confidence) + 0.3*recency + reinforcement
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sortByScore(out)
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (s *Store) scanMemories(ctx context.Context, q string, args ...any) ([]Memory, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Memory
	for rows.Next() {
		var m Memory
		var c, u int64
		if err := rows.Scan(&m.ID, &m.Kind, &m.Content, &m.Source, &m.Confidence, &m.Uses, &c, &u); err != nil {
			return nil, err
		}
		m.CreatedAt, m.UpdatedAt = time.Unix(c, 0), time.Unix(u, 0)
		out = append(out, m)
	}
	return out, rows.Err()
}

func sortByScore(ms []Memory) {
	slices.SortStableFunc(ms, func(a, b Memory) int { return cmp.Compare(b.Score, a.Score) })
}

var stopwords = map[string]bool{
	"the": true, "a": true, "an": true, "and": true, "or": true, "to": true, "of": true, "in": true,
	"is": true, "it": true, "for": true, "on": true, "my": true, "me": true, "i": true, "you": true,
	"what": true, "how": true, "do": true, "can": true, "be": true, "this": true, "that": true,
	"with": true, "are": true, "was": true, "please": true, "your": true, "at": true,
}

// ftsQuery turns free text into a safe FTS5 OR-query of quoted terms.
func ftsQuery(text string) string {
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	seen := map[string]bool{}
	var terms []string
	for _, w := range words {
		if len(w) < 2 || stopwords[w] || seen[w] {
			continue
		}
		seen[w] = true
		terms = append(terms, `"`+w+`"`)
		if len(terms) == 16 {
			break
		}
	}
	return strings.Join(terms, " OR ")
}
