package threads

import (
	"fmt"
	"time"
)

// Retention of archived threads (owner decisions 1, 9, 10, 11).
//
// An archived thread is due for pruning RetentionDays after archived_at,
// where RetentionDays is the principal's own choice (thread_settings) or,
// before they choose, the configured default; a member's value is bounded by
// the configured member maximum. Forever (0) and the keep flag exempt a
// thread. Main is never archived and so never due.
//
// Deletion of a due thread waits for its memo (decision 8). This package
// decides only what is due; whether a due thread may be deleted is the
// caller's MemoGate, and until memos exist every due thread is reported as
// waiting for its summary and nothing is deleted.

// Forever is the retention value that keeps archived threads indefinitely.
const Forever = 0

// DefaultRetentionDays is the default when the config does not set one.
const DefaultRetentionDays = 90

// RetentionChoices are the values a client may pick, in days (Forever = 0).
var RetentionChoices = []int{7, 30, 90, 180, 365, Forever}

// ValidRetention reports whether days is one of RetentionChoices.
func ValidRetention(days int) bool {
	for _, c := range RetentionChoices {
		if c == days {
			return true
		}
	}
	return false
}

// RetentionPolicy is the configured part of retention.
type RetentionPolicy struct {
	// DefaultDays applies to a principal who has not chosen (0 = forever).
	DefaultDays int
	// MemberMaxDays bounds members' retention (0 = no bound: forever
	// allowed).
	MemberMaxDays int
	// SummaryReview is threads.summary_review_days (for showing the
	// earliest deletion; 0 = DefaultSummaryReview).
	SummaryReview time.Duration
}

// longer reports whether a keeps longer than b (Forever is longest).
func longer(a, b int) bool {
	if a == Forever {
		return b != Forever
	}
	return b != Forever && a > b
}

// Effective returns the retention in days that applies to a principal:
// chosen (nil = not chosen, use the default), bounded for members.
func (p RetentionPolicy) Effective(member bool, chosen *int) int {
	days := p.DefaultDays
	if chosen != nil {
		days = *chosen
	}
	if member && p.MemberMaxDays > 0 && longer(days, p.MemberMaxDays) {
		days = p.MemberMaxDays
	}
	return days
}

// Allowed reports whether a principal may choose days: one of the choices
// and, for a member, not longer than the member bound.
func (p RetentionPolicy) Allowed(member bool, days int) error {
	if !ValidRetention(days) {
		return fmt.Errorf("%w: retention must be one of 7, 30, 90, 180, 365 or 0 (forever)", ErrInvalid)
	}
	if member && p.MemberMaxDays > 0 && longer(days, p.MemberMaxDays) {
		return fmt.Errorf("%w: the household keeps archived threads at most %d days", ErrNotAllowed, p.MemberMaxDays)
	}
	return nil
}

// ErrNotAllowed: the principal may not choose that value.
var ErrNotAllowed = fmt.Errorf("not allowed")

// Retention states of an archived thread, as sent to clients.
const (
	StateOpen      = ""                    // not archived
	StateKept      = "kept"                // keep is set: never pruned
	StateForever   = "forever"             // retention is forever
	StateScheduled = "scheduled"           // will be due at expires_at
	StateWaiting   = "waiting_for_summary" // due: deleted once its memo is written
	// StateAutoArchived: archived by the gateway (upgrade overflow), kept
	// until the user unarchives and archives it again or unkeeps it.
	StateAutoArchived = "archived_automatically"
)

// PruningMemoFirst is thread_settings.pruning: a due thread is deleted
// only after its memo is committed (prune.go).
const PruningMemoFirst = "memo_first"

// Expiry returns when an archived thread becomes due (zero when it never
// does) and its retention state at now.
func Expiry(t Thread, days int, now time.Time) (time.Time, string) {
	if !t.Archived() || t.Main {
		return time.Time{}, StateOpen
	}
	if t.Keep {
		return time.Time{}, StateKept
	}
	if !t.UserArchived() {
		return time.Time{}, StateAutoArchived
	}
	if days == Forever {
		return time.Time{}, StateForever
	}
	at := t.ArchivedAt.Add(time.Duration(days) * 24 * time.Hour)
	if now.Before(at) {
		return at, StateScheduled
	}
	return at, StateWaiting
}

// Due reports whether an archived thread is past its retention at now.
func Due(t Thread, days int, now time.Time) bool {
	_, st := Expiry(t, days, now)
	return st == StateWaiting
}
