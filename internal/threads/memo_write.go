package threads

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Writing memo rows. Every write carries the Coverage of the thread the
// row is of. A deleted memo is never overwritten.

// MemoResult is a finished memo.
type MemoResult struct {
	Summary    string
	Kind       string
	Model      string
	CostUSD    float64 // cost of the calls of this run (added to the row's)
	ChunksRead int
	CharsRead  int
	TotalChars int
	Notes      string    // first-level notes (evidence), summaries only
	MediaIDs   []string  // media the thread referenced
	At         time.Time // when it is ready (the trusted time); zero: the store's clock
}

const memoUpsert = `INSERT INTO thread_memos (id, principal, thread_id, session_key, title, thread_created_at,
	archived_at, message_count, epoch, cov_messages, last_rowid, cov_chars, kind, coverage, chunks_read, chars_read,
	total_chars, progress, summary, notes, media_ids, model, cost_usd, state, reason, attempts, next_attempt_at,
	brain_key, ready_at, created_at, updated_at)
	VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?)
	ON CONFLICT(id) DO UPDATE SET title = excluded.title, thread_created_at = excluded.thread_created_at,
		archived_at = excluded.archived_at, message_count = excluded.message_count, epoch = excluded.epoch,
		cov_messages = excluded.cov_messages, last_rowid = excluded.last_rowid, cov_chars = excluded.cov_chars,
		kind = excluded.kind, coverage = excluded.coverage, chunks_read = excluded.chunks_read,
		chars_read = excluded.chars_read, total_chars = excluded.total_chars, progress = excluded.progress,
		summary = excluded.summary, notes = excluded.notes, media_ids = excluded.media_ids, model = excluded.model,
		cost_usd = thread_memos.cost_usd + excluded.cost_usd, state = excluded.state, reason = excluded.reason,
		attempts = excluded.attempts, next_attempt_at = excluded.next_attempt_at, ready_at = excluded.ready_at,
		updated_at = excluded.updated_at
	WHERE thread_memos.state != 'deleted'`

type memoRow struct {
	kind, coverage, progress, summary, notes, model, state, reason string
	media                                                          []string
	chunks, chars, total, attempts                                 int
	cost                                                           float64
	next, ready                                                    time.Time
}

func (s *Store) upsertMemo(ctx context.Context, t Thread, cov Coverage, r memoRow) (Memo, error) {
	now := s.now()
	id := MemoID(t.Principal, t.SessionKey)
	_, err := s.db.ExecContext(ctx, memoUpsert, id, t.Principal, t.ID, t.SessionKey, t.Title, nullTime(t.CreatedAt),
		nullTime(t.ArchivedAt), t.MessageCount, cov.Epoch, cov.Messages, cov.LastRowID, cov.Chars, r.kind, r.coverage,
		r.chunks, r.chars, r.total, r.progress, r.summary, r.notes, strings.Join(r.media, ","), r.model, r.cost, r.state,
		r.reason, r.attempts, nullTime(r.next), nullTime(r.ready), formatTime(now), formatTime(now))
	if err != nil {
		return Memo{}, err
	}
	m, err := s.Memo(ctx, t.Principal, id)
	if err == nil && m.State == MemoDeleted {
		return m, ErrChanged // a deleted memo is never overwritten
	}
	return m, err
}

// SaveMemo commits a ready memo of t (in state cov) with full coverage,
// replacing a waiting, in-progress or outdated row. It runs in its own
// transaction, before any deletion.
func (s *Store) SaveMemo(ctx context.Context, t Thread, cov Coverage, res MemoResult) (Memo, error) {
	return s.upsertMemo(ctx, t, cov, memoRow{kind: res.Kind, coverage: CoverageFull, summary: res.Summary, model: res.Model,
		state: MemoReady, chunks: res.ChunksRead, chars: res.CharsRead, total: res.TotalChars, cost: res.CostUSD,
		notes: res.Notes, media: res.MediaIDs, ready: cmp.Or(res.At, s.now())})
}

// SaveProgress records a summary in the making (state in_progress, no
// reason): called after every model call.
func (s *Store) SaveProgress(ctx context.Context, t Thread, p *Progress, model string, cost float64) error {
	_, err := s.upsertMemo(ctx, t, p.Cov, memoRow{kind: MemoKindSummary, coverage: p.Coverage(), progress: p.encode(), model: model,
		state: MemoInProgress, chunks: p.ChunksRead, chars: p.CharsRead, total: p.TotalChars, cost: cost})
	return err
}

// RecordMemoFailure records why t (in state cov) has no memo yet. With
// progress of that state the row stays in_progress and keeps it; without,
// it is waiting. next is when to try again (zero: the next run).
func (s *Store) RecordMemoFailure(ctx context.Context, t Thread, cov Coverage, p *Progress, reason string, cost float64, next time.Time) (Memo, error) {
	id := MemoID(t.Principal, t.SessionKey)
	prev, err := s.Memo(ctx, t.Principal, id)
	attempts := 0
	if err == nil {
		attempts = prev.Attempts
	} else if !errors.Is(err, ErrNotFound) {
		return Memo{}, err
	}
	r := memoRow{state: MemoWaiting, reason: reason, coverage: CoverageNone, cost: cost, attempts: attempts + 1, next: next}
	if p != nil && p.Matches(cov) && (p.ChunksRead > 0 || p.Level > 0) {
		r.state, r.kind, r.coverage, r.progress = MemoInProgress, MemoKindSummary, p.Coverage(), p.encode()
		r.chunks, r.chars, r.total = p.ChunksRead, p.CharsRead, p.TotalChars
	}
	return s.upsertMemo(ctx, t, cov, r)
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
	Now   time.Time                                 // the trusted time (retention_clock.go)
	Grace time.Duration                             // since the thread was first seen due (thread_due)
	// Mode is the deletion mode (DeletionOff, DeletionVerbatim, DeletionOn).
	Mode string
	// SummaryReview: a summary memo must have been ready this long
	// (threads.summary_review_days; 0: the default); verbatim memos are
	// exempt.
	SummaryReview time.Duration
	// Audit is the thread_deleted audit line, written to the outbox in
	// the delete transaction (nil: none).
	Audit map[string]any
}

// Deletion modes (config threads.deletion).
const (
	DeletionOff      = "off"
	DeletionVerbatim = "verbatim"
	DeletionOn       = "on"
)

// DeleteWithMemo deletes archived thread t, its session (deleteSession)
// and marks its memo deleted, in one transaction, after checking inside
// it, on the rows as they are now:
//   - deletion is enabled for the memo's kind (Mode) and the enable grace
//     (EnableGrace after it was enabled; for a summary, after summaries
//     were enabled) has passed;
//   - a summary memo has been ready for SummaryReview;
//   - the thread is still archived by its user, not Main, not kept, its
//     session exists and is no Main's home session, and it is due under
//     the principal's CURRENT retention at the trusted time;
//   - it was first seen due at least Grace ago for this archive and
//     setting;
//   - memo id is a ready, fully covering memo of exactly its current
//     message rows (Coverage).
//
// The same transaction queues the search purge, the Brain copy and the
// audit line in thread_outbox (DrainOutbox). Otherwise nothing is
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
		if err := deletionAllowed(ctx, tx, memo, chk); err != nil {
			return false, err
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
		if cur.Main || !cur.UserArchived() || cur.Keep || cur.SessionGone || !Due(cur, days, chk.Now) {
			return false, ErrChanged
		}
		var homes int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM threads WHERE main = 1 AND home_session_key = ?`, cur.SessionKey).Scan(&homes); err != nil {
			return false, err
		}
		if homes > 0 {
			return false, ErrChanged // a Main's home session is never deleted
		}
		cov, err := coverageIn(ctx, tx, cur)
		if err != nil {
			return false, err
		}
		if !memo.Covers(cur, cov) {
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
		if err := clearDue(ctx, tx, t.Principal, cur.SessionKey); err != nil {
			return false, err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE thread_memos SET state = ?, deleted_at = ?, progress = '',
			updated_at = ? WHERE principal = ? AND id = ?`, MemoDeleted, formatTime(now), formatTime(now), t.Principal, memoID); err != nil {
			return false, err
		}
		if chk.Audit != nil {
			if err := enqueueAudit(ctx, tx, t.Principal, chk.Audit, now); err != nil {
				return false, err
			}
		}
		if err := enqueue(ctx, tx, OutboxPurge, t.Principal, cur.SessionKey, "", now); err != nil {
			return false, err
		}
		return true, enqueue(ctx, tx, OutboxBrainWrite, t.Principal, memoID, "", now)
	})
	return rev, err
}

// deletionAllowed checks, in a transaction, that the deletion mode, the
// enable graces and the summary review allow deleting on memo.
func deletionAllowed(ctx context.Context, tx *sql.Tx, memo Memo, chk DeleteCheck) error {
	switch {
	case chk.Mode == DeletionOn:
	case chk.Mode == DeletionVerbatim && memo.Kind == MemoKindVerbatim:
	default:
		return ErrChanged
	}
	enabled, err := metaTime(ctx, tx, metaEnabledAt)
	if err != nil {
		return err
	}
	if enabled.IsZero() || chk.Now.Before(enabled.Add(EnableGrace)) {
		return ErrChanged
	}
	if memo.Kind == MemoKindVerbatim {
		return nil
	}
	summaries, err := metaTime(ctx, tx, metaSummaryEnabledAt)
	if err != nil {
		return err
	}
	if summaries.IsZero() || chk.Now.Before(summaries.Add(EnableGrace)) {
		return ErrChanged
	}
	if memo.ReadyAt.IsZero() || chk.Now.Before(memo.ReadyAt.Add(SummaryReviewOf(chk.SummaryReview))) {
		return ErrChanged
	}
	return nil
}
