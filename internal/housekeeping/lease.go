package housekeeping

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"time"
)

// LeaseName is the one lease every housekeeping run takes: the in-process
// scheduler and `conduit maintenance run` never run at the same time.
const LeaseName = "housekeeping"

// LeaseTTL is how long a lease lives without renewal. A holder renews every
// LeaseTTL/3, so a crashed holder frees it within LeaseTTL.
const LeaseTTL = 10 * time.Minute

// LeaseInfo is the current holder of a lease.
type LeaseInfo struct {
	Holder   string    `json:"holder"`
	Acquired time.Time `json:"acquired"`
	Expires  time.Time `json:"expires"`
}

// ErrLeaseHeld is returned when another holder has the lease.
var ErrLeaseHeld = errors.New("housekeeping: lease held")

// LeaseHeldError names the holder.
type LeaseHeldError struct{ Info LeaseInfo }

func (e *LeaseHeldError) Error() string {
	return fmt.Sprintf("housekeeping lease held by %s until %s", e.Info.Holder, e.Info.Expires.UTC().Format(time.RFC3339))
}

func (e *LeaseHeldError) Unwrap() error { return ErrLeaseHeld }

// Lease is a named, expiring lock shared between processes.
type Lease interface {
	// Acquire takes the lease for holder until now+ttl when it is free,
	// expired or already holder's; otherwise it returns a *LeaseHeldError.
	Acquire(ctx context.Context, holder string, now time.Time, ttl time.Duration) error
	// Renew extends holder's lease; it fails when holder lost it.
	Renew(ctx context.Context, holder string, now time.Time, ttl time.Duration) error
	// Release frees holder's lease (no-op when not held by holder).
	Release(ctx context.Context, holder string) error
	// Current returns the holder, or nil when the lease is free or expired.
	Current(ctx context.Context, now time.Time) (*LeaseInfo, error)
}

// HolderID names this process: "<kind>:<host>:<pid>:<random>". The random
// part keeps two processes apart that share a host name and pid (two
// containers on one volume, a pid reused after a crash).
func HolderID(kind string) string {
	host, _ := os.Hostname()
	if host == "" {
		host = "unknown"
	}
	var b [4]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%s:%s:%d:%s", kind, host, os.Getpid(), hex.EncodeToString(b[:]))
}

// WaiterSuffix names the waiter row: a CLI run waiting for the lease writes
// (LeaseName+WaiterSuffix, its holder id, expiry) so the in-process
// scheduler stops between tasks and lets it in.
const WaiterSuffix = ".waiter"

// Waiters is implemented by leases that can record a waiting holder.
type Waiters interface {
	// MarkWaiting records holder as waiting, as of now, until the given
	// time.
	MarkWaiting(ctx context.Context, holder string, now, until time.Time) error
	// ClearWaiting removes holder's waiting record.
	ClearWaiting(ctx context.Context, holder string) error
	// Waiting returns the live waiter, or nil.
	Waiting(ctx context.Context, now time.Time) (*LeaseInfo, error)
}

// SQLLease is a lease row in housekeeping_lease (gateway.db). Acquisition is
// one UPSERT whose UPDATE applies only when the row is expired or already
// ours, so two processes racing for it cannot both win: SQLite serializes
// the writes and the loser's statement changes no row.
type SQLLease struct {
	db   *sql.DB
	name string
}

// NewSQLLease returns the lease named name over db (EnsureSchema first).
func NewSQLLease(db *sql.DB, name string) *SQLLease { return &SQLLease{db: db, name: name} }

func (l *SQLLease) Acquire(ctx context.Context, holder string, now time.Time, ttl time.Duration) error {
	res, err := l.db.ExecContext(ctx, `INSERT INTO housekeeping_lease (name, holder, acquired_ns, expires_ns)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET
			holder = excluded.holder,
			acquired_ns = CASE WHEN housekeeping_lease.holder = excluded.holder
				THEN housekeeping_lease.acquired_ns ELSE excluded.acquired_ns END,
			expires_ns = excluded.expires_ns
		WHERE housekeeping_lease.expires_ns <= excluded.acquired_ns OR housekeeping_lease.holder = excluded.holder`,
		l.name, holder, now.UnixNano(), now.Add(ttl).UnixNano())
	if err != nil {
		return fmt.Errorf("acquire housekeeping lease: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 1 {
		return nil
	}
	cur, err := l.Current(ctx, now)
	if err != nil {
		return err
	}
	if cur == nil {
		// Freed between the two statements: let the caller retry.
		return &LeaseHeldError{Info: LeaseInfo{Holder: "(just released)", Expires: now}}
	}
	return &LeaseHeldError{Info: *cur}
}

func (l *SQLLease) Renew(ctx context.Context, holder string, now time.Time, ttl time.Duration) error {
	res, err := l.db.ExecContext(ctx, `UPDATE housekeeping_lease SET expires_ns = ?
		WHERE name = ? AND holder = ? AND expires_ns > ?`,
		now.Add(ttl).UnixNano(), l.name, holder, now.UnixNano())
	if err != nil {
		return fmt.Errorf("renew housekeeping lease: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("renew housekeeping lease: %w (lost by %s)", ErrLeaseHeld, holder)
	}
	return nil
}

func (l *SQLLease) Release(ctx context.Context, holder string) error {
	_, err := l.db.ExecContext(ctx, `DELETE FROM housekeeping_lease WHERE name = ? AND holder = ?`, l.name, holder)
	return err
}

func (l *SQLLease) Current(ctx context.Context, now time.Time) (*LeaseInfo, error) {
	var (
		holder   string
		acq, exp int64
	)
	err := l.db.QueryRowContext(ctx, `SELECT holder, acquired_ns, expires_ns FROM housekeeping_lease WHERE name = ?`, l.name).
		Scan(&holder, &acq, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if exp <= now.UnixNano() {
		return nil, nil
	}
	return &LeaseInfo{Holder: holder, Acquired: time.Unix(0, acq).UTC(), Expires: time.Unix(0, exp).UTC()}, nil
}

// MarkWaiting writes the waiter row (one waiter at a time: the newest).
func (l *SQLLease) MarkWaiting(ctx context.Context, holder string, now, until time.Time) error {
	_, err := l.db.ExecContext(ctx, `INSERT INTO housekeeping_lease (name, holder, acquired_ns, expires_ns)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET holder = excluded.holder, acquired_ns = excluded.acquired_ns, expires_ns = excluded.expires_ns`,
		l.name+WaiterSuffix, holder, now.UnixNano(), until.UnixNano())
	return err
}

// ClearWaiting removes holder's waiter row.
func (l *SQLLease) ClearWaiting(ctx context.Context, holder string) error {
	_, err := l.db.ExecContext(ctx, `DELETE FROM housekeeping_lease WHERE name = ? AND holder = ?`, l.name+WaiterSuffix, holder)
	return err
}

// Waiting returns the live waiter, or nil.
func (l *SQLLease) Waiting(ctx context.Context, now time.Time) (*LeaseInfo, error) {
	return (&SQLLease{db: l.db, name: l.name + WaiterSuffix}).Current(ctx, now)
}

// waiterTTL is how far ahead a waiter row reaches: the lease's TTL plus
// five minutes, refreshed on every poll. A killed CLI run therefore makes
// the scheduler yield for at most this long, not for its whole wait.
func waiterTTL(ttl time.Duration) time.Duration { return ttl + 5*time.Minute }

// AcquireWait retries Acquire every poll until it succeeds, wait elapses or
// ctx ends. wait <= 0 tries once. While it waits, a lease that implements
// Waiters records holder as waiting (refreshed every poll, reaching at most
// waiterTTL ahead), so an in-process scheduler holding the lease stops
// between tasks and releases it.
func AcquireWait(ctx context.Context, l Lease, holder string, ttl, wait, poll time.Duration, now func() time.Time) error {
	deadline := now().Add(wait)
	w, canWait := l.(Waiters)
	marked := false
	defer func() {
		if marked {
			cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = w.ClearWaiting(cctx, holder)
		}
	}()
	for {
		err := l.Acquire(ctx, holder, now(), ttl)
		if err == nil || !errors.Is(err, ErrLeaseHeld) || wait <= 0 || !now().Before(deadline) {
			return err
		}
		if canWait {
			t := now()
			until := t.Add(waiterTTL(ttl))
			if until.After(deadline) {
				until = deadline
			}
			if w.MarkWaiting(ctx, holder, t, until) == nil {
				marked = true
			}
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
