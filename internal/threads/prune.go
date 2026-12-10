package threads

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Retention pruning (owner decisions 1 and 8, review of PR #68). An
// archived thread past its retention is deleted only when, in order:
//   - the run's clock is sane (ClockCheck);
//   - it was first seen due at least DueGrace ago (two-phase, thread_due);
//   - Blocker finds nothing (Main, open, kept, not due, gone, draining,
//     running turn, pending approval);
//   - a ready memo with full coverage covers exactly its current state
//     (written now if needed: verbatim, or summarised from every message);
//   - Blocker again, inside the caller's lock;
//   - and DeleteWithMemo's transaction re-checks the rows, the current
//     retention and the grace.
//
// One bounded routine serves the gateway's start and daily runs and
// `conduit maintenance run-task thread_retention`.

// Facts are what only the running gateway knows about a thread's session.
type Facts struct {
	Busy            bool // a turn is running or queued
	ApprovalPending bool
	Draining        bool // the gateway is shutting down
}

// Blocker reasons (also shown to clients and in `conduit thread list`).
const (
	BlockMain     = "main"
	BlockOpen     = "open"
	BlockKept     = "kept"
	BlockNotDue   = "not_due"
	BlockGone     = "session_gone"
	BlockDraining = "draining"
	BlockRunning  = "running"
	BlockApproval = "approval_pending"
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

// Gate answers Facts for a session (the gateway; the CLI, run only while
// the gateway is stopped, answers none).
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
// (it returns ErrNoBrain otherwise).
type BrainWriter interface {
	WriteMemo(ctx context.Context, principalID, key string, m Memo) error
}

// ErrNoBrain: the principal has no Brain to write to.
var ErrNoBrain = errors.New("no brain for this principal")

// ReasonError carries the reason a memo could not be written.
type ReasonError struct {
	Reason string
	Err    error
}

func (e *ReasonError) Error() string { return e.Reason + ": " + e.Err.Error() }
func (e *ReasonError) Unwrap() error { return e.Err }

// Reasons a memo is not (yet) written, besides the Block* ones.
const (
	ReasonModelError  = "model_error"
	ReasonCanceled    = "canceled"
	ReasonBudget      = "budget"
	ReasonRunLimit    = "run_limit"
	ReasonGrace       = "grace"
	ReasonNoSummary   = "summary_pending" // the CLI writes no summaries
	ReasonChanged     = "changed"
	ReasonNeedsMemo   = "needs_memo"
	ReasonTooLarge    = "too_large"
	ReasonStoreError  = "store_error"
	ReasonUnsupported = "unsupported_provider"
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

// backsOff reports whether a failure of reason waits (1 h doubling)
// before the next attempt. Budget, configuration, run limits and stops
// are tried again at the next run.
func backsOff(reason string) bool { return reason == ReasonModelError }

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
	Skipped      string    `json:"skipped,omitempty"` // ClockBehind or ClockJump
	Due          int       `json:"due"`
	Deleted      int       `json:"deleted"`
	MemosWritten int       `json:"memos_written"`
	ModelCalls   int       `json:"model_calls"`
	Purged       int       `json:"purged"`
	Items        []Outcome `json:"threads,omitempty"`
}

// Pruner is the bounded retention routine.
type Pruner struct {
	Store      *Store
	Gate       Gate        // nil: no facts (the gateway is stopped)
	Summarizer Summarizer  // nil: no summaries (the CLI)
	Brain      BrainWriter // nil: memos are not copied to a Brain
	Days       func(principalID string, chosen *int) int
	MaxCalls   int // model calls per run
	// DeleteSession deletes the session in the delete transaction.
	DeleteSession SessionDeleter
	// Locked runs fn while thread list changes are serialized with their
	// delivery (the gateway's lock); nil runs fn directly.
	Locked func(fn func())
	// Deleted runs after a deletion committed, inside Locked (in-memory
	// state, telling the principal's devices).
	Deleted func(t Thread, rev int64)
	// Purge removes a deleted session's search.db rows; retried at every
	// run until it succeeds.
	Purge func(ctx context.Context, sessionKey string) error
	// Audit records memo and deletion events (ids and counts only).
	Audit func(event map[string]any)
	// Logf reports problems without titles or memo text.
	Logf   func(format string, args ...any)
	DryRun bool
	Now    func() time.Time
}

func (p *Pruner) logf(format string, args ...any) {
	if p.Logf != nil {
		p.Logf(format, args...)
	}
}

func (p *Pruner) audit(ev map[string]any) {
	if p.Audit != nil {
		p.Audit(ev)
	}
}

func (p *Pruner) facts(key string) Facts {
	if p.Gate == nil {
		return Facts{}
	}
	return p.Gate.Facts(key)
}

// Run goes through every due thread once. It stops early, cleanly, when
// ctx ends or the gateway starts draining.
func (p *Pruner) Run(ctx context.Context) (Report, error) {
	now := time.Now()
	if p.Now != nil {
		now = p.Now()
	}
	var rep Report
	if !p.DryRun {
		why, err := p.Store.ClockCheck(ctx, now)
		if err != nil {
			return rep, err
		}
		if why != "" {
			rep.Skipped = why
			p.logf("threads: retention run skipped: %s", why)
			if why == ClockJump {
				return rep, p.Store.SetLastRun(ctx, now)
			}
			return rep, nil
		}
		rep.Purged = p.retryPurges(ctx)
	}
	plan, err := p.Store.RetentionPlan(ctx, now, p.Days)
	if err != nil {
		return rep, err
	}
	rep.Due = len(plan)
	seen := make([]time.Time, len(plan))
	due := map[string]bool{}
	for i, c := range plan {
		due[DueKey(c.Thread.Principal, c.Thread.SessionKey)] = true
		if p.DryRun {
			s, ok, err := p.Store.DueSeen(ctx, c.Thread, c.Days)
			if err != nil {
				return rep, err
			}
			if !ok {
				s = now
			}
			seen[i] = s
		} else if seen[i], err = p.Store.ObserveDue(ctx, c.Thread, c.Days, now); err != nil {
			return rep, err
		}
	}
	if !p.DryRun {
		if err := p.Store.SweepDue(ctx, due); err != nil {
			return rep, err
		}
	}
	for i, c := range plan {
		if ctx.Err() != nil {
			break
		}
		out := p.one(ctx, c, seen[i], now, &rep)
		rep.Items = append(rep.Items, out)
		if out.Reason == BlockDraining {
			break
		}
	}
	if !p.DryRun {
		return rep, p.Store.SetLastRun(context.WithoutCancel(ctx), now)
	}
	return rep, nil
}

// retryPurges purges the search rows of deleted sessions still pending.
func (p *Pruner) retryPurges(ctx context.Context) int {
	if p.Purge == nil {
		return 0
	}
	list, err := p.Store.PendingPurges(ctx)
	if err != nil {
		p.logf("threads: pending purges unavailable: %v", err)
		return 0
	}
	n := 0
	for _, m := range list {
		if p.purge(ctx, m) {
			n++
		}
	}
	return n
}

func (p *Pruner) purge(ctx context.Context, m Memo) bool {
	if p.Purge == nil {
		return false
	}
	if err := p.Purge(ctx, m.SessionKey); err != nil {
		p.logf("threads: search rows of %s/%s not purged (retried next run): %v", m.Principal, m.ThreadID, err)
		return false
	}
	if err := p.Store.PurgeDone(context.WithoutCancel(ctx), m.Principal, m.ID); err != nil {
		p.logf("threads: purge of %s/%s not recorded: %v", m.Principal, m.ThreadID, err)
	}
	return true
}

func (p *Pruner) one(ctx context.Context, c Candidate, seen, now time.Time, rep *Report) Outcome {
	t := c.Thread
	out := Outcome{Principal: t.Principal, ThreadID: t.ID, Action: ActWaiting, DeleteAfter: seen.Add(DueGrace)}
	if now.Before(seen.Add(DueGrace)) {
		out.Reason = ReasonGrace
		return out
	}
	if b := Blocker(t, c.Days, now, p.facts(t.SessionKey)); b != "" {
		out.Reason = b
		return out
	}
	memo, err := p.Store.MemoFor(ctx, t.Principal, t.SessionKey)
	if err != nil && !errors.Is(err, ErrNotFound) {
		out.Reason = ReasonStoreError
		return out
	}
	if err != nil || !memo.Covers(t) {
		var reason, action string
		memo, action, reason = p.writeMemo(ctx, t, memo, err == nil, now, rep)
		if reason != "" || action != "" {
			if action != "" {
				out.Action = action
			}
			out.Reason = reason
			return out
		}
	}
	if p.DryRun {
		out.Action = ActWouldDelete
		return out
	}
	return p.deleteThread(ctx, c, memo, now, out, rep)
}

// deleteThread deletes t on memo, then purges, copies the memo to the
// Brain and audits.
func (p *Pruner) deleteThread(ctx context.Context, c Candidate, memo Memo, now time.Time, out Outcome, rep *Report) Outcome {
	t := c.Thread
	var err error
	blocked := ""
	run := func() {
		// The facts again, under the lock a turn into this thread also
		// takes before it can start.
		if blocked = Blocker(t, c.Days, now, p.facts(t.SessionKey)); blocked != "" {
			return
		}
		var rev int64
		rev, err = p.Store.DeleteWithMemo(ctx, t, memo.ID, DeleteCheck{Days: p.Days, Now: now, Grace: DueGrace}, p.DeleteSession)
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
	ctx = context.WithoutCancel(ctx)
	p.audit(map[string]any{"event": "thread_deleted", "by": "retention", "principal": t.Principal, "thread": t.ID,
		"session_key": t.SessionKey, "memo": memo.ID, "messages": t.MessageCount, "kind": memo.Kind, "coverage": memo.Coverage})
	p.purge(ctx, memo)
	// The Brain copy only now: a thread that is still alive never has one.
	if p.Brain != nil {
		key := "thread_memo:" + memo.ID
		switch err := p.Brain.WriteMemo(ctx, t.Principal, key, memo); {
		case err == nil:
			if err := p.Store.SetMemoBrainKey(ctx, t.Principal, memo.ID, key); err != nil {
				p.logf("threads: memo brain key of %s/%s not recorded: %v", t.Principal, t.ID, err)
			}
		case !errors.Is(err, ErrNoBrain):
			p.logf("threads: memo of %s/%s not copied to the Brain: %v", t.Principal, t.ID, err)
		}
	}
	return out
}

// writeMemo writes and commits the memo of t: verbatim when the whole
// transcript fits, otherwise summarised from all of it. It returns the
// memo, or the action and reason when there is none (yet).
func (p *Pruner) writeMemo(ctx context.Context, t Thread, prev Memo, hasPrev bool, now time.Time, rep *Report) (Memo, string, string) {
	var tr Transcript
	if _, err := p.Store.Transcript(ctx, t.SessionKey, tr.Add); err != nil {
		return Memo{}, "", ReasonStoreError
	}
	wctx := context.WithoutCancel(ctx)
	if text, ok := tr.Verbatim(); ok {
		if p.DryRun {
			return Memo{}, ActWouldDelete, MemoKindVerbatim
		}
		memo, err := p.Store.SaveMemo(wctx, t, MemoResult{Summary: text, Kind: MemoKindVerbatim, CharsRead: tr.Chars, TotalChars: tr.Chars})
		if err != nil {
			p.logf("threads: memo of %s/%s not saved: %v", t.Principal, t.ID, err)
			return Memo{}, "", ReasonStoreError
		}
		p.written(memo, 0, rep)
		return memo, "", ""
	}
	switch {
	case tr.Chars > MaxThreadChars:
		if !p.DryRun {
			p.fail(wctx, t, nil, ReasonTooLarge, 0, now)
		}
		return Memo{}, "", ReasonTooLarge
	case p.DryRun:
		return Memo{}, ActWouldSummary, ReasonNeedsMemo
	case p.Summarizer == nil:
		return Memo{}, "", ReasonNoSummary
	case hasPrev && (prev.State == MemoWaiting || prev.State == MemoInProgress) && now.Before(prev.NextAttempt):
		return Memo{}, "", prev.Reason
	}
	chunks := tr.Chunks()
	prog := prev.Progress
	if !hasPrev || !prog.Matches(t) || prog.Chunks != len(chunks) || prog.TotalChars != tr.Chars {
		prog = NewProgress(t, chunks, tr.Chars) // a changed thread starts again
	}
	if rep.ModelCalls >= p.MaxCalls {
		return Memo{}, "", ReasonRunLimit
	}
	sess, err := p.Summarizer.Open(ctx, t.Principal)
	if err != nil {
		r := Reason(err)
		p.fail(wctx, t, prog, r, 0, now)
		return Memo{}, "", r
	}
	saved := 0.0
	call := func(ctx context.Context, prompt string) (Answer, error) {
		if rep.ModelCalls >= p.MaxCalls {
			return Answer{}, &ReasonError{Reason: ReasonRunLimit, Err: errors.New("model calls of this run used up")}
		}
		rep.ModelCalls++
		return sess.Call(ctx, prompt)
	}
	save := func(pr *Progress) error {
		c := sess.Cost()
		err := p.Store.SaveProgress(wctx, t, pr, sess.Model(), c-saved)
		saved = c
		return err
	}
	summary, done, err := Advance(ctx, prog, chunks, call, save)
	cost := sess.Close() - saved
	if err == nil && done && (prog.ChunksRead != prog.Chunks || prog.CharsRead != prog.TotalChars) {
		err = fmt.Errorf("%w: read %d of %d chunks", ErrBadOutput, prog.ChunksRead, prog.Chunks)
	}
	if err != nil || !done {
		r := Reason(err)
		p.fail(wctx, t, prog, r, cost, now)
		return Memo{}, "", r
	}
	memo, err := p.Store.SaveMemo(wctx, t, MemoResult{Summary: summary, Kind: MemoKindSummary, Model: sess.Model(), CostUSD: cost,
		ChunksRead: prog.ChunksRead, CharsRead: prog.CharsRead, TotalChars: prog.TotalChars})
	if err != nil {
		p.logf("threads: memo of %s/%s not saved: %v", t.Principal, t.ID, err)
		return Memo{}, "", ReasonStoreError
	}
	p.written(memo, prog.Calls, rep)
	return memo, "", ""
}

func (p *Pruner) written(m Memo, calls int, rep *Report) {
	rep.MemosWritten++
	p.audit(map[string]any{"event": "memo_written", "principal": m.Principal, "thread": m.ThreadID, "memo": m.ID,
		"kind": m.Kind, "coverage": m.Coverage, "chunks_read": m.ChunksRead, "chars_read": m.CharsRead,
		"total_chars": m.TotalChars, "model_calls": calls, "messages": m.MessageCount})
}

func (p *Pruner) fail(ctx context.Context, t Thread, prog *Progress, reason string, cost float64, now time.Time) {
	if _, err := p.Store.RecordMemoFailure(ctx, t, prog, reason, cost, backsOff(reason), now); err != nil {
		p.logf("threads: memo failure of %s/%s not recorded: %v", t.Principal, t.ID, err)
	}
}
