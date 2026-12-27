package focus

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Row is a person's timer as stored (focus_timers, migration 34). Rev 0
// means there is none yet.
type Row struct {
	Principal string
	Rev       int64
	State     State
	// ActedAt is when it was last changed, ms since 1970, and By the
	// install that did it: that device rings at the end.
	ActedAt int64
	By      string
	// OpID is the change that made this revision, so one sent twice (its
	// answer was lost) is applied once.
	OpID string
	// AlertedEnd is the end the person was already told about.
	AlertedEnd int64
}

// Update is one change by one device.
type Update struct {
	OpID     string
	BaseRev  int64
	ActedAt  int64
	DeviceID string
	// CountOnly raises the day's count and changes nothing else: a device
	// that finished a session while it was away, and then found that the
	// timer had moved on.
	CountOnly bool
	State     State
}

// ErrConflict: the change was made from an older revision.
var ErrConflict = errors.New("the timer has changed since")

// Store keeps the timers in gateway.db.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// NewStore wraps db (migration 34 applied). now is time.Now when nil.
func NewStore(db *sql.DB, now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	return &Store{db: db, now: now}
}

type querier interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

func read(ctx context.Context, q querier, where string, args ...any) ([]Row, error) {
	rows, err := q.QueryContext(ctx, `SELECT principal, rev, state, acted_at, by_device, op_id, alerted_end FROM focus_timers `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Row
	for rows.Next() {
		var r Row
		var state string
		if err := rows.Scan(&r.Principal, &r.Rev, &state, &r.ActedAt, &r.By, &r.OpID, &r.AlertedEnd); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(state), &r.State); err != nil {
			return nil, fmt.Errorf("focus_timers: state: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Get returns the principal's timer (Rev 0 when there is none).
func (s *Store) Get(ctx context.Context, principal string) (Row, error) {
	rows, err := read(ctx, s.db, `WHERE principal = ?`, principal)
	if err != nil || len(rows) == 0 {
		return Row{Principal: principal}, err
	}
	return rows[0], nil
}

// All lists every timer.
func (s *Store) All(ctx context.Context) ([]Row, error) { return read(ctx, s.db, ``) }

// Apply makes the change when it was made from the current revision. It
// returns the row before and after; with ErrConflict both are the current
// one. A change already applied, or a count that is no higher, leaves the
// revision as it is.
func (s *Store) Apply(ctx context.Context, principal string, u Update) (before, after Row, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Row{}, Row{}, err
	}
	defer tx.Rollback()
	rows, err := read(ctx, tx, `WHERE principal = ?`, principal)
	if err != nil {
		return Row{}, Row{}, err
	}
	old := Row{Principal: principal}
	if len(rows) > 0 {
		old = rows[0]
	}
	if old.Rev > 0 && u.OpID == old.OpID {
		return old, old, nil
	}
	if u.BaseRev != old.Rev || (u.CountOnly && old.Rev == 0) {
		return old, old, ErrConflict
	}
	next := old
	next.Rev++
	next.OpID = u.OpID
	merged := u.State.mergeCount(old.State)
	if u.CountOnly {
		if merged.Day == old.State.Day && merged.Completed == old.State.Completed {
			return old, old, nil
		}
		next.State.Day, next.State.Completed = merged.Day, merged.Completed
	} else {
		if old.Rev > 0 {
			next.State = merged
		} else {
			next.State = u.State
		}
		// Never in the future, and after the change it was made from.
		next.ActedAt = max(min(u.ActedAt, s.now().UnixMilli()), old.ActedAt+1)
		next.By = u.DeviceID
	}
	raw, err := json.Marshal(next.State)
	if err != nil {
		return Row{}, Row{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO focus_timers (principal, rev, state, acted_at, by_device, op_id, alerted_end, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(principal) DO UPDATE SET rev = excluded.rev, state = excluded.state, acted_at = excluded.acted_at,
		by_device = excluded.by_device, op_id = excluded.op_id, updated_at = excluded.updated_at`,
		principal, next.Rev, string(raw), next.ActedAt, next.By, next.OpID, next.AlertedEnd,
		s.now().UnixMilli()); err != nil {
		return Row{}, Row{}, err
	}
	if err := tx.Commit(); err != nil {
		return Row{}, Row{}, err
	}
	return old, next, nil
}

// MarkAlerted notes that the person was told of the end at endsAt. False
// when the timer changed since rev, or they were told already.
func (s *Store) MarkAlerted(ctx context.Context, principal string, rev, endsAt int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE focus_timers SET alerted_end = ? WHERE principal = ? AND rev = ? AND alerted_end <> ?`,
		endsAt, principal, rev, endsAt)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}
