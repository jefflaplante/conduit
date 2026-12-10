package threads

import (
	"cmp"
	"context"
	"errors"
	"sort"
	"time"
)

// Retention pruning (owner decisions 1 and 8, reviews of PR #68). An
// archived thread past its retention is deleted only when, in order:
//   - deletion is enabled (threads.deletion verbatim or on) and has been
//     for EnableGrace (for a summary memo: on, and summaries enabled for
//     EnableGrace, and the summary ready for the review time);
//   - the trusted clock shows no anomaly (retention_clock.go);
//   - a user archived it (never one the gateway archived itself);
//   - it was first seen due at least DueGrace ago (two-phase, thread_due);
//   - Blocker finds nothing (Main, open, kept, not due, gone, draining,
//     running turn, pending approval);
//   - a ready memo with full coverage covers exactly its current message
//     rows (written now if needed: verbatim, or with deletion on,
//     summarised from every message) and its kind is allowed by the mode;
//   - Blocker again, inside the caller's lock;
//   - and DeleteWithMemo's transaction re-checks all of the row-level
//     conditions, and queues the search purge, the Brain copy and the
//     audit line in the outbox (outbox.go), which every run drains first,
//     whatever the clock says.
//
// Due-ness and every grace are measured on the trusted time. One bounded
// routine serves the gateway's runs and `conduit maintenance run-task
// thread_retention`.

// Facts are what only the running gateway knows about a thread's session.
type Facts struct {
	Busy            bool // a turn is running or queued
	ApprovalPending bool
	Draining        bool // the gateway is shutting down
}

// Blocker reasons (also shown to clients and in `conduit thread list`).
const (
	BlockMain         = "main"
	BlockOpen         = "open"
	BlockKept         = "kept"
	BlockAutoArchived = "archived_automatically"
	BlockNotDue       = "not_due"
	BlockGone         = "session_gone"
	BlockDraining     = "draining"
	BlockRunning      = "running"
	BlockApproval     = "approval_pending"
)

// Blocker returns why t may not be deleted now under the principal's
// current retention days ("" when nothing but its memo stands in the way).
func Blocker(t Thread, days int, now time.Time, f Facts) string {
	switch {
	case t.Main:
		return BlockMain
	case !t.Archived():
		return BlockOpen
	case t.Keep:
		return BlockKept
	case !t.UserArchived():
		return BlockAutoArchived
	case !Due(t, days, now):
		return BlockNotDue
	case t.SessionGone:
		return BlockGone
	case f.Draining:
		return BlockDraining
	case f.Busy:
		return BlockRunning
	case f.ApprovalPending:
		return BlockApproval
	}
	return ""
}

// Gate answers Facts for a session (the gateway; the CLI answers none).
type Gate interface {
	Facts(sessionKey string) Facts
}

// MemoSession is one memo's model calls, admitted for the thread's
// principal (member budget, owner daily cap). Call refuses with a
// *ReasonError once the budget is reached.
type MemoSession interface {
	Call(ctx context.Context, prompt string) (Answer, error)
	Model() string
	Cost() float64  // spent so far (USD)
	Close() float64 // ends the session and returns what it cost
}

// Summarizer opens memo sessions. A refusal is a *ReasonError.
type Summarizer interface {
	Open(ctx context.Context, principalID string) (MemoSession, error)
}

// BrainWriter stores a memo in the principal's own Brain, when it has one
// (ErrNoBrain otherwise), and removes it.
type BrainWriter interface {
	WriteMemo(ctx context.Context, principalID, key string, m Memo) error
	DeleteMemo(ctx context.Context, principalID, key string) error
}

// ErrNoBrain: the principal has no Brain to write to.
var ErrNoBrain = errors.New("no brain for this principal")

// MemoBrainKey is the Brain key of memo id's copy.
func MemoBrainKey(id string) string { return "thread_memo:" + id }

// ReasonError carries the reason a memo could not be written.
type ReasonError struct {
	Reason string
	Err    error
}

func (e *ReasonError) Error() string { return e.Reason + ": " + e.Err.Error() }
func (e *ReasonError) Unwrap() error { return e.Err }

// Reasons a thread is not (yet) deleted, besides the Block* ones.
const (
	ReasonModelError   = "model_error"
	ReasonCanceled     = "canceled"
	ReasonBudget       = "budget"
	ReasonRunLimit     = "run_limit"
	ReasonGrace        = "grace"
	ReasonNoSummary    = "summary_pending" // the CLI writes no summaries
	ReasonChanged      = "changed"
	ReasonNeedsMemo    = "needs_memo"
	ReasonTooLarge     = "too_large"
	ReasonStoreError   = "store_error"
	ReasonUnsupported  = "unsupported_provider"
	ReasonDeletionOff  = "deletion_off"   // threads.deletion is off
	ReasonVerbatimOnly = "verbatim_only"  // threads.deletion is verbatim and this thread needs a summary
	ReasonEnableGrace  = "enable_grace"   // deletion was enabled less than EnableGrace ago
	ReasonClock        = "clock_anomaly"  // the trusted clock shows an anomaly: deletion suspended
	ReasonReview       = "summary_review" // a summary memo is ready but its review time has not passed
)

// Reason names why err stopped a memo (for clients and the CLI).
func Reason(err error) string {
	var re *ReasonError
	switch {
	case errors.As(err, &re):
		return re.Reason
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return ReasonCanceled
	}
	return ReasonModelError
}

// nextAttempt is when a memo that failed for reason is tried again (zero:
// the next run). Model errors and too-large transcripts back off 1 h
// doubling to 7 days; a budget stop waits 20 hours (about one daily run).
func nextAttempt(reason string, attempts int, now time.Time) time.Time {
	switch reason {
	case ReasonModelError, ReasonTooLarge:
		return now.Add(Backoff(attempts))
	case ReasonBudget:
		return now.Add(20 * time.Hour)
	}
	return time.Time{}
}

// Outcome actions.
const (
	ActDeleted      = "deleted"
	ActWaiting      = "waiting"
	ActWouldDelete  = "would_delete"
	ActWouldSummary = "would_summarize"
)

// Outcome is what happened to one due thread.
type Outcome struct {
	Principal   string    `json:"principal"`
	ThreadID    string    `json:"thread"`
	Action      string    `json:"action"`
	Reason      string    `json:"reason,omitempty"`
	DeleteAfter time.Time `json:"delete_after"`
}

// Report sums up one run. It holds ids only, never titles or memo text.
type Report struct {
	Clock        string    `json:"clock_anomaly,omitempty"`
	Trusted      time.Time `json:"trusted_time"`
	Mode         string    `json:"deletion"`
	Due          int       `json:"due"`
	Deleted      int       `json:"deleted"`
	MemosWritten int       `json:"memos_written"`
	ModelCalls   int       `json:"model_calls"`
	Purged       int       `json:"purged"`
	OutboxLeft   int       `json:"outbox_left"`
	Orphans      int       `json:"search_orphans_purged"`
	Items        []Outcome `json:"threads,omitempty"`
}

// Pruner is the bounded retention routine.
type Pruner struct {
	Store      *Store
	Clock      *TrustedClock
	Mode       string      // DeletionOff, DeletionVerbatim, DeletionOn
	Gate       Gate        // nil: no facts (the gateway is stopped)
	Summarizer Summarizer  // nil: no summaries (the CLI)
	Brain      BrainWriter // nil: memos are not copied to a Brain
	Days       func(principalID string, chosen *int) int
	// MaxCalls bounds the model calls of a run; one thread gets at most a
	// quarter of them and each principal with due threads an equal share.
	MaxCalls int
	// DeleteSession deletes the session in the delete transaction.
	DeleteSession SessionDeleter
	// Locked runs fn while thread list changes are serialized with their
	// delivery (the gateway's lock); nil runs fn directly.
	Locked func(fn func())
	// Deleted runs after a deletion committed, inside Locked.
	Deleted func(t Thread, rev int64)
	// Purge removes a deleted session's search.db rows; queued in the
	// outbox and retried at every run until it succeeds.
	Purge func(ctx context.Context, sessionKey string) error
	// Sweep removes search.db rows of sessions that no longer exist (the
	// orphan sweep); nil: none.
	Sweep func(ctx context.Context) (int, error)
	// Audit records memo and deletion events (ids and counts only).
	Audit func(event map[string]any) error
	// SummaryReview is threads.summary_review_days (0: the default 7
	// days; at least MinSummaryReview).
	SummaryReview time.Duration
	// Logf reports problems without titles or memo text.
	Logf   func(format string, args ...any)
	DryRun bool

	run runState
}

// runState is one run's bookkeeping.
type runState struct {
	now         time.Time
	canDelete   string // "" when deletion may happen this run, else the reason
	canSummary  string // "" when a summary memo may lead to deletion this run (beyond canDelete), else the reason
	enabled     time.Time
	summaries   time.Time // when summaries were enabled
	perThread   int
	perPrinc    int
	princCalls  map[string]int
	threadCalls int
}

func (p *Pruner) logf(format string, args ...any) {
	if p.Logf != nil {
		p.Logf(format, args...)
	}
}

func (p *Pruner) audit(ev map[string]any) {
	if p.Audit != nil {
		if err := p.Audit(ev); err != nil {
			p.logf("threads: audit line not written: %v", err)
		}
	}
}

func (p *Pruner) review() time.Duration { return SummaryReviewOf(p.SummaryReview) }

// SummaryReviewOf is the summary review for a configured d: the default
// when d is 0, at least MinSummaryReview.
func SummaryReviewOf(d time.Duration) time.Duration {
	if d <= 0 {
		return DefaultSummaryReview
	}
	return max(d, MinSummaryReview)
}

func (p *Pruner) facts(key string) Facts {
	if p.Gate == nil {
		return Facts{}
	}
	return p.Gate.Facts(key)
}

// Run goes through every due thread once, smallest first. It stops early,
// cleanly, when ctx ends or the gateway starts draining.
func (p *Pruner) Run(ctx context.Context) (Report, error) {
	var rep Report
	rd, err := p.Clock.Read(ctx)
	if err != nil {
		return rep, err
	}
	now := rd.Trusted
	rep.Clock, rep.Trusted, rep.Mode = rd.Anomaly, now, p.Mode
	if !p.DryRun {
		// The outbox and the orphan sweep only finish what deletions
		// already decided: they run whatever the clock says.
		p.drain(ctx, &rep)
		if p.Sweep != nil {
			n, err := p.Sweep(ctx)
			if err != nil {
				p.logf("threads: search orphan sweep failed (retried next run): %v", err)
			}
			rep.Orphans = n
		}
	}
	var enabled time.Time
	if p.DryRun || p.Clock.ReadOnly && rd.Anomaly != "" {
		enabled, err = metaTime(ctx, p.Store.db, metaEnabledAt)
		if p.Mode == DeletionOff {
			enabled = time.Time{}
		}
	} else {
		enabled, err = p.Store.ApplyDeletionMode(ctx, p.Mode, now)
	}
	if err != nil {
		return rep, err
	}
	summaries, err := metaTime(ctx, p.Store.db, metaSummaryEnabledAt)
	if err != nil {
		return rep, err
	}
	p.run = runState{now: now, enabled: enabled, summaries: summaries, princCalls: map[string]int{}}
	switch {
	case p.Mode != DeletionVerbatim && p.Mode != DeletionOn:
		p.run.canDelete = ReasonDeletionOff
	case rd.Anomaly != "":
		p.run.canDelete = ReasonClock
	case enabled.IsZero() || now.Before(enabled.Add(EnableGrace)):
		p.run.canDelete = ReasonEnableGrace
	}
	switch {
	case p.Mode != DeletionOn:
		p.run.canSummary = ReasonVerbatimOnly
	case summaries.IsZero() || now.Before(summaries.Add(EnableGrace)):
		p.run.canSummary = ReasonEnableGrace
	}
	plan, err := p.Store.RetentionPlan(ctx, now, p.Days)
	if err != nil {
		return rep, err
	}
	rep.Due = len(plan)
	covs := make(map[string]Coverage, len(plan))
	princ := map[string]bool{}
	for _, c := range plan {
		cov, err := p.Store.CoverageOf(ctx, c.Thread)
		if err != nil {
			return rep, err
		}
		covs[c.Thread.SessionKey] = cov
		princ[c.Thread.Principal] = true
	}
	// Smallest first: a huge thread never holds up the others.
	sort.SliceStable(plan, func(i, j int) bool {
		return covs[plan[i].Thread.SessionKey].Chars < covs[plan[j].Thread.SessionKey].Chars
	})
	p.run.perThread = max(1, p.MaxCalls/4)
	p.run.perPrinc = max(1, p.MaxCalls/max(1, len(princ)))

	seen := make([]time.Time, len(plan))
	due := map[string]bool{}
	for i, c := range plan {
		due[DueKey(c.Thread.Principal, c.Thread.SessionKey)] = true
		s, ok, err := p.Store.DueSeen(ctx, c.Thread, c.Days)
		if err != nil {
			return rep, err
		}
		switch {
		case ok:
			seen[i] = s
		case p.DryRun || rd.Anomaly != "" || p.Clock.ReadOnly:
			seen[i] = now // not recorded: the grace starts at a later run
		default:
			if seen[i], err = p.Store.ObserveDue(ctx, c.Thread, c.Days, now); err != nil {
				return rep, err
			}
		}
	}
	if !p.DryRun && rd.Anomaly == "" && !p.Clock.ReadOnly {
		if err := p.Store.SweepDue(ctx, due); err != nil {
			return rep, err
		}
	}
	for i, c := range plan {
		if ctx.Err() != nil {
			break
		}
		out := p.one(ctx, c, covs[c.Thread.SessionKey], seen[i], &rep)
		rep.Items = append(rep.Items, out)
		if out.Reason == BlockDraining {
			break
		}
	}
	if !p.DryRun && rep.Deleted > 0 {
		p.drain(ctx, &rep)
	}
	return rep, nil
}

// drain does the outbox's queued work (outbox.go).
func (p *Pruner) drain(ctx context.Context, rep *Report) {
	h := OutboxHandlers{Purge: p.Purge, Audit: p.Audit}
	if p.Brain != nil {
		h.BrainWrite = func(ctx context.Context, m Memo) error {
			return p.Brain.WriteMemo(ctx, m.Principal, MemoBrainKey(m.ID), m)
		}
		h.BrainDelete = p.Brain.DeleteMemo
	}
	res, err := p.Store.DrainOutbox(ctx, h)
	if err != nil {
		p.logf("threads: outbox unavailable: %v", err)
	}
	if res.Failed > 0 {
		p.logf("threads: %d outbox items failed (retried next run)", res.Failed)
	}
	rep.Purged += res.Purged
	rep.OutboxLeft = res.Failed + res.Left
}

// deleteAfter is the earliest deletion time shown for a thread first seen
// due at seen (before its memo is known).
func (p *Pruner) deleteAfter(seen time.Time) time.Time {
	at := seen.Add(DueGrace)
	enabled := p.run.enabled
	if enabled.IsZero() {
		enabled = p.run.now
	}
	return later(at, enabled.Add(EnableGrace))
}

// summaryAfter is the earliest deletion time of a thread whose memo is a
// summary ready at ready (zero: not yet), given at for any memo.
func (p *Pruner) summaryAfter(at, ready time.Time) time.Time {
	summaries := p.run.summaries
	if p.Mode != DeletionOn || summaries.IsZero() {
		summaries = p.run.now
	}
	at = later(at, summaries.Add(EnableGrace))
	if ready.IsZero() {
		ready = later(at, p.run.now)
	}
	return later(at, ready.Add(p.review()))
}

func (p *Pruner) one(ctx context.Context, c Candidate, cov Coverage, seen time.Time, rep *Report) Outcome {
	t := c.Thread
	now := p.run.now
	out := Outcome{Principal: t.Principal, ThreadID: t.ID, Action: ActWaiting, DeleteAfter: p.deleteAfter(seen)}
	if b := Blocker(t, c.Days, now, p.facts(t.SessionKey)); b != "" {
		out.Reason = b
		return out
	}
	memo, err := p.Store.MemoFor(ctx, t.Principal, t.SessionKey)
	if err != nil && !errors.Is(err, ErrNotFound) {
		out.Reason = ReasonStoreError
		return out
	}
	if err != nil || !memo.Covers(t, cov) {
		var reason, action string
		// Model calls only when this thread could then be deleted (after
		// the summary review).
		mayCall := cmp.Or(p.run.canDelete, p.run.canSummary)
		if mayCall == "" && now.Before(seen.Add(DueGrace)) {
			mayCall = ReasonGrace
		}
		memo, action, reason = p.writeMemo(ctx, t, cov, memo, err == nil, mayCall, rep)
		if reason != "" || action != "" {
			if action != "" {
				out.Action = action
			}
			out.Reason = reason
			return out
		}
	}
	summary := memo.Kind != MemoKindVerbatim
	if summary {
		out.DeleteAfter = p.summaryAfter(out.DeleteAfter, memo.ReadyAt)
		if p.Mode == DeletionVerbatim {
			out.DeleteAfter = time.Time{}
		}
	}
	switch {
	case p.run.canDelete != "":
		out.Reason = p.run.canDelete
		return out
	case summary && p.run.canSummary != "":
		out.Reason = p.run.canSummary
		return out
	case summary && (memo.ReadyAt.IsZero() || now.Before(memo.ReadyAt.Add(p.review()))):
		out.Reason = ReasonReview
		return out
	case now.Before(seen.Add(DueGrace)):
		out.Reason = ReasonGrace
		return out
	case p.DryRun:
		out.Action = ActWouldDelete
		return out
	}
	return p.deleteThread(ctx, c, memo, out, rep)
}

// deleteThread deletes t on memo, then purges, copies the memo to the
// Brain and audits.
func (p *Pruner) deleteThread(ctx context.Context, c Candidate, memo Memo, out Outcome, rep *Report) Outcome {
	t := c.Thread
	now := p.run.now
	var err error
	blocked := ""
	run := func() {
		// The facts again, under the lock a turn into this thread also
		// takes before it can start.
		if blocked = Blocker(t, c.Days, now, p.facts(t.SessionKey)); blocked != "" {
			return
		}
		var rev int64
		ev := map[string]any{"event": "thread_deleted", "by": "retention", "principal": t.Principal, "thread": t.ID,
			"session_key": t.SessionKey, "memo": memo.ID, "messages": t.MessageCount, "kind": memo.Kind, "coverage": memo.Coverage}
		rev, err = p.Store.DeleteWithMemo(ctx, t, memo.ID, DeleteCheck{Days: p.Days, Now: now, Grace: DueGrace, Mode: p.Mode,
			SummaryReview: p.review(), Audit: ev}, p.DeleteSession)
		if err == nil && p.Deleted != nil {
			p.Deleted(t, rev)
		}
	}
	if p.Locked != nil {
		p.Locked(run)
	} else {
		run()
	}
	switch {
	case blocked != "":
		out.Reason = blocked
		return out
	case errors.Is(err, ErrChanged):
		out.Reason = ReasonChanged
		return out
	case err != nil:
		p.logf("threads: deletion of %s/%s failed: %v", t.Principal, t.ID, err)
		out.Reason = ReasonStoreError
		return out
	}
	out.Action, out.Reason = ActDeleted, ""
	rep.Deleted++
	return out
}
