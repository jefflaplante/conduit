package threads

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"
)

// Retention evaluates due-ness and grace against a TRUSTED time, never the
// raw wall clock (review of PR #68, H2). The trusted time is persisted
// (thread_retention_meta) and advances only:
//   - within a process, by the monotonic time elapsed since its last run
//     there (a wall clock that jumps or is set wrong moves nothing);
//   - across a restart, by the wall-clock gap since the last trusted
//     reading, at most RestartCredit; a gap over MaxClockJump (a long
//     downtime, or a wall clock set ahead) earns that credit at most once
//     per DueGrace of wall time, so a crash loop cannot run the trusted
//     time ahead. A wall clock stepped ahead by less than MaxClockJump
//     can therefore move deletions earlier by at most RestartCredit;
//   - by the owner's `conduit thread retention accept-clock`, to the wall
//     clock.
//
// A run whose wall clock is behind the trusted time (minus ClockSkew), or
// ahead of it by more than MaxClockJump, is an anomaly: deletion is
// suspended (verbatim memos may still be prepared, no model calls), every
// thread_due record is cleared so the grace is measured again, and the
// wall time is not recorded. A ClockJump is remembered (clock_anomaly in
// thread_retention_meta): until the owner's accept-clock, restarts earn
// no credit and every reading reports it, so the trusted time never
// converges onto a wall clock that is wrong (it still advances with the
// monotonic clock within a process). A gateway down for longer than
// MaxClockJump therefore needs accept-clock before anything is deleted.
// ClockBehind clears by itself once the wall clock passes the trusted
// time again (a slow clock cannot make anything deletable sooner).

// Clock bounds.
const (
	MaxClockJump  = 48 * time.Hour
	ClockSkew     = 5 * time.Minute
	RestartCredit = 36 * time.Hour
	// EnableGrace: nothing is deleted until this long after deletion was
	// enabled (threads.deletion changed from off), and no thread with a
	// summary memo until this long after summaries were enabled
	// (threads.deletion changed to on).
	EnableGrace = 14 * 24 * time.Hour
	// Summary review (threads.summary_review_days): a summary memo is
	// ready this long before its thread may be deleted.
	DefaultSummaryReview = 7 * 24 * time.Hour
	MinSummaryReview     = 24 * time.Hour
)

// Clock anomalies.
const (
	ClockBehind    = "clock_behind"
	ClockJump      = "clock_jump"
	ClockUntrusted = "clock_untrusted" // a read-only reading with no trusted time yet
)

// thread_retention_meta names.
const (
	metaTrusted   = "trusted_at"
	metaWall      = "trusted_wall_at"
	metaCredit    = "restart_credit_at"
	metaMode      = "deletion_mode"
	metaEnabledAt = "deletion_enabled_at"
	// summaries_enabled_at: when threads.deletion became on (summary
	// memos, which lose detail, may lead to deletion).
	metaSummaryEnabledAt = "summaries_enabled_at"
	// clock_anomaly: a ClockJump seen and not yet accepted.
	metaAnomaly = "clock_anomaly"
)

func metaString(ctx context.Context, q querier, name string) (string, error) {
	var v string
	err := q.QueryRowContext(ctx, `SELECT value FROM thread_retention_meta WHERE name = ?`, name).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func metaTime(ctx context.Context, q querier, name string) (time.Time, error) {
	v, err := metaString(ctx, q, name)
	return parseTime(v), err
}

func setMeta(ctx context.Context, x execer, name, value string) error {
	_, err := x.ExecContext(ctx, `INSERT INTO thread_retention_meta (name, value) VALUES (?, ?)
		ON CONFLICT(name) DO UPDATE SET value = excluded.value`, name, value)
	return err
}

// ClockReading is one reading of the trusted clock.
type ClockReading struct {
	Trusted time.Time
	Wall    time.Time
	Anomaly string // "" or ClockBehind, ClockJump, ClockUntrusted
}

// TrustedClock reads and advances the trusted time. One per process.
type TrustedClock struct {
	Store *Store
	Wall  func() time.Time     // the wall clock (time.Now)
	Mono  func() time.Duration // monotonic time since an arbitrary start in this process
	// ReadOnly readers (the CLI) never advance or record anything: they
	// get the stored trusted time.
	ReadOnly bool

	mu          sync.Mutex
	have        bool
	lastMono    time.Duration
	lastTrusted time.Time
}

// NewTrustedClock returns a clock over st using the system clocks.
func NewTrustedClock(st *Store) *TrustedClock {
	start := time.Now()
	return &TrustedClock{Store: st, Wall: time.Now, Mono: func() time.Duration { return time.Since(start) }}
}

// Read returns the trusted time now, advancing and recording it.
func (c *TrustedClock) Read(ctx context.Context) (ClockReading, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	db := c.Store.db
	wall := c.Wall()
	r := ClockReading{Wall: wall}
	stored, err := metaTime(ctx, db, metaTrusted)
	if err != nil {
		return r, err
	}
	persisted, err := metaString(ctx, db, metaAnomaly)
	if err != nil {
		return r, err
	}
	if c.ReadOnly {
		r.Trusted = stored
		switch {
		case persisted != "" && !stored.IsZero():
			r.Anomaly = persisted
		case stored.IsZero():
			r.Trusted, r.Anomaly = wall, ClockUntrusted
		case wall.Before(stored.Add(-ClockSkew)):
			r.Anomaly = ClockBehind
		case wall.Sub(stored) > MaxClockJump:
			r.Anomaly = ClockJump
		}
		return r, nil
	}
	mono := c.Mono()
	if stored.IsZero() {
		// The very first reading trusts the wall clock (deletion still
		// waits EnableGrace and DueGrace from here).
		r.Trusted = wall
		return r, c.record(ctx, wall, wall, wall, mono)
	}
	cand := stored
	credit := time.Time{}
	switch {
	case c.have:
		cand = c.lastTrusted.Add(mono - c.lastMono)
	case persisted != "":
		// An unaccepted jump: no restart credit (the wall clock is not
		// trusted for elapsed time).
	default:
		lastWall, err := metaTime(ctx, db, metaWall)
		if err != nil {
			return r, err
		}
		credited, err := metaTime(ctx, db, metaCredit)
		if err != nil {
			return r, err
		}
		gap := wall.Sub(lastWall)
		if gap > 0 && (gap <= MaxClockJump || credited.IsZero() || wall.Sub(credited) >= DueGrace) {
			cand = stored.Add(min(gap, RestartCredit))
			if gap > MaxClockJump {
				credit = wall
			}
		}
	}
	if cand.Before(stored) {
		cand = stored
	}
	r.Trusted = cand
	switch {
	case persisted != "":
		r.Anomaly = persisted
	case wall.Before(stored.Add(-ClockSkew)):
		r.Anomaly = ClockBehind
	case wall.Sub(cand) > MaxClockJump:
		r.Anomaly = ClockJump
	}
	if r.Anomaly != "" {
		// Suspend: forget every due record, keep the wall time unrecorded,
		// and remember a jump until accept-clock.
		if err := clearAllDue(ctx, db); err != nil {
			return r, err
		}
		if r.Anomaly == ClockJump && persisted == "" {
			if err := setMeta(ctx, db, metaAnomaly, ClockJump); err != nil {
				return r, err
			}
		}
		return r, c.record(ctx, cand, time.Time{}, credit, mono)
	}
	return r, c.record(ctx, cand, wall, credit, mono)
}

// Now is the trusted time without reading or recording anything: this
// process's last reading advanced by the monotonic time since, else the
// stored trusted time, else the wall clock (nothing trusted yet). For
// display and for the memo spend day.
func (c *TrustedClock) Now() time.Time {
	c.mu.Lock()
	have, lastMono, lastTrusted := c.have, c.lastMono, c.lastTrusted
	c.mu.Unlock()
	if have && c.Mono != nil {
		return lastTrusted.Add(c.Mono() - lastMono)
	}
	if c.Store != nil {
		if t, err := metaTime(context.Background(), c.Store.db, metaTrusted); err == nil && !t.IsZero() {
			return t
		}
	}
	return c.Wall()
}

// record persists the trusted time (and the wall time and restart credit
// when set) and remembers this process's reading.
func (c *TrustedClock) record(ctx context.Context, trusted, wall, credit time.Time, mono time.Duration) error {
	db := c.Store.db
	if err := setMeta(ctx, db, metaTrusted, formatTime(trusted)); err != nil {
		return err
	}
	if !wall.IsZero() {
		if err := setMeta(ctx, db, metaWall, formatTime(wall)); err != nil {
			return err
		}
	}
	if !credit.IsZero() {
		if err := setMeta(ctx, db, metaCredit, formatTime(credit)); err != nil {
			return err
		}
	}
	c.have, c.lastMono, c.lastTrusted = true, mono, trusted
	return nil
}

// AcceptClock makes the wall clock the trusted time (the owner's
// `conduit thread retention accept-clock`) and clears every due record,
// so the grace is measured again from now.
func (s *Store) AcceptClock(ctx context.Context, wall time.Time) error {
	for _, kv := range [][2]string{{metaTrusted, formatTime(wall)}, {metaWall, formatTime(wall)}, {metaCredit, formatTime(wall)}, {metaAnomaly, ""}} {
		if err := setMeta(ctx, s.db, kv[0], kv[1]); err != nil {
			return err
		}
	}
	return clearAllDue(ctx, s.db)
}

// RetentionStatus is what the CLI and thread_settings show of retention.
type RetentionStatus struct {
	Trusted            time.Time // the stored trusted time
	Wall               time.Time // the wall time it was recorded with
	Mode               string    // the deletion mode last applied
	EnabledAt          time.Time // when deletion was enabled
	SummariesEnabledAt time.Time // when deletion with summaries was enabled
	Anomaly            string    // an unaccepted ClockJump, else ""
}

// RetentionStatus returns the stored retention state.
func (s *Store) RetentionStatus(ctx context.Context) (RetentionStatus, error) {
	var st RetentionStatus
	var err error
	for _, f := range []struct {
		name string
		t    *time.Time
	}{{metaTrusted, &st.Trusted}, {metaWall, &st.Wall}, {metaEnabledAt, &st.EnabledAt}, {metaSummaryEnabledAt, &st.SummariesEnabledAt}} {
		if *f.t, err = metaTime(ctx, s.db, f.name); err != nil {
			return st, err
		}
	}
	if st.Mode, err = metaString(ctx, s.db, metaMode); err != nil {
		return st, err
	}
	st.Anomaly, err = metaString(ctx, s.db, metaAnomaly)
	return st, err
}

func clearAllDue(ctx context.Context, x execer) error {
	_, err := x.ExecContext(ctx, `DELETE FROM thread_due`)
	return err
}

// ApplyDeletionMode records the configured deletion mode at trusted time
// now and returns when deletion was enabled (zero while it is off). A
// change from off (or the first start with deletion enabled) records now
// as the enable time and clears every due record, so nothing is deleted
// before now + EnableGrace and the two-phase grace starts again. A change
// to on from anything else also records now as the time summaries were
// enabled: a thread whose memo is a summary waits EnableGrace from then.
func (s *Store) ApplyDeletionMode(ctx context.Context, mode string, now time.Time) (time.Time, error) {
	prev, err := metaString(ctx, s.db, metaMode)
	if err != nil {
		return time.Time{}, err
	}
	if mode != DeletionVerbatim && mode != DeletionOn {
		mode = DeletionOff
	}
	if mode != prev {
		if err := setMeta(ctx, s.db, metaMode, mode); err != nil {
			return time.Time{}, err
		}
		if mode != DeletionOff && (prev == "" || prev == DeletionOff) {
			if err := setMeta(ctx, s.db, metaEnabledAt, formatTime(now)); err != nil {
				return time.Time{}, err
			}
			if err := clearAllDue(ctx, s.db); err != nil {
				return time.Time{}, err
			}
		}
		if mode == DeletionOn {
			if err := setMeta(ctx, s.db, metaSummaryEnabledAt, formatTime(now)); err != nil {
				return time.Time{}, err
			}
		}
	}
	if mode == DeletionOff {
		return time.Time{}, nil
	}
	return metaTime(ctx, s.db, metaEnabledAt)
}
