package threads

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Two-phase deletion (review M3). A thread is deleted only once it has
// been seen due on runs at least DueGrace apart (trusted time,
// retention_clock.go): the first run that finds it due records when
// (thread_due, with the archive time and the retention it was due under),
// and only a run DueGrace later may delete it. The record is forgotten
// when the thread stops being due, is unarchived or kept, the principal's
// setting changes (also a config default changed across a restart: the
// recorded retention no longer matches), the clock shows an anomaly, or
// deletion is enabled. So lowering retention never deletes anything
// sooner than DueGrace later.

// DueGrace is the two-phase grace.
const DueGrace = 24 * time.Hour

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// clearDue forgets when principalID's thread on sessionKey (all of the
// principal's with "") was first seen due.
func clearDue(ctx context.Context, x execer, principalID, sessionKey string) error {
	if sessionKey == "" {
		_, err := x.ExecContext(ctx, `DELETE FROM thread_due WHERE principal = ?`, principalID)
		return err
	}
	_, err := x.ExecContext(ctx, `DELETE FROM thread_due WHERE principal = ? AND session_key = ?`, principalID, sessionKey)
	return err
}

// dueSeenIn returns when t was first seen due for its current archive and
// retention days, if it was.
func dueSeenIn(ctx context.Context, q querier, t Thread, days int) (time.Time, bool, error) {
	var archived, seen string
	var d int
	err := q.QueryRowContext(ctx, `SELECT archived_at, days, due_seen_at FROM thread_due WHERE principal = ? AND session_key = ?`,
		t.Principal, t.SessionKey).Scan(&archived, &d, &seen)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	at := parseTime(seen)
	if archived != formatTime(t.ArchivedAt) || d != days || at.IsZero() {
		return time.Time{}, false, nil // another archive or setting, or unreadable: not seen
	}
	return at, true, nil
}

// DueSeen returns when t was first seen due under days, if it was.
func (s *Store) DueSeen(ctx context.Context, t Thread, days int) (time.Time, bool, error) {
	return dueSeenIn(ctx, s.db, t, days)
}

// ObserveDue records that t is due under days at now unless that is
// already recorded for this archive and setting, and returns when it was
// first seen due.
func (s *Store) ObserveDue(ctx context.Context, t Thread, days int, now time.Time) (time.Time, error) {
	seen, ok, err := dueSeenIn(ctx, s.db, t, days)
	if err != nil || ok {
		return seen, err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO thread_due (principal, session_key, thread_id, archived_at, days, due_seen_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(principal, session_key) DO UPDATE SET thread_id = excluded.thread_id,
		archived_at = excluded.archived_at, days = excluded.days, due_seen_at = excluded.due_seen_at`,
		t.Principal, t.SessionKey, t.ID, formatTime(t.ArchivedAt), days, formatTime(now))
	return now, err
}

// SweepDue forgets every record of a thread not in due (keys
// DueKey(principal, session)): threads no longer due, kept, unarchived or
// gone.
func (s *Store) SweepDue(ctx context.Context, due map[string]bool) error {
	rows, err := s.db.QueryContext(ctx, `SELECT principal, session_key FROM thread_due`)
	if err != nil {
		return err
	}
	var drop [][2]string
	for rows.Next() {
		var p, k string
		if err := rows.Scan(&p, &k); err != nil {
			rows.Close()
			return err
		}
		if !due[DueKey(p, k)] {
			drop = append(drop, [2]string{p, k})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, d := range drop {
		if err := clearDue(ctx, s.db, d[0], d[1]); err != nil {
			return err
		}
	}
	return nil
}

// DueKey is SweepDue's key of a thread.
func DueKey(principalID, sessionKey string) string { return principalID + "\x00" + sessionKey }

// DeleteAfter is the earliest time archived thread t can be deleted under
// days at trusted time now and deletion mode: DueGrace after it was (or
// will be) first seen due, and not before the enable grace ends (with
// deletion off: as if it were enabled now). A thread whose memo is (or
// will be, by its size) a summary also waits EnableGrace after summaries
// were enabled and review after the summary is ready. memo is t's memo,
// nil when it has none. Zero when it never is (Main, open, kept, archived
// automatically, forever, a summary under deletion verbatim).
func (s *Store) DeleteAfter(ctx context.Context, t Thread, days int, now time.Time, mode string, review time.Duration, memo *Memo) time.Time {
	exp, st := Expiry(t, days, now)
	if st != StateScheduled && st != StateWaiting {
		return time.Time{}
	}
	at := exp
	if now.After(at) {
		at = now
	}
	at = at.Add(DueGrace)
	if seen, ok, err := s.DueSeen(ctx, t, days); err == nil && ok {
		at = seen.Add(DueGrace)
	}
	enabled, summaries := now, now
	if mode != DeletionOff {
		if e, err := metaTime(ctx, s.db, metaEnabledAt); err == nil && !e.IsZero() {
			enabled = e
		}
	}
	if mode == DeletionOn {
		if e, err := metaTime(ctx, s.db, metaSummaryEnabledAt); err == nil && !e.IsZero() {
			summaries = e
		}
	}
	at = later(at, enabled.Add(EnableGrace))
	var summary bool
	switch {
	case memo != nil && memo.Kind == MemoKindVerbatim && memo.State == MemoReady:
	case memo != nil && memo.Kind == MemoKindSummary:
		summary = true
	default:
		_, chars, err := s.TranscriptSize(ctx, t.SessionKey)
		summary = err == nil && chars > VerbatimChars
	}
	if !summary {
		return at
	}
	if mode == DeletionVerbatim {
		return time.Time{}
	}
	at = later(at, summaries.Add(EnableGrace))
	review = max(review, MinSummaryReview)
	if memo != nil && memo.Kind == MemoKindSummary && memo.State == MemoReady && !memo.ReadyAt.IsZero() {
		return later(at, memo.ReadyAt.Add(review))
	}
	return later(at, now).Add(review)
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
