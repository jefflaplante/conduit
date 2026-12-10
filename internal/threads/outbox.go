package threads

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// The outbox (table thread_outbox, migration 23) holds the work a
// deletion leaves to do outside its gateway.db transaction: the search.db
// purge of a deleted session, the Brain copy of a memo, the removal of a
// deleted memo's Brain copy, and audit lines. The deleting transaction
// queues them, so a crash or a failure loses none; DrainOutbox does them
// and removes each row only once it is done. The rows are independent of
// the memo rows: deleting a memo never drops a pending purge.

// Outbox kinds.
const (
	OutboxPurge       = "purge"        // ref: session key whose search.db rows to purge
	OutboxBrainWrite  = "brain_write"  // ref: memo id to copy to its principal's Brain
	OutboxBrainDelete = "brain_delete" // ref: memo id whose Brain copy to remove (deterministic key)
	OutboxAudit       = "audit"        // payload: the audit event (JSON)
)

// OutboxItem is one queued piece of work.
type OutboxItem struct {
	ID        int64
	Kind      string
	Principal string
	Ref       string
	Payload   string
	Attempts  int
	CreatedAt time.Time
}

func enqueue(ctx context.Context, x execer, kind, principalID, ref, payload string, now time.Time) error {
	_, err := x.ExecContext(ctx, `INSERT INTO thread_outbox (kind, principal, ref, payload, created_at) VALUES (?, ?, ?, ?, ?)`,
		kind, principalID, ref, payload, formatTime(now))
	return err
}

func enqueueAudit(ctx context.Context, x execer, principalID string, ev map[string]any, now time.Time) error {
	ev["queued_at"] = now.UTC().Format(time.RFC3339Nano)
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	return enqueue(ctx, x, OutboxAudit, principalID, "", string(b), now)
}

// Outbox returns the queued work, oldest first.
func (s *Store) Outbox(ctx context.Context) ([]OutboxItem, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, kind, principal, ref, payload, attempts, created_at FROM thread_outbox ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []OutboxItem
	for rows.Next() {
		var it OutboxItem
		var at string
		if err := rows.Scan(&it.ID, &it.Kind, &it.Principal, &it.Ref, &it.Payload, &it.Attempts, &at); err != nil {
			return nil, err
		}
		it.CreatedAt = parseTime(at)
		out = append(out, it)
	}
	return out, rows.Err()
}

// OutboxHandlers do the queued work. A nil handler leaves its kind queued
// (the CLI has no Brain writer; the gateway does it later).
type OutboxHandlers struct {
	Purge       func(ctx context.Context, sessionKey string) error
	BrainWrite  func(ctx context.Context, m Memo) error // ErrNoBrain counts as done
	BrainDelete func(ctx context.Context, principalID, key string) error
	Audit       func(ev map[string]any) error
}

// OutboxResult counts one drain.
type OutboxResult struct {
	Done, Purged, Failed, Left int
}

// DrainOutbox does every queued item it has a handler for, oldest first,
// and removes the ones done. Failures stay queued for the next drain.
func (s *Store) DrainOutbox(ctx context.Context, h OutboxHandlers) (OutboxResult, error) {
	s.drainMu.Lock()
	defer s.drainMu.Unlock()
	var res OutboxResult
	items, err := s.Outbox(ctx)
	if err != nil {
		return res, err
	}
	for _, it := range items {
		if ctx.Err() != nil {
			res.Left++
			continue
		}
		done, err := s.doOutbox(ctx, it, h)
		switch {
		case err != nil:
			res.Failed++
			_, _ = s.db.ExecContext(context.WithoutCancel(ctx), `UPDATE thread_outbox SET attempts = attempts + 1 WHERE id = ?`, it.ID)
			continue
		case !done:
			res.Left++
			continue
		}
		if _, err := s.db.ExecContext(context.WithoutCancel(ctx), `DELETE FROM thread_outbox WHERE id = ?`, it.ID); err != nil {
			return res, err
		}
		res.Done++
		if it.Kind == OutboxPurge {
			res.Purged++
		}
	}
	return res, nil
}

// doOutbox does one item: done reports whether its row may go.
func (s *Store) doOutbox(ctx context.Context, it OutboxItem, h OutboxHandlers) (bool, error) {
	switch it.Kind {
	case OutboxPurge:
		if h.Purge == nil {
			return false, nil
		}
		return true, h.Purge(ctx, it.Ref)
	case OutboxAudit:
		if h.Audit == nil {
			return false, nil
		}
		var ev map[string]any
		if err := json.Unmarshal([]byte(it.Payload), &ev); err != nil {
			return true, nil // unreadable: nothing to retry
		}
		return true, h.Audit(ev)
	case OutboxBrainDelete:
		if h.BrainDelete == nil {
			return false, nil
		}
		return true, h.BrainDelete(ctx, it.Principal, MemoBrainKey(it.Ref))
	case OutboxBrainWrite:
		if h.BrainWrite == nil {
			return false, nil
		}
		m, err := s.Memo(ctx, it.Principal, it.Ref)
		if errors.Is(err, ErrNotFound) || err == nil && m.State != MemoDeleted {
			return true, nil // the memo is gone (its deletion queued the Brain removal) or not of a deleted thread
		}
		if err != nil {
			return false, err
		}
		key := MemoBrainKey(m.ID)
		if err := h.BrainWrite(ctx, m); errors.Is(err, ErrNoBrain) {
			return true, nil
		} else if err != nil {
			return false, err
		}
		if err := s.SetMemoBrainKey(ctx, m.Principal, m.ID, key); err != nil {
			return false, err
		}
		if _, err := s.Memo(ctx, m.Principal, m.ID); errors.Is(err, ErrNotFound) && h.BrainDelete != nil {
			// Deleted between the read and the copy: take the copy too.
			return true, h.BrainDelete(ctx, m.Principal, key)
		}
		return true, nil
	}
	return true, nil // unknown kind: drop
}

// DeleteMemo deletes one of principalID's memos in one transaction: the
// row (text, notes, progress, media ids) goes, and the removal of its
// Brain copy and audit (nil: none) are queued in the outbox; a pending
// search purge of its session is a separate outbox row and stays. A memo
// of a thread that still exists only means a new memo is needed before
// that thread can be deleted.
func (s *Store) DeleteMemo(ctx context.Context, principalID, id string, audit map[string]any) (Memo, error) {
	var m Memo
	_, err := s.inTx(ctx, func(tx *sql.Tx, now time.Time) error {
		var err error
		if m, err = memoIn(ctx, tx, principalID, id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM thread_memos WHERE principal = ? AND id = ?`, principalID, id); err != nil {
			return err
		}
		if audit != nil {
			audit["memo"], audit["principal"], audit["thread"] = m.ID, m.Principal, m.ThreadID
			if err := enqueueAudit(ctx, tx, principalID, audit, now); err != nil {
				return err
			}
		}
		return enqueue(ctx, tx, OutboxBrainDelete, principalID, id, "", now)
	})
	return m, err
}

// inTx runs fn in one transaction at the store's time.
func (s *Store) inTx(ctx context.Context, fn func(tx *sql.Tx, now time.Time) error) (time.Time, error) {
	now := s.now()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return now, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx, now); err != nil {
		return now, err
	}
	return now, tx.Commit()
}
