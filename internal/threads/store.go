package threads

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// StoredTimeLayout is the gateway DB's canonical timestamp text layout
// (database.StoredTimeLayout; storetest pins that they are equal). It is
// copied because internal/database registers the SQLite driver.
const StoredTimeLayout = "2006-01-02 15:04:05.000000000"

func formatTime(t time.Time) string { return t.UTC().Format(StoredTimeLayout) }

func parseTime(v string) time.Time {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}
	}
	for _, layout := range []string{StoredTimeLayout, time.RFC3339Nano, "2006-01-02 15:04:05"} {
		if t, err := time.ParseInLocation(layout, v, time.UTC); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// Store is the thread registry over the gateway DB. Every change runs in
// one transaction that also bumps the principal's revision; the caller
// serializes changes with delivery so revisions reach clients in order.
type Store struct {
	db  *sql.DB
	now func() time.Time

	drainMu sync.Mutex // one DrainOutbox at a time (outbox.go)
}

// NewStore returns a store over db (the gateway DB, migrated).
func NewStore(db *sql.DB) *Store {
	return &Store{db: db, now: time.Now}
}

// SetClock replaces the clock (tests).
func (s *Store) SetClock(now func() time.Time) { s.now = now }

// threadCols selects a thread with what the client list shows of its
// session: message count and last activity (the session's updated_at,
// which moves with every message and turn) from the session row, and the
// id of its last inserted user or assistant message (lastMessageSub). One
// statement reads the epoch, the count and that id, so the three describe
// the same moment. It is used with "FROM threads t LEFT JOIN sessions s".
const threadCols = `t.id, t.principal, t.session_key, t.home_session_key, t.main, t.title, t.title_auto,
	t.position, COALESCE(t.archived_at, ''), t.keep, t.stop_on_disconnect, t.grace_seconds, t.epoch,
	t.created_at, t.updated_at, s.key IS NULL, COALESCE(s.message_count, 0), COALESCE(s.updated_at, ''),
	COALESCE(t.archived_by, ''), COALESCE((` + lastMessageSub + `), '')`

// lastMessageSub is the id of the last inserted user or assistant message
// of the thread's session: the same row lastInserted (page.go) names as a
// newest page's after cursor. It is not kept on the session row, because
// then every writer that deletes messages (compaction, reset, retention
// trims, purges) would have to maintain it; read here it cannot drift.
// The cost per thread is one seek to the end of the session's entries in
// idx_messages_session_key (they end in the rowid), then a step back over
// any tool or system rows written after the last user or assistant one.
// That step is one index entry per such row, so it is short for a session
// that ends in a reply and as long as the tail for one that ends in many
// tool or system rows; it never sorts and never reads the session from its
// start (storetest pins the plan).
const lastMessageSub = `SELECT lm.id FROM messages lm INDEXED BY idx_messages_session_key
	WHERE lm.session_key = t.session_key AND lm.role IN ('user', 'assistant')
	ORDER BY lm.rowid DESC LIMIT 1`

// ListQueries returns the statements that read threads with their
// session's count and last message, with sample arguments, for plan
// checks.
func ListQueries() map[string][]any {
	return map[string][]any{
		`SELECT ` + threadCols + threadFrom + openWhere:                            {"p"},
		`SELECT ` + threadCols + threadFrom + `WHERE t.principal = ? AND t.id = ?`: {"p", "t-1"},
		`SELECT ` + threadCols + threadFrom + `WHERE t.session_key = ?`:            {"k"},
	}
}

// openWhere selects a principal's open threads in list order.
const openWhere = `WHERE t.principal = ? AND t.archived_at IS NULL
	ORDER BY t.main DESC, t.position, t.created_at, t.id`

const threadFrom = ` FROM threads t LEFT JOIN sessions s ON s.key = t.session_key `

type scanner interface{ Scan(...any) error }

func scanThread(r scanner) (Thread, error) {
	var t Thread
	var archived, created, updated, last string
	var main, auto, keep, stop, gone int
	if err := r.Scan(&t.ID, &t.Principal, &t.SessionKey, &t.HomeSessionKey, &main, &t.Title, &auto,
		&t.Position, &archived, &keep, &stop, &t.GraceSeconds, &t.Epoch, &created, &updated, &gone,
		&t.MessageCount, &last, &t.ArchivedBy, &t.LastMessageID); err != nil {
		return t, err
	}
	t.Main, t.TitleAuto, t.Keep, t.StopOnDisconnect, t.SessionGone = main != 0, auto != 0, keep != 0, stop != 0, gone != 0
	t.ArchivedAt, t.CreatedAt, t.UpdatedAt, t.LastActivityAt = parseTime(archived), parseTime(created), parseTime(updated), parseTime(last)
	return t, nil
}

type querier interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
}

func queryThreads(ctx context.Context, q querier, where string, args ...any) ([]Thread, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+threadCols+threadFrom+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Thread
	for rows.Next() {
		t, err := scanThread(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func getThread(ctx context.Context, q querier, principalID, id string) (Thread, error) {
	t, err := scanThread(q.QueryRowContext(ctx, `SELECT `+threadCols+threadFrom+`WHERE t.principal = ? AND t.id = ?`, principalID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

// Any reports whether any thread row exists (the gateway's lazy switch).
func (s *Store) Any(ctx context.Context) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM threads)`).Scan(&n)
	return n != 0, err
}

// Rev returns the principal's revision (0 before any change).
func (s *Store) Rev(ctx context.Context, principalID string) (int64, error) {
	var rev int64
	err := s.db.QueryRowContext(ctx, `SELECT rev FROM threads_meta WHERE principal = ?`, principalID).Scan(&rev)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return rev, err
}

func bumpRev(ctx context.Context, tx *sql.Tx, principalID string, now time.Time) (int64, error) {
	if _, err := tx.ExecContext(ctx, `INSERT INTO threads_meta (principal, rev, updated_at) VALUES (?, 1, ?)
		ON CONFLICT(principal) DO UPDATE SET rev = rev + 1, updated_at = excluded.updated_at`,
		principalID, formatTime(now)); err != nil {
		return 0, fmt.Errorf("bump thread revision: %w", err)
	}
	var rev int64
	err := tx.QueryRowContext(ctx, `SELECT rev FROM threads_meta WHERE principal = ?`, principalID).Scan(&rev)
	return rev, err
}

// Open returns the principal's open threads in list order (Main first) and
// the revision they are at.
func (s *Store) Open(ctx context.Context, principalID string) ([]Thread, int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback() //nolint:errcheck // nothing is written
	list, err := queryThreads(ctx, tx, openWhere, principalID)
	if err != nil {
		return nil, 0, err
	}
	var rev int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT rev FROM threads_meta WHERE principal = ?), 0)`, principalID).Scan(&rev); err != nil {
		return nil, 0, err
	}
	return list, rev, nil
}

// Get returns one thread of the principal. Another principal's id is
// ErrNotFound, like an unknown one.
func (s *Store) Get(ctx context.Context, principalID, id string) (Thread, error) {
	return getThread(ctx, s.db, principalID, id)
}

// BySession returns the thread mapped to a session, of any principal.
func (s *Store) BySession(ctx context.Context, sessionKey string) (Thread, error) {
	t, err := scanThread(s.db.QueryRowContext(ctx, `SELECT `+threadCols+threadFrom+`WHERE t.session_key = ?`, sessionKey))
	if errors.Is(err, sql.ErrNoRows) {
		return t, ErrNotFound
	}
	return t, err
}

// WithPolicy returns every thread with stop-on-disconnect on (restored into
// memory at start).
func (s *Store) WithPolicy(ctx context.Context) ([]Thread, error) {
	return queryThreads(ctx, s.db, `WHERE t.stop_on_disconnect = 1`)
}

// Mains returns every principal's Main thread.
func (s *Store) Mains(ctx context.Context) ([]Thread, error) {
	return queryThreads(ctx, s.db, `WHERE t.main = 1`)
}

// change runs fn in a transaction and bumps the principal's revision when
// fn reports a change.
func (s *Store) change(ctx context.Context, principalID string, fn func(tx *sql.Tx, now time.Time) (bool, error)) (int64, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback() //nolint:errcheck // no-op after Commit
	now := s.now()
	changed, err := fn(tx, now)
	if err != nil {
		return 0, false, err
	}
	var rev int64
	if changed {
		if rev, err = bumpRev(ctx, tx, principalID, now); err != nil {
			return 0, false, err
		}
	} else if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT rev FROM threads_meta WHERE principal = ?), 0)`, principalID).Scan(&rev); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return rev, changed, nil
}

func openCount(ctx context.Context, tx *sql.Tx, principalID string) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM threads WHERE principal = ? AND archived_at IS NULL`, principalID).Scan(&n)
	return n, err
}

func nextPosition(ctx context.Context, tx *sql.Tx, principalID string) (int, error) {
	var n int
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(position), 0) + 1 FROM threads
		WHERE principal = ? AND archived_at IS NULL AND main = 0`, principalID).Scan(&n)
	return n, err
}

// OpenCount returns how many threads the principal has open.
func (s *Store) OpenCount(ctx context.Context, principalID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM threads WHERE principal = ? AND archived_at IS NULL`, principalID).Scan(&n)
	return n, err
}

// EnsureMain creates the principal's Main thread on sessionKey, or moves it
// there (home is the chat's home session). It reports whether anything
// changed. A session that another thread holds is ErrConflict.
func (s *Store) EnsureMain(ctx context.Context, principalID, sessionKey, home string) (Thread, int64, bool, error) {
	if sessionKey == "" {
		return Thread{}, 0, false, ErrInvalid
	}
	rev, changed, err := s.change(ctx, principalID, func(tx *sql.Tx, now time.Time) (bool, error) {
		var holder, holderP string
		var holderMain int
		err := tx.QueryRowContext(ctx, `SELECT id, principal, main FROM threads WHERE session_key = ?`, sessionKey).Scan(&holder, &holderP, &holderMain)
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return false, err
		case holderP != principalID || holderMain == 0:
			return false, ErrConflict
		}
		cur, err := getThread(ctx, tx, principalID, MainID)
		if errors.Is(err, ErrNotFound) {
			_, err = tx.ExecContext(ctx, `INSERT INTO threads (id, principal, session_key, home_session_key, main, title,
				title_auto, position, created_at, updated_at) VALUES (?, ?, ?, ?, 1, ?, 0, 0, ?, ?)`,
				MainID, principalID, sessionKey, home, MainTitle, formatTime(now), formatTime(now))
			return err == nil, err
		}
		if err != nil {
			return false, err
		}
		if cur.SessionKey == sessionKey && (home == "" || cur.HomeSessionKey == home) {
			return false, nil
		}
		if home == "" {
			home = cur.HomeSessionKey
		}
		_, err = tx.ExecContext(ctx, `UPDATE threads SET session_key = ?, home_session_key = ?, updated_at = ?
			WHERE principal = ? AND id = ?`, sessionKey, home, formatTime(now), principalID, MainID)
		return err == nil, err
	})
	if err != nil {
		return Thread{}, 0, false, err
	}
	t, err := s.Get(ctx, principalID, MainID)
	return t, rev, changed, err
}
