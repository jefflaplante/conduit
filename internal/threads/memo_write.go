package threads

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Writing memo rows. Every write carries the coverage tuple of the thread
// (epoch, message count, last activity, archive time) the row is of.

// MemoResult is a finished memo.
type MemoResult struct {
	Summary    string
	Kind       string
	Model      string
	CostUSD    float64 // cost of the calls of this run (added to the row's)
	ChunksRead int
	CharsRead  int
	TotalChars int
}

const memoUpsert = `INSERT INTO thread_memos (id, principal, thread_id, session_key, title, thread_created_at,
	archived_at, message_count, epoch, activity, kind, coverage, chunks_read, chars_read, total_chars, progress,
	summary, model, cost_usd, state, reason, attempts, next_attempt_at, brain_key, purge_pending, created_at, updated_at)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', 0, ?, ?)
	ON CONFLICT(id) DO UPDATE SET title = excluded.title, thread_created_at = excluded.thread_created_at,
		archived_at = excluded.archived_at, message_count = excluded.message_count, epoch = excluded.epoch,
		activity = excluded.activity, kind = excluded.kind, coverage = excluded.coverage,
		chunks_read = excluded.chunks_read, chars_read = excluded.chars_read, total_chars = excluded.total_chars,
		progress = excluded.progress, summary = excluded.summary, model = excluded.model,
		cost_usd = thread_memos.cost_usd + excluded.cost_usd, state = excluded.state, reason = excluded.reason,
		attempts = excluded.attempts, next_attempt_at = excluded.next_attempt_at, deleted_at = NULL,
		updated_at = excluded.updated_at`

type memoRow struct {
	kind, coverage, progress, summary, model, state, reason string
	chunks, chars, total, attempts                          int
	cost                                                    float64
	next                                                    time.Time
}

func (s *Store) upsertMemo(ctx context.Context, t Thread, r memoRow) (Memo, error) {
	now := s.now()
	id := MemoID(t.Principal, t.SessionKey)
	_, err := s.db.ExecContext(ctx, memoUpsert, id, t.Principal, t.ID, t.SessionKey, t.Title, nullTime(t.CreatedAt),
		nullTime(t.ArchivedAt), t.MessageCount, t.Epoch, nullTime(t.LastActivityAt), r.kind, r.coverage, r.chunks, r.chars,
		r.total, r.progress, r.summary, r.model, r.cost, r.state, r.reason, r.attempts, nullTime(r.next),
		formatTime(now), formatTime(now))
	if err != nil {
		return Memo{}, err
	}
	return s.Memo(ctx, t.Principal, id)
}

// SaveMemo commits a ready memo of t with full coverage (replacing a
// waiting, in-progress or outdated row). It runs in its own transaction,
// before any deletion.
func (s *Store) SaveMemo(ctx context.Context, t Thread, res MemoResult) (Memo, error) {
	return s.upsertMemo(ctx, t, memoRow{kind: res.Kind, coverage: CoverageFull, summary: res.Summary, model: res.Model,
		state: MemoReady, chunks: res.ChunksRead, chars: res.CharsRead, total: res.TotalChars, cost: res.CostUSD})
}

// SaveProgress records a summary in the making (state in_progress, no
// reason): called after every model call.
func (s *Store) SaveProgress(ctx context.Context, t Thread, p *Progress, model string, cost float64) error {
	_, err := s.upsertMemo(ctx, t, memoRow{kind: MemoKindSummary, coverage: p.Coverage(), progress: p.encode(), model: model,
		state: MemoInProgress, chunks: p.ChunksRead, chars: p.CharsRead, total: p.TotalChars, cost: cost})
	return err
}

// RecordMemoFailure records why t has no memo yet. With progress the row
// stays in_progress and keeps it; without, it is waiting. backoff sets
// the next attempt (1 h doubling from now); otherwise the next run tries
// again.
func (s *Store) RecordMemoFailure(ctx context.Context, t Thread, p *Progress, reason string, cost float64, backoff bool, now time.Time) (Memo, error) {
	id := MemoID(t.Principal, t.SessionKey)
	prev, err := s.Memo(ctx, t.Principal, id)
	attempts := 0
	if err == nil {
		attempts = prev.Attempts
	} else if !errors.Is(err, ErrNotFound) {
		return Memo{}, err
	}
	r := memoRow{state: MemoWaiting, reason: reason, coverage: CoverageNone, cost: cost, attempts: attempts}
	if p != nil && p.Matches(t) && (p.ChunksRead > 0 || p.Level > 0) {
		r.state, r.kind, r.coverage, r.progress = MemoInProgress, MemoKindSummary, p.Coverage(), p.encode()
		r.chunks, r.chars, r.total = p.ChunksRead, p.CharsRead, p.TotalChars
	}
	if backoff {
		r.attempts++
		r.next = now.Add(Backoff(r.attempts))
	}
	return s.upsertMemo(ctx, t, r)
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
	return min(d, 7*24*time.Hour)
}

// DeleteCheck is what DeleteWithMemo re-checks inside its transaction.
type DeleteCheck struct {
	Days  func(principalID string, chosen *int) int // the current retention
	Now   time.Time
	Grace time.Duration // since the thread was first seen due (thread_due)
}

// DeleteWithMemo deletes archived thread t, its session (deleteSession)
// and marks its memo deleted with a search purge pending, in one
// transaction, after checking inside it, on the rows as they are now: the
// thread is still archived, not Main, not kept, its session exists, it is
// due under the principal's CURRENT retention, it was first seen due at
// least Grace ago for this archive and setting, and memo id is a ready,
// fully covering memo of exactly this state of it. Otherwise nothing is
// deleted (ErrChanged). It returns the new list revision.
func (s *Store) DeleteWithMemo(ctx context.Context, t Thread, memoID string, chk DeleteCheck, deleteSession SessionDeleter) (int64, error) {
	rev, _, err := s.change(ctx, t.Principal, func(tx *sql.Tx, now time.Time) (bool, error) {
		cur, err := getThread(ctx, tx, t.Principal, t.ID)
		if errors.Is(err, ErrNotFound) {
			return false, ErrChanged
		}
		if err != nil {
			return false, err
		}
		memo, err := memoIn(ctx, tx, t.Principal, memoID)
		if err != nil {
			return false, ErrChanged
		}
		var chosen sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT retention_days FROM threads_meta WHERE principal = ?`, t.Principal).Scan(&chosen); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		var cp *int
		if chosen.Valid {
			v := int(chosen.Int64)
			cp = &v
		}
		days := chk.Days(t.Principal, cp)
		if cur.Main || !cur.Archived() || cur.Keep || cur.SessionGone || !Due(cur, days, chk.Now) || !memo.Covers(cur) {
			return false, ErrChanged
		}
		seen, ok, err := dueSeenIn(ctx, tx, cur, days)
		if err != nil {
			return false, err
		}
		if !ok || chk.Now.Sub(seen) < chk.Grace {
			return false, ErrChanged
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM threads WHERE principal = ? AND id = ?`, t.Principal, t.ID); err != nil {
			return false, err
		}
		if err := deleteSession(ctx, tx, cur.SessionKey); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM thread_due WHERE principal = ? AND session_key = ?`, t.Principal, cur.SessionKey); err != nil {
			return false, err
		}
		_, err = tx.ExecContext(ctx, `UPDATE thread_memos SET state = ?, deleted_at = ?, purge_pending = 1, updated_at = ?
			WHERE principal = ? AND id = ?`, MemoDeleted, formatTime(now), formatTime(now), t.Principal, memoID)
		return err == nil, err
	})
	return rev, err
}

// PendingPurges returns the memos whose deleted session still has search
// rows to purge.
func (s *Store) PendingPurges(ctx context.Context) ([]Memo, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+memoCols+` FROM thread_memos WHERE purge_pending = 1`)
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
		m.Summary, m.Progress = "", nil
		out = append(out, m)
	}
	return out, rows.Err()
}

// PurgeDone clears a memo's pending search purge.
func (s *Store) PurgeDone(ctx context.Context, principalID, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE thread_memos SET purge_pending = 0 WHERE principal = ? AND id = ?`, principalID, id)
	return err
}
