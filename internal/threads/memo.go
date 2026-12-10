package threads

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"
	"time"
)

// Memos (owner decision 8): before retention deletes an archived thread, a
// memo of it is written and committed. The memo outlives the thread and is
// the principal's private recall of it. Table thread_memos (migration 23):
// one row per (principal, session); a thread whose memo could not be
// written has a row in state MemoWaiting with the reason and the time of
// the next attempt.

// Memo states.
const (
	MemoWaiting = "waiting" // no usable memo yet (Reason, NextAttempt)
	MemoReady   = "ready"   // written; the thread still exists
	MemoDeleted = "deleted" // the thread was deleted; the memo remains
)

// MaxSummaryChars bounds a memo's summary.
const MaxSummaryChars = 4000

// Memo is one memo row.
type Memo struct {
	ID              string
	Principal       string
	ThreadID        string
	SessionKey      string
	Title           string
	ThreadCreatedAt time.Time
	ArchivedAt      time.Time
	DeletedAt       time.Time
	MessageCount    int
	Epoch           int64
	Activity        time.Time // the session's last activity the memo covers
	Summary         string
	Model           string // "" for a memo written without a model call
	CostUSD         float64
	State           string
	Reason          string
	Attempts        int
	NextAttempt     time.Time
	BrainKey        string
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

// ValidMemoID reports whether id has the form MemoID gives.
func ValidMemoID(id string) bool {
	h, ok := strings.CutPrefix(id, "memo-")
	if !ok || len(h) != 20 {
		return false
	}
	for _, c := range h {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// MemoID is the id of the memo of principalID's thread on sessionKey:
// stable, and never reused by another thread (session keys are unique).
func MemoID(principalID, sessionKey string) string {
	sum := sha256.Sum256([]byte(principalID + "\x00" + sessionKey))
	return "memo-" + hex.EncodeToString(sum[:])[:20]
}

// Covers reports whether m is a ready memo of t as it is now: same epoch,
// same message count and no activity since. A thread that changed after
// its memo needs a new one.
func (m Memo) Covers(t Thread) bool {
	return m.State == MemoReady && m.SessionKey == t.SessionKey && m.Epoch == t.Epoch &&
		m.MessageCount == t.MessageCount && m.Activity.Equal(t.LastActivityAt)
}

// ErrChanged: the thread changed between its memo and the deletion.
var ErrChanged = errors.New("the thread changed since its memo")

const memoCols = `id, principal, thread_id, session_key, title, COALESCE(thread_created_at, ''), COALESCE(archived_at, ''),
	COALESCE(deleted_at, ''), message_count, epoch, COALESCE(activity, ''), summary, model, cost_usd, state, reason,
	attempts, COALESCE(next_attempt_at, ''), brain_key, created_at, updated_at`

func scanMemo(r scanner) (Memo, error) {
	var m Memo
	var created, archived, deleted, activity, next, mc, mu string
	err := r.Scan(&m.ID, &m.Principal, &m.ThreadID, &m.SessionKey, &m.Title, &created, &archived, &deleted,
		&m.MessageCount, &m.Epoch, &activity, &m.Summary, &m.Model, &m.CostUSD, &m.State, &m.Reason,
		&m.Attempts, &next, &m.BrainKey, &mc, &mu)
	m.ThreadCreatedAt, m.ArchivedAt, m.DeletedAt = parseTime(created), parseTime(archived), parseTime(deleted)
	m.Activity, m.NextAttempt, m.CreatedAt, m.UpdatedAt = parseTime(activity), parseTime(next), parseTime(mc), parseTime(mu)
	return m, err
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return formatTime(t)
}

// MemoFor returns the memo of principalID's thread on sessionKey.
func (s *Store) MemoFor(ctx context.Context, principalID, sessionKey string) (Memo, error) {
	return s.Memo(ctx, principalID, MemoID(principalID, sessionKey))
}

// Memo returns one memo of principalID by id. Another principal's id is
// ErrNotFound.
func (s *Store) Memo(ctx context.Context, principalID, id string) (Memo, error) {
	m, err := scanMemo(s.db.QueryRowContext(ctx, `SELECT `+memoCols+` FROM thread_memos WHERE principal = ? AND id = ?`, principalID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}

// MemoStates returns the memo state and reason of each of the principal's
// sessions that has a memo row (for the archived list).
func (s *Store) MemoStates(ctx context.Context, principalID string, sessionKeys []string) (map[string]Memo, error) {
	out := map[string]Memo{}
	for _, k := range sessionKeys {
		m, err := s.MemoFor(ctx, principalID, k)
		if errors.Is(err, ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		m.Summary = ""
		out[k] = m
	}
	return out, nil
}

// SaveMemo commits a ready memo of t (replacing a waiting or outdated row).
// It runs in its own transaction, before any deletion.
func (s *Store) SaveMemo(ctx context.Context, t Thread, summary, model string, cost float64) (Memo, error) {
	now := s.now()
	id := MemoID(t.Principal, t.SessionKey)
	_, err := s.db.ExecContext(ctx, `INSERT INTO thread_memos (id, principal, thread_id, session_key, title, thread_created_at,
		archived_at, message_count, epoch, activity, summary, model, cost_usd, state, reason, attempts, next_attempt_at,
		brain_key, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', 0, NULL, '', ?, ?)
		ON CONFLICT(id) DO UPDATE SET title = excluded.title, archived_at = excluded.archived_at,
			message_count = excluded.message_count, epoch = excluded.epoch, activity = excluded.activity,
			summary = excluded.summary, model = excluded.model, cost_usd = thread_memos.cost_usd + excluded.cost_usd,
			state = excluded.state, reason = '', attempts = 0, next_attempt_at = NULL, deleted_at = NULL,
			updated_at = excluded.updated_at`,
		id, t.Principal, t.ID, t.SessionKey, t.Title, nullTime(t.CreatedAt), nullTime(t.ArchivedAt), t.MessageCount,
		t.Epoch, nullTime(t.LastActivityAt), summary, model, cost, MemoReady, formatTime(now), formatTime(now))
	if err != nil {
		return Memo{}, err
	}
	return s.Memo(ctx, t.Principal, id)
}

// RecordMemoFailure records that no memo of t could be written: the
// reason, one more attempt, and when to try again. A ready memo of an
// older state of the thread becomes waiting too.
func (s *Store) RecordMemoFailure(ctx context.Context, t Thread, reason string, cost float64) (Memo, error) {
	now := s.now()
	id := MemoID(t.Principal, t.SessionKey)
	prev, err := s.Memo(ctx, t.Principal, id)
	attempts := 1
	if err == nil {
		attempts = prev.Attempts + 1
	} else if !errors.Is(err, ErrNotFound) {
		return Memo{}, err
	}
	next := now.Add(Backoff(attempts))
	_, err = s.db.ExecContext(ctx, `INSERT INTO thread_memos (id, principal, thread_id, session_key, title, thread_created_at,
		archived_at, message_count, epoch, summary, model, cost_usd, state, reason, attempts, next_attempt_at, brain_key,
		created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '', '', ?, ?, ?, ?, ?, '', ?, ?)
		ON CONFLICT(id) DO UPDATE SET title = excluded.title, state = excluded.state, reason = excluded.reason,
			attempts = excluded.attempts, next_attempt_at = excluded.next_attempt_at,
			cost_usd = thread_memos.cost_usd + excluded.cost_usd, updated_at = excluded.updated_at`,
		id, t.Principal, t.ID, t.SessionKey, t.Title, nullTime(t.CreatedAt), nullTime(t.ArchivedAt), t.MessageCount,
		t.Epoch, cost, MemoWaiting, reason, attempts, formatTime(next), formatTime(now), formatTime(now))
	if err != nil {
		return Memo{}, err
	}
	return s.Memo(ctx, t.Principal, id)
}

// SetMemoBrainKey records the Brain entry a memo was also written to.
func (s *Store) SetMemoBrainKey(ctx context.Context, principalID, id, key string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE thread_memos SET brain_key = ? WHERE principal = ? AND id = ?`, key, principalID, id)
	return err
}

// Backoff is the wait before attempt n+1 after n failed attempts: one
// hour, doubling, at most a week.
func Backoff(attempts int) time.Duration {
	d := time.Hour
	for i := 1; i < attempts && d < 7*24*time.Hour; i++ {
		d *= 2
	}
	if d > 7*24*time.Hour {
		d = 7 * 24 * time.Hour
	}
	return d
}

// DeleteWithMemo deletes archived thread t, its session (deleteSession)
// and marks its memo deleted, in one transaction, after checking inside it
// that the thread is still archived, not kept, and exactly what memo
// covers (ErrChanged otherwise: nothing is deleted). It returns the new
// list revision.
func (s *Store) DeleteWithMemo(ctx context.Context, t Thread, memo Memo, deleteSession SessionDeleter) (int64, error) {
	rev, _, err := s.change(ctx, t.Principal, func(tx *sql.Tx, now time.Time) (bool, error) {
		cur, err := getThread(ctx, tx, t.Principal, t.ID)
		if err != nil {
			return false, err
		}
		var state string
		if err := tx.QueryRowContext(ctx, `SELECT state FROM thread_memos WHERE principal = ? AND id = ?`,
			t.Principal, memo.ID).Scan(&state); err != nil {
			return false, ErrChanged
		}
		memo.State = state
		if cur.Main || !cur.Archived() || cur.Keep || cur.SessionGone || !memo.Covers(cur) {
			return false, ErrChanged
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM threads WHERE principal = ? AND id = ?`, t.Principal, t.ID); err != nil {
			return false, err
		}
		if err := deleteSession(ctx, tx, cur.SessionKey); err != nil {
			return false, err
		}
		_, err = tx.ExecContext(ctx, `UPDATE thread_memos SET state = ?, deleted_at = ?, updated_at = ? WHERE principal = ? AND id = ?`,
			MemoDeleted, formatTime(now), formatTime(now), t.Principal, memo.ID)
		return err == nil, err
	})
	return rev, err
}

// MemoCursor pages the memo list (newest change first).
func memoCursor(m Memo) string { return formatTime(m.UpdatedAt) + "|" + m.ID }

// Memos returns one page of principalID's memos, newest change first, and
// the next cursor ("" at the end).
func (s *Store) Memos(ctx context.Context, principalID, cursor string, limit int) ([]Memo, string, error) {
	if limit <= 0 {
		limit = DefaultArchivedLimit
	}
	if limit > MaxArchivedLimit {
		limit = MaxArchivedLimit
	}
	where, args := `WHERE principal = ? `, []any{principalID}
	if cursor != "" {
		at, id, ok := strings.Cut(cursor, "|")
		if !ok || parseTime(at).IsZero() || !strings.HasPrefix(id, "memo-") {
			return nil, "", ErrInvalid
		}
		where += `AND (updated_at < ? OR (updated_at = ? AND id < ?)) `
		args = append(args, at, at, id)
	}
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx, `SELECT `+memoCols+` FROM thread_memos `+where+`ORDER BY updated_at DESC, id DESC LIMIT ?`, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var out []Memo
	for rows.Next() {
		m, err := scanMemo(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = memoCursor(out[len(out)-1])
	}
	return out, next, nil
}

// SearchMemos finds principalID's memos whose title or summary contains
// query (the principal filter is in the SQL).
func (s *Store) SearchMemos(ctx context.Context, principalID, query string, limit int) ([]Memo, error) {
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
	rows, err := s.db.QueryContext(ctx, `SELECT `+memoCols+` FROM thread_memos WHERE principal = ? AND state != ?
		AND (LOWER(title) LIKE LOWER(?) ESCAPE '\' OR LOWER(summary) LIKE LOWER(?) ESCAPE '\')
		ORDER BY updated_at DESC LIMIT ?`, principalID, MemoWaiting, like, like, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Memo
	for rows.Next() {
		m, err := scanMemo(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// DeleteMemo deletes one of principalID's memos and returns it (the caller
// removes its Brain entry). A memo of a thread that still exists only
// means a new memo is needed before that thread can be deleted.
func (s *Store) DeleteMemo(ctx context.Context, principalID, id string) (Memo, error) {
	m, err := s.Memo(ctx, principalID, id)
	if err != nil {
		return m, err
	}
	_, err = s.db.ExecContext(ctx, `DELETE FROM thread_memos WHERE principal = ? AND id = ?`, principalID, id)
	return m, err
}

// MemoSpend returns what principalID's memo calls cost on day
// ("2006-01-02", UTC).
func (s *Store) MemoSpend(ctx context.Context, principalID, day string) (float64, error) {
	var usd float64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT usd FROM thread_memo_spend WHERE principal = ? AND day = ?), 0)`,
		principalID, day).Scan(&usd)
	return usd, err
}

// AddMemoSpend adds usd to principalID's memo spend on day.
func (s *Store) AddMemoSpend(ctx context.Context, principalID, day string, usd float64) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO thread_memo_spend (principal, day, usd) VALUES (?, ?, ?)
		ON CONFLICT(principal, day) DO UPDATE SET usd = usd + excluded.usd`, principalID, day, usd)
	return err
}

// Transcript feeds the thread's user and assistant messages, oldest first
// in display order, to add (which bounds what it keeps). Compaction
// summaries come with summary true.
func (s *Store) Transcript(ctx context.Context, sessionKey string, add func(role, content string, summary bool)) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+pageCols+` FROM messages m INDEXED BY idx_messages_session_ts
		WHERE m.session_key = ? AND m.role IN ('user', 'assistant') ORDER BY m.timestamp, m.rowid`, sessionKey)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var m Message
		var ts sql.NullString
		var md string
		if err := rows.Scan(&m.ID, &m.Role, &m.Content, &ts, &md, &m.rowid); err != nil {
			return n, err
		}
		applyMetadata(&m, md)
		add(m.Role, ClientText(m.Content), m.Kind == KindSummary)
		n++
	}
	return n, rows.Err()
}
