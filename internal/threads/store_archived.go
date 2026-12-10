package threads

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"conduit/internal/ftsquery"
)

// Archived threads: paged list, search (recall), retention settings and the
// retention plan.

// Archived list limits.
const (
	DefaultArchivedLimit = 20
	MaxArchivedLimit     = 50
	MaxSearchResults     = 20
	MaxQueryRunes        = 200
)

// ArchivedCursor is where the next archived page starts: the archived_at
// and id of the last thread of the previous page (newest first).
type ArchivedCursor struct {
	ArchivedAt string
	ID         string
}

// Encode renders the cursor for the wire.
func (c ArchivedCursor) Encode() string {
	if c.ID == "" {
		return ""
	}
	return c.ArchivedAt + "|" + c.ID
}

// ParseArchivedCursor reads a cursor; "" is the first page.
func ParseArchivedCursor(s string) (ArchivedCursor, error) {
	if s == "" {
		return ArchivedCursor{}, nil
	}
	at, id, ok := strings.Cut(s, "|")
	if !ok || !ValidClientID(id) || parseTime(at).IsZero() {
		return ArchivedCursor{}, ErrInvalid
	}
	return ArchivedCursor{ArchivedAt: at, ID: id}, nil
}

// Archived returns one page of the principal's archived threads, newest
// archived first, and the cursor of the next page ("" at the end).
func (s *Store) Archived(ctx context.Context, principalID, cursor string, limit int) ([]Thread, string, error) {
	cur, err := ParseArchivedCursor(cursor)
	if err != nil {
		return nil, "", err
	}
	if limit <= 0 {
		limit = DefaultArchivedLimit
	}
	if limit > MaxArchivedLimit {
		limit = MaxArchivedLimit
	}
	where := `WHERE t.principal = ? AND t.archived_at IS NOT NULL `
	args := []any{principalID}
	if cur.ID != "" {
		where += `AND (t.archived_at < ? OR (t.archived_at = ? AND t.id < ?)) `
		args = append(args, cur.ArchivedAt, cur.ArchivedAt, cur.ID)
	}
	args = append(args, limit+1)
	list, err := queryThreads(ctx, s.db, where+`ORDER BY t.archived_at DESC, t.id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(list) > limit {
		list = list[:limit]
		last := list[len(list)-1]
		next = ArchivedCursor{ArchivedAt: formatTime(last.ArchivedAt), ID: last.ID}.Encode()
	}
	return list, next, nil
}

// SearchHit is one archived thread found by Search.
type SearchHit struct {
	Thread  Thread
	Snippet string // from the title or a matching message, at most SnippetRunes
	Message string // id of the matching message, "" for a title match
}

// Search finds the principal's archived threads by title and by message
// text. The principal filter is in every statement, before ranking and
// LIMIT. Message text goes through FTS (messages_fts) when it is there,
// else LIKE; FTS syntax in the query is matched as text. Snippets are
// bounded and never logged.
func (s *Store) Search(ctx context.Context, principalID, query string, limit int) ([]SearchHit, error) {
	query = strings.TrimSpace(query)
	if r := []rune(query); len(r) > MaxQueryRunes {
		query = string(r[:MaxQueryRunes])
	}
	if query == "" {
		return nil, ErrInvalid
	}
	if limit <= 0 || limit > MaxSearchResults {
		limit = MaxSearchResults
	}
	like := "%" + likeEscaper.Replace(query) + "%"
	seen := map[string]bool{}
	var hits []SearchHit
	titles, err := queryThreads(ctx, s.db, `WHERE t.principal = ? AND t.archived_at IS NOT NULL
		AND LOWER(t.title) LIKE LOWER(?) ESCAPE '\' ORDER BY t.archived_at DESC LIMIT ?`, principalID, like, limit)
	if err != nil {
		return nil, err
	}
	for _, t := range titles {
		seen[t.ID] = true
		hits = append(hits, SearchHit{Thread: t, Snippet: t.Title})
	}
	if len(hits) >= limit {
		return hits, nil
	}
	found, err := s.searchMessages(ctx, principalID, query, like, limit+len(hits))
	if err != nil {
		return nil, err
	}
	for _, f := range found {
		if len(hits) >= limit {
			break
		}
		if seen[f.threadID] {
			continue
		}
		t, err := s.Get(ctx, principalID, f.threadID)
		if err != nil {
			continue
		}
		seen[f.threadID] = true
		hits = append(hits, SearchHit{Thread: t, Snippet: Snippet(f.content, query), Message: f.msgID})
	}
	return hits, nil
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

type messageHit struct{ threadID, msgID, content string }

// searchMessages returns at most limit DISTINCT archived threads of the
// principal whose messages match, each with its best match (lowest FTS
// rank, or the newest message for LIKE). The grouping is in the SQL, so
// limit threads come back whenever that many match.
func (s *Store) searchMessages(ctx context.Context, principalID, query, like string, limit int) ([]messageHit, error) {
	const scope = ` JOIN threads t ON t.session_key = m.session_key
		WHERE t.principal = ? AND t.archived_at IS NOT NULL AND m.role IN ('user', 'assistant') `
	var rows *sql.Rows
	var err error
	if fq := ftsquery.Build(query); fq != "" {
		rows, err = s.db.QueryContext(ctx, `SELECT t.id, m.id, m.content, MIN(fts.rank) FROM messages_fts fts
			JOIN messages m ON fts.message_id = m.id`+scope+`AND messages_fts MATCH ?
			GROUP BY t.id ORDER BY MIN(fts.rank) LIMIT ?`, principalID, ftsquery.Column("content", fq), limit)
	}
	if rows == nil || err != nil {
		rows, err = s.db.QueryContext(ctx, `SELECT t.id, m.id, m.content, MAX(m.timestamp) FROM messages m`+scope+
			`AND LOWER(m.content) LIKE LOWER(?) ESCAPE '\' GROUP BY t.id ORDER BY MAX(m.timestamp) DESC LIMIT ?`, principalID, like, limit)
		if err != nil {
			return nil, err
		}
	}
	defer rows.Close()
	var out []messageHit
	for rows.Next() {
		var h messageHit
		var order any
		if err := rows.Scan(&h.threadID, &h.msgID, &h.content, &order); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// RetentionChoice returns the retention the principal chose (nil: none).
func (s *Store) RetentionChoice(ctx context.Context, principalID string) (*int, error) {
	var v sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT retention_days FROM threads_meta WHERE principal = ?`, principalID).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !v.Valid {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	d := int(v.Int64)
	return &d, nil
}

// SetRetentionChoice stores the principal's choice (the caller checked it
// with RetentionPolicy.Allowed) and forgets when each of the principal's
// threads was first seen due, so a new setting deletes nothing sooner
// than DueGrace later. It does not change the list revision: clients
// learn it from thread_settings.
func (s *Store) SetRetentionChoice(ctx context.Context, principalID string, days int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	if _, err := tx.ExecContext(ctx, `INSERT INTO threads_meta (principal, rev, retention_days, updated_at) VALUES (?, 0, ?, ?)
		ON CONFLICT(principal) DO UPDATE SET retention_days = excluded.retention_days, updated_at = excluded.updated_at`,
		principalID, days, formatTime(s.now())); err != nil {
		return err
	}
	if err := clearDue(ctx, tx, principalID, ""); err != nil {
		return err
	}
	return tx.Commit()
}

// Candidate is an archived thread past its retention.
type Candidate struct {
	Thread    Thread
	Days      int
	ExpiresAt time.Time
}

// RetentionPlan lists every archived, unkept thread past its principal's
// retention at now (days(principal, chosen) gives the effective value).
// It deletes nothing.
func (s *Store) RetentionPlan(ctx context.Context, now time.Time, days func(principalID string, chosen *int) int) ([]Candidate, error) {
	list, err := queryThreads(ctx, s.db, `WHERE t.archived_at IS NOT NULL AND t.archived_by = 'user' AND t.keep = 0 AND t.main = 0
		ORDER BY t.archived_at, t.principal, t.id`)
	if err != nil {
		return nil, err
	}
	cache := map[string]int{}
	var out []Candidate
	for _, t := range list {
		d, ok := cache[t.Principal]
		if !ok {
			chosen, err := s.RetentionChoice(ctx, t.Principal)
			if err != nil {
				return nil, err
			}
			d = days(t.Principal, chosen)
			cache[t.Principal] = d
		}
		if at, st := Expiry(t, d, now); st == StateWaiting {
			out = append(out, Candidate{Thread: t, Days: d, ExpiresAt: at})
		}
	}
	return out, nil
}

// Orphans returns the threads whose session no longer exists.
func (s *Store) Orphans(ctx context.Context) ([]Thread, error) {
	return queryThreads(ctx, s.db, `WHERE s.key IS NULL`)
}

// All returns every thread of every principal, or of one when principalID
// is set (the owner CLI), open first.
func (s *Store) All(ctx context.Context, principalID string) ([]Thread, error) {
	if principalID != "" {
		return queryThreads(ctx, s.db, `WHERE t.principal = ? ORDER BY t.archived_at IS NOT NULL, t.main DESC, t.position, t.archived_at DESC`, principalID)
	}
	return queryThreads(ctx, s.db, `ORDER BY t.principal, t.archived_at IS NOT NULL, t.main DESC, t.position, t.archived_at DESC`)
}
