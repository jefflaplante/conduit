package threads

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Two-phase deletion and clock safety (review M3). A thread is deleted
// only once it has been seen due on runs at least DueGrace apart: the
// first run that finds it due records when (thread_due, with the archive
// time and the retention it was due under), and only a run DueGrace later
// may write its memo and delete it. The record is forgotten when the
// thread stops being due, is unarchived or kept, or the principal's
// setting changes (also a config default changed across a restart: the
// recorded retention no longer matches). So lowering retention never
// deletes anything sooner than DueGrace later.
//
// A run is skipped when the wall clock is before the newest time the
// routine stored (minus ClockSkew), or more than MaxClockJump after the
// last run: such a run records itself and waits for the next one.

// Two-phase and clock bounds.
const (
	DueGrace     = 24 * time.Hour
	MaxClockJump = 48 * time.Hour
	ClockSkew    = 5 * time.Minute
)

// Clock check results.
const (
	ClockBehind = "clock_behind"
	ClockJump   = "clock_jump"
)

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
	if archived != formatTime(t.ArchivedAt) || d != days {
		return time.Time{}, false, nil
	}
	return parseTime(seen), true, nil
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
// days at now: DueGrace after it was (or will be) first seen due. Zero
// when it never is (Main, open, kept, forever).
func (s *Store) DeleteAfter(ctx context.Context, t Thread, days int, now time.Time) time.Time {
	exp, st := Expiry(t, days, now)
	if st != StateScheduled && st != StateWaiting {
		return time.Time{}
	}
	if seen, ok, err := s.DueSeen(ctx, t, days); err == nil && ok {
		return seen.Add(DueGrace)
	}
	if now.After(exp) {
		exp = now
	}
	return exp.Add(DueGrace)
}

const lastRunName = "last_run_at"

// LastRun is when the routine last ran (zero if never).
func (s *Store) LastRun(ctx context.Context) (time.Time, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM thread_retention_meta WHERE name = ?`, lastRunName).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	return parseTime(v), err
}

// SetLastRun records a run at now.
func (s *Store) SetLastRun(ctx context.Context, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO thread_retention_meta (name, value) VALUES (?, ?)
		ON CONFLICT(name) DO UPDATE SET value = excluded.value`, lastRunName, formatTime(now))
	return err
}

// ClockCheck returns why a run at now must be skipped ("" when it may
// run): ClockBehind when now is before the newest time the routine or the
// thread rows stored, ClockJump when now is more than MaxClockJump after
// the last run.
func (s *Store) ClockCheck(ctx context.Context, now time.Time) (string, error) {
	last, err := s.LastRun(ctx)
	if err != nil {
		return "", err
	}
	newest := last
	for _, q := range []string{`SELECT COALESCE(MAX(due_seen_at), '') FROM thread_due`,
		`SELECT COALESCE(MAX(updated_at), '') FROM thread_memos`} {
		var v string
		if err := s.db.QueryRowContext(ctx, q).Scan(&v); err != nil {
			return "", err
		}
		if t := parseTime(v); t.After(newest) {
			newest = t
		}
	}
	switch {
	case now.Before(newest.Add(-ClockSkew)):
		return ClockBehind, nil
	case !last.IsZero() && now.Sub(last) > MaxClockJump:
		return ClockJump, nil
	}
	return "", nil
}
