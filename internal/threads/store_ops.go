package threads

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// Thread operations. Each returns the thread (or list) after the change,
// the principal's revision and whether anything changed: a request that
// changes nothing (a retried create, an auto title refused) bumps nothing,
// so it is answered without a broadcast.

// Create adds a thread on sessionKey (a session the caller just made for
// it). An id the principal already has open returns that thread
// unchanged, so a client may resend a create whose answer it never saw; an
// archived one is ErrArchived.
func (s *Store) Create(ctx context.Context, principalID, id, title string, auto bool, sessionKey string) (Thread, int64, bool, error) {
	if !ValidClientID(id) || sessionKey == "" {
		return Thread{}, 0, false, ErrInvalid
	}
	rev, changed, err := s.change(ctx, principalID, func(tx *sql.Tx, now time.Time) (bool, error) {
		if cur, err := getThread(ctx, tx, principalID, id); err == nil {
			if cur.Archived() {
				return false, ErrArchived // unarchive it instead
			}
			return false, nil
		} else if !errors.Is(err, ErrNotFound) {
			return false, err
		}
		n, err := openCount(ctx, tx, principalID)
		if err != nil {
			return false, err
		}
		if n >= MaxOpen {
			return false, ErrLimit
		}
		pos, err := nextPosition(ctx, tx, principalID)
		if err != nil {
			return false, err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO threads (id, principal, session_key, title, title_auto, position,
			created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			id, principalID, sessionKey, title, boolInt(auto), pos, formatTime(now), formatTime(now))
		if err != nil && isUniqueViolation(err) {
			return false, ErrConflict
		}
		return err == nil, err
	})
	if err != nil {
		return Thread{}, 0, false, err
	}
	t, err := s.Get(ctx, principalID, id)
	return t, rev, changed, err
}

// AdoptResult is the outcome of adopting one client thread.
type AdoptResult struct {
	LocalID string // the id the client sent
	Thread  Thread // the thread it maps to (its id may differ)
	Created bool
	Err     error
}

// Adopt registers a thread the client kept locally before the gateway kept
// threads. The caller has checked that the principal may use the session.
// A session already registered for this principal maps to that thread
// (first title wins), or ErrArchived when that thread is archived; one
// registered for another principal is ErrConflict. An id the principal already uses for another session gets
// newID() instead.
func (s *Store) Adopt(ctx context.Context, principalID, id, title string, auto bool, sessionKey string, newID func() string) (AdoptResult, int64, error) {
	res := AdoptResult{LocalID: id}
	if !ValidClientID(id) || sessionKey == "" {
		res.Err = ErrInvalid
		return res, 0, nil
	}
	assigned := id
	rev, _, err := s.change(ctx, principalID, func(tx *sql.Tx, now time.Time) (bool, error) {
		var holder, holderP string
		var holderArchived sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT id, principal, archived_at FROM threads WHERE session_key = ?`, sessionKey).Scan(&holder, &holderP, &holderArchived)
		switch {
		case err == nil && holderP == principalID && holderArchived.Valid:
			res.Err = ErrArchived // unarchive it instead
			return false, nil
		case err == nil && holderP == principalID:
			assigned = holder
			return false, nil
		case err == nil:
			res.Err = ErrConflict
			return false, nil
		case !errors.Is(err, sql.ErrNoRows):
			return false, err
		}
		if _, err := getThread(ctx, tx, principalID, id); err == nil {
			assigned = newID()
		} else if !errors.Is(err, ErrNotFound) {
			return false, err
		}
		n, err := openCount(ctx, tx, principalID)
		if err != nil {
			return false, err
		}
		if n >= MaxOpen {
			res.Err = ErrLimit
			return false, nil
		}
		pos, err := nextPosition(ctx, tx, principalID)
		if err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO threads (id, principal, session_key, title, title_auto, position,
			created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			assigned, principalID, sessionKey, title, boolInt(auto), pos, formatTime(now), formatTime(now)); err != nil {
			return false, err
		}
		res.Created = true
		return true, nil
	})
	if err != nil {
		return res, 0, err
	}
	if res.Err != nil {
		return res, rev, nil
	}
	res.Thread, err = s.Get(ctx, principalID, assigned)
	return res, rev, err
}

// update applies fn to one existing thread inside a change.
func (s *Store) update(ctx context.Context, principalID, id string, fn func(tx *sql.Tx, cur Thread, now time.Time) (bool, error)) (Thread, int64, bool, error) {
	rev, changed, err := s.change(ctx, principalID, func(tx *sql.Tx, now time.Time) (bool, error) {
		cur, err := getThread(ctx, tx, principalID, id)
		if err != nil {
			return false, err
		}
		return fn(tx, cur, now)
	})
	if err != nil {
		return Thread{}, 0, false, err
	}
	t, err := s.Get(ctx, principalID, id)
	return t, rev, changed, err
}

func exec(ctx context.Context, tx *sql.Tx, q string, args ...any) (bool, error) {
	_, err := tx.ExecContext(ctx, q, args...)
	return err == nil, err
}

// Rename sets a thread's title under the auto-title rule (AcceptRename).
// Main keeps its title.
func (s *Store) Rename(ctx context.Context, principalID, id, title string, auto bool) (Thread, int64, bool, error) {
	return s.update(ctx, principalID, id, func(tx *sql.Tx, cur Thread, now time.Time) (bool, error) {
		if cur.Main {
			return false, ErrMain
		}
		newTitle, newAuto, changed := AcceptRename(cur, title, auto)
		if !changed {
			return false, nil
		}
		return exec(ctx, tx, `UPDATE threads SET title = ?, title_auto = ?, updated_at = ? WHERE principal = ? AND id = ?`,
			newTitle, boolInt(newAuto), formatTime(now), principalID, id)
	})
}

// Archive closes a thread: it leaves the open list and, archived by the
// user (by = ArchivedByUser), starts its retention clock; archived by the
// gateway (ArchivedBySystem), it is kept. Main cannot be archived.
func (s *Store) Archive(ctx context.Context, principalID, id, by string) (Thread, int64, bool, error) {
	return s.update(ctx, principalID, id, func(tx *sql.Tx, cur Thread, now time.Time) (bool, error) {
		if cur.Main {
			return false, ErrMain
		}
		if cur.Archived() {
			return false, nil
		}
		if by != ArchivedByUser {
			by = ArchivedBySystem
		}
		if _, err := tx.ExecContext(ctx, `UPDATE threads SET archived_at = ?, archived_by = ?, updated_at = ? WHERE principal = ? AND id = ?`,
			formatTime(now), by, formatTime(now), principalID, id); err != nil {
			return false, err
		}
		return true, renumber(ctx, tx, principalID)
	})
}

// renumber makes the open threads' positions 1..n in their current order
// (Main stays 0), so positions stay contiguous after an archive.
func renumber(ctx context.Context, tx *sql.Tx, principalID string) error {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM threads WHERE principal = ? AND archived_at IS NULL AND main = 0
		ORDER BY position, created_at, id`, principalID)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for i, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE threads SET position = ? WHERE principal = ? AND id = ? AND position != ?`,
			i+1, principalID, id, i+1); err != nil {
			return err
		}
	}
	return nil
}

// Unarchive puts an archived thread back at the end of the open list,
// within the open-thread cap.
func (s *Store) Unarchive(ctx context.Context, principalID, id string) (Thread, int64, bool, error) {
	return s.update(ctx, principalID, id, func(tx *sql.Tx, cur Thread, now time.Time) (bool, error) {
		if !cur.Archived() {
			return false, nil
		}
		n, err := openCount(ctx, tx, principalID)
		if err != nil {
			return false, err
		}
		if n >= MaxOpen {
			return false, ErrLimit
		}
		pos, err := nextPosition(ctx, tx, principalID)
		if err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE threads SET archived_at = NULL, archived_by = NULL, position = ?, updated_at = ? WHERE principal = ? AND id = ?`,
			pos, formatTime(now), principalID, id); err != nil {
			return false, err
		}
		if err := clearDue(ctx, tx, principalID, cur.SessionKey); err != nil {
			return false, err
		}
		return true, renumber(ctx, tx, principalID)
	})
}

// SetKeep sets or clears a thread's keep flag (decision 10). Main is
// never pruned and has no flag.
func (s *Store) SetKeep(ctx context.Context, principalID, id string, keep bool) (Thread, int64, bool, error) {
	return s.update(ctx, principalID, id, func(tx *sql.Tx, cur Thread, now time.Time) (bool, error) {
		if cur.Main {
			return false, ErrMain
		}
		if !keep && cur.Archived() && !cur.UserArchived() {
			// unkeep of a thread the gateway archived opts it in to
			// retention, as if the user had archived it now: its
			// retention counts from now, like a re-archive.
			if err := clearDue(ctx, tx, principalID, cur.SessionKey); err != nil {
				return false, err
			}
			return exec(ctx, tx, `UPDATE threads SET keep = 0, archived_by = ?, archived_at = ?, updated_at = ? WHERE principal = ? AND id = ?`,
				ArchivedByUser, formatTime(now), formatTime(now), principalID, id)
		}
		if cur.Keep == keep {
			return false, nil
		}
		if keep {
			var n int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM threads WHERE principal = ? AND keep = 1`, principalID).Scan(&n); err != nil {
				return false, err
			}
			if n >= MaxKept {
				return false, ErrKeepCap
			}
		}
		if err := clearDue(ctx, tx, principalID, cur.SessionKey); err != nil {
			return false, err
		}
		return exec(ctx, tx, `UPDATE threads SET keep = ?, updated_at = ? WHERE principal = ? AND id = ?`,
			boolInt(keep), formatTime(now), principalID, id)
	})
}

// Stop-on-disconnect grace bounds (the gateway's defaultDisconnectGrace
// and maxDisconnectGrace).
const (
	DefaultGraceSeconds = 60
	MaxGraceSeconds     = 3600
)

// NormalizeGrace is the grace stored for a policy: 0 when off, the default
// for 0 or less, at most MaxGraceSeconds.
func NormalizeGrace(on bool, graceSeconds int) int {
	switch {
	case !on:
		return 0
	case graceSeconds <= 0:
		return DefaultGraceSeconds
	case graceSeconds > MaxGraceSeconds:
		return MaxGraceSeconds
	}
	return graceSeconds
}

// SetPolicy stores a thread's stop-on-disconnect policy (grace normalized
// by NormalizeGrace, so the row says what applies).
func (s *Store) SetPolicy(ctx context.Context, principalID, id string, on bool, graceSeconds int) (Thread, int64, bool, error) {
	graceSeconds = NormalizeGrace(on, graceSeconds)
	return s.update(ctx, principalID, id, func(tx *sql.Tx, cur Thread, now time.Time) (bool, error) {
		if cur.StopOnDisconnect == on && cur.GraceSeconds == graceSeconds {
			return false, nil
		}
		return exec(ctx, tx, `UPDATE threads SET stop_on_disconnect = ?, grace_seconds = ?, updated_at = ? WHERE principal = ? AND id = ?`,
			boolInt(on), graceSeconds, formatTime(now), principalID, id)
	})
}

// Reorder sets the open list's order (OrderOpen) and returns it.
func (s *Store) Reorder(ctx context.Context, principalID string, want []string) ([]string, int64, bool, error) {
	var order []string
	rev, changed, err := s.change(ctx, principalID, func(tx *sql.Tx, now time.Time) (bool, error) {
		cur, err := queryThreads(ctx, tx, `WHERE t.principal = ? AND t.archived_at IS NULL
			ORDER BY t.main DESC, t.position, t.created_at, t.id`, principalID)
		if err != nil {
			return false, err
		}
		order = OrderOpen(cur, want)
		pos := map[string]int{}
		for _, t := range cur {
			pos[t.ID] = t.Position
		}
		changed := false
		next := 0
		for _, id := range order {
			if id == MainID {
				continue
			}
			next++
			if pos[id] == next {
				continue
			}
			changed = true
			if _, err := tx.ExecContext(ctx, `UPDATE threads SET position = ?, updated_at = ? WHERE principal = ? AND id = ?`,
				next, formatTime(now), principalID, id); err != nil {
				return false, err
			}
		}
		return changed, nil
	})
	return order, rev, changed, err
}

// BumpEpoch starts a new transcript epoch for the thread on sessionKey (its
// messages were cleared or compacted). found is false when no thread maps
// to the session.
func (s *Store) BumpEpoch(ctx context.Context, sessionKey string) (Thread, int64, bool, error) {
	t, err := s.BySession(ctx, sessionKey)
	if errors.Is(err, ErrNotFound) {
		return Thread{}, 0, false, nil
	}
	if err != nil {
		return Thread{}, 0, false, err
	}
	t, rev, _, err := s.update(ctx, t.Principal, t.ID, func(tx *sql.Tx, cur Thread, now time.Time) (bool, error) {
		return exec(ctx, tx, `UPDATE threads SET epoch = epoch + 1, updated_at = ? WHERE principal = ? AND id = ?`,
			formatTime(now), cur.Principal, cur.ID)
	})
	return t, rev, err == nil, err
}

// Remove deletes a thread row only (its session is gone already).
func (s *Store) Remove(ctx context.Context, principalID, id string) (int64, error) {
	rev, _, err := s.change(ctx, principalID, func(tx *sql.Tx, _ time.Time) (bool, error) {
		r, err := tx.ExecContext(ctx, `DELETE FROM threads WHERE principal = ? AND id = ?`, principalID, id)
		if err != nil {
			return false, err
		}
		n, _ := r.RowsAffected()
		return n > 0, nil
	})
	return rev, err
}

// SessionDeleter deletes one session and every row keyed by it inside tx
// (sessions.DeleteSessionTx plus the session surface and dead letters).
type SessionDeleter func(ctx context.Context, tx *sql.Tx, sessionKey string) error

// Delete removes one of the principal's threads (never Main) with its
// session (deleteSession, in the same transaction) and everything kept
// of it: its memo row (text, evidence notes, progress, media ids) and its
// thread_due record. The same transaction queues in thread_outbox the
// search.db purge of the session, the removal of the memo's Brain copy
// and audit (nil: none), so a crash loses none of them (DrainOutbox). It
// returns the removed thread, the new revision and how many memos went.
func (s *Store) Delete(ctx context.Context, principalID, id string, deleteSession SessionDeleter, audit map[string]any) (Thread, int64, int, error) {
	var gone Thread
	memos := 0
	rev, _, err := s.change(ctx, principalID, func(tx *sql.Tx, now time.Time) (bool, error) {
		cur, err := getThread(ctx, tx, principalID, id)
		if err != nil {
			return false, err
		}
		if cur.Main {
			return false, ErrMain
		}
		gone = cur
		if _, err := tx.ExecContext(ctx, `DELETE FROM threads WHERE principal = ? AND id = ?`, principalID, id); err != nil {
			return false, err
		}
		if !cur.SessionGone && deleteSession != nil {
			if err := deleteSession(ctx, tx, cur.SessionKey); err != nil {
				return false, err
			}
		}
		memoID := MemoID(principalID, cur.SessionKey)
		res, err := tx.ExecContext(ctx, `DELETE FROM thread_memos WHERE principal = ? AND session_key = ?`, principalID, cur.SessionKey)
		if err != nil {
			return false, err
		}
		n, _ := res.RowsAffected()
		memos = int(n)
		if err := clearDue(ctx, tx, principalID, cur.SessionKey); err != nil {
			return false, err
		}
		if audit != nil {
			audit["principal"], audit["thread"], audit["session_key"], audit["memos"] = principalID, cur.ID, cur.SessionKey, memos
			if err := enqueueAudit(ctx, tx, principalID, audit, now); err != nil {
				return false, err
			}
		}
		if err := enqueue(ctx, tx, OutboxPurge, principalID, cur.SessionKey, "", now); err != nil {
			return false, err
		}
		if memos == 0 {
			return true, nil
		}
		// By the deterministic key: also a copy whose key was never recorded.
		return true, enqueue(ctx, tx, OutboxBrainDelete, principalID, memoID, "", now)
	})
	return gone, rev, memos, err
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// isUniqueViolation recognizes SQLite's UNIQUE constraint error by text
// (the driver is not imported here).
func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
