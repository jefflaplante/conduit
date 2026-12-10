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
// one row per (principal, session). Writing is in memo_write.go, the
// summariser in memo_summary.go and memo_progress.go, the routine that
// deletes in prune.go.

// Memo states.
const (
	MemoWaiting    = "waiting"     // nothing usable yet (Reason, NextAttempt)
	MemoInProgress = "in_progress" // a summary in the making (Progress); Reason says why it paused
	MemoReady      = "ready"       // written; the thread still exists
	MemoDeleted    = "deleted"     // the thread was deleted; the memo remains
)

// ErrChanged: the thread, its memo or its retention changed since the
// memo; nothing was deleted.
var ErrChanged = errors.New("the thread changed since its memo")

// Memo is one memo row.
type Memo struct {
	ID              string
	Principal       string
	ThreadID        string
	SessionKey      string
	Title           string
	ThreadCreatedAt time.Time
	ArchivedAt      time.Time // the archive the memo covers
	DeletedAt       time.Time
	MessageCount    int      // for display
	Cov             Coverage // the state of the thread the memo covers
	Notes           string   // the first-level notes of a summary (evidence; not sent to clients)
	MediaIDs        []string // media the thread's messages referenced (kept while the memo exists)
	Kind            string   // MemoKindVerbatim or MemoKindSummary
	Coverage        string   // CoverageNone, CoveragePartial, CoverageFull
	ChunksRead      int
	CharsRead       int
	TotalChars      int
	Progress        *Progress // in_progress only
	Summary         string
	Model           string // "" for a memo written without a model call
	CostUSD         float64
	State           string
	Reason          string
	Attempts        int
	NextAttempt     time.Time
	BrainKey        string
	PurgePending    bool // search.db rows of the deleted session still to purge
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

// Covers reports whether m is a complete memo of t as it is now (cov, read
// from its message rows): ready, full coverage, same session and the same
// Coverage. A thread that changed, or was unarchived and archived again,
// needs a new memo.
func (m Memo) Covers(t Thread, cov Coverage) bool {
	return m.State == MemoReady && m.Coverage == CoverageFull && m.SessionKey == t.SessionKey &&
		sameTime(cov.ArchivedAt, t.ArchivedAt) && m.Cov.Equal(cov)
}

// sameTime compares two times as stored.
func sameTime(a, b time.Time) bool { return formatTime(a) == formatTime(b) }

const memoCols = `id, principal, thread_id, session_key, title, COALESCE(thread_created_at, ''), COALESCE(archived_at, ''),
	COALESCE(deleted_at, ''), message_count, epoch, cov_messages, last_rowid, cov_chars, kind, coverage, chunks_read,
	chars_read, total_chars, progress, summary, notes, media_ids, model, cost_usd, state, reason, attempts,
	COALESCE(next_attempt_at, ''), brain_key, purge_pending, created_at, updated_at`

func scanMemo(r scanner) (Memo, error) {
	var m Memo
	var created, archived, deleted, next, mc, mu, progress, media string
	var purge int
	err := r.Scan(&m.ID, &m.Principal, &m.ThreadID, &m.SessionKey, &m.Title, &created, &archived, &deleted,
		&m.MessageCount, &m.Cov.Epoch, &m.Cov.Messages, &m.Cov.LastRowID, &m.Cov.Chars, &m.Kind, &m.Coverage,
		&m.ChunksRead, &m.CharsRead, &m.TotalChars, &progress, &m.Summary, &m.Notes, &media, &m.Model, &m.CostUSD,
		&m.State, &m.Reason, &m.Attempts, &next, &m.BrainKey, &purge, &mc, &mu)
	m.ThreadCreatedAt, m.ArchivedAt, m.DeletedAt = parseTime(created), parseTime(archived), parseTime(deleted)
	m.Cov.ArchivedAt = m.ArchivedAt
	m.NextAttempt, m.CreatedAt, m.UpdatedAt = parseTime(next), parseTime(mc), parseTime(mu)
	m.Progress, m.PurgePending = decodeProgress(progress), purge != 0
	if media != "" {
		m.MediaIDs = MediaIDs(media, nil)
	}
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
	return memoIn(ctx, s.db, principalID, id)
}

func memoIn(ctx context.Context, q querier, principalID, id string) (Memo, error) {
	m, err := scanMemo(q.QueryRowContext(ctx, `SELECT `+memoCols+` FROM thread_memos WHERE principal = ? AND id = ?`, principalID, id))
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}

// MemoStates returns the memo row (without text or progress) of each of
// the principal's sessions that has one (for the archived list).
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
		m.Summary, m.Progress, m.Notes = "", nil, ""
		out[k] = m
	}
	return out, nil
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
	rows, err := s.db.QueryContext(ctx, `SELECT `+memoCols+` FROM thread_memos WHERE principal = ? AND state IN (?, ?)
		AND (LOWER(title) LIKE LOWER(?) ESCAPE '\' OR LOWER(summary) LIKE LOWER(?) ESCAPE '\')
		ORDER BY updated_at DESC LIMIT ?`, principalID, MemoReady, MemoDeleted, like, like, limit)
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

// Transcript streams the thread's user and assistant messages to add,
// oldest first in display order (text as clients see it, timestamp, kind,
// media ids), holding one row at a time.
func (s *Store) Transcript(ctx context.Context, sessionKey string, add func(m Message) error) (int, error) {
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
		m.Content = ClientText(m.Content)
		m.ts = ts.String
		m.Timestamp = parseTime(m.ts)
		applyMetadata(&m, md)
		if err := add(m); err != nil {
			return n, err
		}
		n++
	}
	return n, rows.Err()
}

// MemoMediaIDs returns every media id a memo keeps (the media prune's
// keep-set): the images the memos' threads referenced.
func (s *Store) MemoMediaIDs(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT media_ids FROM thread_memos WHERE media_ids != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, MediaIDs(v, nil)...)
	}
	return out, rows.Err()
}
