package threads

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Retention pruning (owner decisions 1 and 8). An archived thread past its
// retention is deleted only after a memo of it has been committed, and only
// when every precondition holds (Blocker, then Covers inside the delete
// transaction). One bounded routine serves the gateway's start and daily
// runs and `conduit maintenance run-task thread_retention`.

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

// MemoSession is one memo's model calls, already admitted for the
// thread's principal (member ledger, owner daily cap).
type MemoSession interface {
	Call(ctx context.Context, prompt string) (string, error)
	Model() string
	// Close ends the session, charges what it cost and returns it (USD).
	Close() float64
}

// Summarizer opens memo sessions. A refusal (budget, cap, model) is a
// *ReasonError.
type Summarizer interface {
	Open(ctx context.Context, principalID string) (MemoSession, error)
}

// BrainWriter stores a memo in the principal's own Brain, when it has one
// (it returns ErrNoBrain otherwise).
type BrainWriter interface {
	WriteMemo(ctx context.Context, principalID, key, text string) error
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

// Reason names why err stopped a memo (for clients and the CLI).
func Reason(err error) string {
	var re *ReasonError
	switch {
	case errors.As(err, &re):
		return re.Reason
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return "canceled"
	case errors.Is(err, ErrEmptySummary):
		return "empty_summary"
	}
	return "model_error"
}

// Outcome actions.
const (
	ActDeleted      = "deleted"
	ActWaiting      = "waiting"
	ActWouldDelete  = "would_delete"
	ActWouldSummary = "would_summarize"
	ReasonRunLimit  = "run_limit"
	ReasonNoSummary = "summary_pending"
	ReasonChanged   = "changed"
	ReasonNeedsMemo = "needs_memo"
)

// Outcome is what happened to one due thread.
type Outcome struct {
	Principal string `json:"principal"`
	ThreadID  string `json:"thread"`
	Action    string `json:"action"`
	Reason    string `json:"reason,omitempty"`
}

// Report sums up one run. It holds ids only, never titles or memo text.
type Report struct {
	Due          int       `json:"due"`
	Deleted      int       `json:"deleted"`
	MemosWritten int       `json:"memos_written"`
	ModelMemos   int       `json:"model_memos"`
	Items        []Outcome `json:"threads,omitempty"`
}

// Pruner is the bounded retention routine.
type Pruner struct {
	Store         *Store
	Gate          Gate        // nil: no facts (the gateway is stopped)
	Summarizer    Summarizer  // nil: no new memos (the CLI)
	Brain         BrainWriter // nil: memos are not copied to a Brain
	Days          func(principalID string, chosen *int) int
	MaxModelMemos int // model memos per run (trivial memos do not count)
	DeleteSession SessionDeleter
	// Locked runs fn while thread list changes are serialized with their
	// delivery (the gateway's lock); nil runs fn directly.
	Locked func(fn func())
	// Deleted runs after a deletion committed (search purge, in-memory
	// state, telling the principal's devices), inside Locked.
	Deleted func(t Thread, rev int64)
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
	plan, err := p.Store.RetentionPlan(ctx, now, p.Days)
	if err != nil {
		return rep, err
	}
	rep.Due = len(plan)
	for _, c := range plan {
		if ctx.Err() != nil {
			break
		}
		out := p.one(ctx, c, now, &rep)
		rep.Items = append(rep.Items, out)
		if out.Reason == BlockDraining {
			break
		}
	}
	return rep, nil
}

func (p *Pruner) one(ctx context.Context, c Candidate, now time.Time, rep *Report) Outcome {
	t := c.Thread
	out := Outcome{Principal: t.Principal, ThreadID: t.ID, Action: ActWaiting}
	if b := Blocker(t, c.Days, now, p.facts(t.SessionKey)); b != "" {
		out.Reason = b
		return out
	}
	memo, err := p.Store.MemoFor(ctx, t.Principal, t.SessionKey)
	if err != nil && !errors.Is(err, ErrNotFound) {
		out.Reason = "store_error"
		return out
	}
	if err != nil || !memo.Covers(t) {
		if p.DryRun {
			out.Action, out.Reason = ActWouldSummary, ReasonNeedsMemo
			return out
		}
		if p.Summarizer == nil {
			out.Reason = ReasonNoSummary
			return out
		}
		if err == nil && memo.State == MemoWaiting && now.Before(memo.NextAttempt) {
			out.Reason = memo.Reason
			return out
		}
		memo, out.Reason = p.writeMemo(ctx, t, rep)
		if out.Reason != "" {
			return out
		}
	}
	if p.DryRun {
		out.Action = ActWouldDelete
		return out
	}
	// The facts again, right before the deletion.
	if b := Blocker(t, c.Days, now, p.facts(t.SessionKey)); b != "" {
		out.Reason = b
		return out
	}
	var rev int64
	run := func() {
		rev, err = p.Store.DeleteWithMemo(ctx, t, memo, p.DeleteSession)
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
	case errors.Is(err, ErrChanged):
		out.Reason = ReasonChanged
	case err != nil:
		p.logf("threads: deletion of %s/%s failed: %v", t.Principal, t.ID, err)
		out.Reason = "store_error"
	default:
		out.Action, out.Reason = ActDeleted, ""
		rep.Deleted++
	}
	return out
}

// writeMemo writes and commits the memo of t. It returns the reason when
// no memo was written.
func (p *Pruner) writeMemo(ctx context.Context, t Thread, rep *Report) (Memo, string) {
	var ch Chunker
	var lines []string
	if _, err := p.Store.Transcript(ctx, t.SessionKey, func(role, content string, summary bool) {
		ch.Add(role, content, summary)
		if len(lines) < MinModelMessages {
			l, _ := CutRunes(role+": "+content, MaxSummaryChars/MinModelMessages)
			lines = append(lines, l)
		}
	}); err != nil {
		return Memo{}, "store_error"
	}
	var summary, model string
	var cost float64
	if ch.Messages() < MinModelMessages {
		summary = TrivialMemo(lines)
	} else {
		if p.MaxModelMemos > 0 && rep.ModelMemos >= p.MaxModelMemos {
			return Memo{}, ReasonRunLimit
		}
		sess, err := p.Summarizer.Open(ctx, t.Principal)
		if err != nil {
			p.recordFailure(ctx, t, Reason(err), 0)
			return Memo{}, Reason(err)
		}
		rep.ModelMemos++
		summary, _, err = MapReduce(ctx, ch.Chunks(), sess.Call)
		model = sess.Model()
		cost = sess.Close()
		if err != nil {
			p.recordFailure(ctx, t, Reason(err), cost)
			return Memo{}, Reason(err)
		}
	}
	memo, err := p.Store.SaveMemo(ctx, t, summary, model, cost)
	if err != nil {
		p.logf("threads: memo of %s/%s not saved: %v", t.Principal, t.ID, err)
		return Memo{}, "store_error"
	}
	rep.MemosWritten++
	if p.Brain != nil {
		key := "thread_memo:" + memo.ID
		text := fmt.Sprintf("Memo of an archived conversation %q (%d messages):\n%s", t.Title, t.MessageCount, summary)
		switch err := p.Brain.WriteMemo(ctx, t.Principal, key, text); {
		case err == nil:
			if err := p.Store.SetMemoBrainKey(ctx, t.Principal, memo.ID, key); err != nil {
				p.logf("threads: memo brain key of %s/%s not recorded: %v", t.Principal, t.ID, err)
			}
		case !errors.Is(err, ErrNoBrain):
			p.logf("threads: memo of %s/%s not copied to the Brain: %v", t.Principal, t.ID, err)
		}
	}
	return memo, ""
}

func (p *Pruner) recordFailure(ctx context.Context, t Thread, reason string, cost float64) {
	if (reason == BlockDraining || reason == "canceled") && cost == 0 {
		return // stopping is not a failure of this thread: no backoff
	}
	if _, err := p.Store.RecordMemoFailure(ctx, t, reason, cost); err != nil {
		p.logf("threads: memo failure of %s/%s not recorded: %v", t.Principal, t.ID, err)
	}
}
