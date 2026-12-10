package storetest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"conduit/internal/threads"
)

// A short thread is its own memo (no model call), deleted only on a run
// at least DueGrace after the first that saw it due; purge, Brain copy and
// audit follow the delete.
func TestPrunerVerbatimTwoPhase(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := dueThread(t, ss, st, "owner", "t-short", 3, 50, 91*day)
	c := newClk()
	enableLongAgo(t, st, c, threads.DeletionOn)
	sum := &fakeSummarizer{}
	brain := &fakeBrain{}
	var purged, events []string
	p := pruner(st, sum, fakeGate{}, c)
	p.Brain = brain
	p.Purge = func(_ context.Context, k string) error { purged = append(purged, k); return nil }
	p.Audit = func(ev map[string]any) error { events = append(events, ev["event"].(string)); return nil }

	dry := pruner(st, sum, fakeGate{}, c)
	dry.DryRun = true
	if rep := run(t, dry); rep.Items[0].Reason != threads.ReasonGrace || rep.Items[0].DeleteAfter.Before(c.wall.Add(day-time.Minute)) {
		t.Fatalf("dry run = %+v", rep)
	}
	if rep := run(t, p); rep.Deleted != 0 || rep.Items[0].Reason != threads.ReasonGrace {
		t.Fatalf("first run = %+v", rep)
	}
	c.pass(23 * time.Hour)
	if rep := run(t, p); rep.Deleted != 0 || !exists(t, st, "owner", "t-short") {
		t.Fatalf("run before the grace = %+v", rep)
	}
	c.pass(time.Hour + time.Minute)
	rep := run(t, p)
	if rep.Deleted != 1 || rep.ModelCalls != 0 || len(sum.opens) != 0 {
		t.Fatalf("run after the grace = %+v opens %v", rep, sum.opens)
	}
	if exists(t, st, "owner", "t-short") || count(t, ss.DB(), `SELECT COUNT(*) FROM messages WHERE session_key = ?`, key) != 0 ||
		count(t, ss.DB(), `SELECT COUNT(*) FROM thread_due`) != 0 {
		t.Fatal("thread, messages or due record left")
	}
	m, err := st.MemoFor(ctx, "owner", key)
	if err != nil || m.State != threads.MemoDeleted || m.Kind != threads.MemoKindVerbatim || m.Coverage != threads.CoverageFull ||
		m.CharsRead != m.TotalChars || !strings.Contains(m.Summary, "  <t-short-0002> ") || count(t, ss.DB(), `SELECT COUNT(*) FROM thread_outbox`) != 0 {
		t.Fatalf("memo = %+v %v", m, err)
	}
	if len(purged) != 1 || purged[0] != key || len(brain.got["owner"]) != 1 || m.BrainKey != threads.MemoBrainKey(m.ID) {
		t.Fatalf("purged %v brain %v key %q", purged, brain.got, m.BrainKey)
	}
	if strings.Join(events, ",") != "memo_written,thread_deleted" {
		t.Fatalf("audit events = %v", events)
	}
	// A deleted memo is never overwritten.
	th := threads.Thread{ID: "t-short", Principal: "owner", SessionKey: key}
	if _, err := st.SaveMemo(ctx, th, threads.Coverage{}, threads.MemoResult{Summary: "new", Kind: threads.MemoKindVerbatim}); !errors.Is(err, threads.ErrChanged) {
		t.Fatalf("deleted memo overwritten: %v", err)
	}
	if again, _ := st.MemoFor(ctx, "owner", key); again.State != threads.MemoDeleted || again.Summary != m.Summary {
		t.Fatalf("deleted memo after an upsert = %+v", again)
	}
}

// Deletion off (the default) deletes nothing and makes no model calls,
// but prepares verbatim memos; verbatim deletes only verbatim-memo
// threads; enabling starts a 14-day grace and clears the due records.
func TestDeletionModes(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	dueThread(t, ss, st, "owner", "t-short", 2, 50, 91*day)
	dueThread(t, ss, st, "owner", "t-long", 2, 10000, 91*day)
	c := newClk()
	sum := &fakeSummarizer{}
	off := pruner(st, sum, fakeGate{}, c)
	off.Mode = threads.DeletionOff
	run(t, off)
	c.pass(day + time.Minute)
	rep := run(t, off)
	if rep.Deleted != 0 || reason(rep, "t-short") != threads.ReasonDeletionOff || reason(rep, "t-long") != threads.ReasonDeletionOff ||
		len(sum.opens) != 0 || !exists(t, st, "owner", "t-short") {
		t.Fatalf("off: %+v opens %v", rep, sum.opens)
	}
	if n := count(t, ss.DB(), `SELECT COUNT(*) FROM thread_memos WHERE kind = 'verbatim' AND state = 'ready'`); n != 1 {
		t.Fatalf("verbatim memos prepared with deletion off: %d", n)
	}
	// Enabling (off -> on) records the time and clears the due records:
	// nothing is deleted for 14 days.
	on := pruner(st, sum, fakeGate{}, c)
	run(t, on)
	if count(t, ss.DB(), `SELECT COUNT(*) FROM thread_due`) != 2 {
		t.Fatal("due records not re-measured after enabling")
	}
	for i := 0; i < 13; i++ {
		c.pass(day)
		if rep := run(t, pruner(st, sum, fakeGate{}, c)); rep.Deleted != 0 || reason(rep, "t-short") != threads.ReasonEnableGrace {
			t.Fatalf("day %d after enabling: %+v", i+1, rep)
		}
	}
	if len(sum.opens) != 0 {
		t.Fatal("model calls during the enable grace")
	}
	// Verbatim: the short thread goes; the long one stays, no calls.
	c.pass(day + time.Hour)
	verb := pruner(st, sum, fakeGate{}, c)
	verb.Mode = threads.DeletionVerbatim
	rep = run(t, verb)
	if exists(t, st, "owner", "t-short") || !exists(t, st, "owner", "t-long") || reason(rep, "t-long") != threads.ReasonVerbatimOnly || len(sum.opens) != 0 {
		t.Fatalf("verbatim: %+v opens %v", rep, sum.opens)
	}
	if rs, _ := st.RetentionStatus(ctx); rs.Mode != threads.DeletionVerbatim || rs.EnabledAt.IsZero() || !rs.SummariesEnabledAt.IsZero() {
		t.Fatalf("status %+v", rs)
	}
	// verbatim -> on: summaries are a new, lossy class: a fresh 14-day
	// grace for the long thread only (review round 4, M4).
	c.pass(day)
	if rep := run(t, pruner(st, sum, fakeGate{}, c)); reason(rep, "t-long") != threads.ReasonEnableGrace || len(sum.opens) != 0 {
		t.Fatalf("right after verbatim -> on: %+v", rep)
	}
	if rs, _ := st.RetentionStatus(ctx); rs.SummariesEnabledAt.IsZero() || rs.EnabledAt.After(rs.SummariesEnabledAt.Add(-14*day)) {
		t.Fatalf("status after on %+v", rs)
	}
}

// A thread the gateway archived itself is never deleted until the user
// opts it in (unkeep) or archives it again.
func TestSystemArchivedNeverDeleted(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	dueThread(t, ss, st, "owner", "t-sys", 2, 50, 91*day)
	if _, err := ss.DB().Exec(`UPDATE threads SET archived_by = 'system' WHERE id = 't-sys'`); err != nil {
		t.Fatal(err)
	}
	dueThread(t, ss, st, "owner", "t-null", 2, 50, 91*day)
	if _, err := ss.DB().Exec(`UPDATE threads SET archived_by = NULL WHERE id = 't-null'`); err != nil {
		t.Fatal(err)
	}
	c := newClk()
	enableLongAgo(t, st, c, threads.DeletionOn)
	for i := 0; i < 3; i++ {
		if rep := run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c)); rep.Due != 0 {
			t.Fatalf("system-archived threads planned: %+v", rep)
		}
		c.pass(day + time.Minute)
	}
	th, _ := st.Get(ctx, "owner", "t-sys")
	if _, st := threads.Expiry(th, 90, c.wall); st != threads.StateAutoArchived {
		t.Fatalf("state = %q", st)
	}
	// Opt in: unkeep makes it a user's archive, archived now (review
	// round 4, L3): not due for its whole retention.
	if _, _, changed, err := st.SetKeep(ctx, "owner", "t-sys", false); err != nil || !changed {
		t.Fatalf("opt in: %v %v", changed, err)
	}
	if rep := run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c)); rep.Due != 0 {
		t.Fatalf("due right after opt-in: %+v", rep)
	}
	c.pass(day + time.Minute)
	if rep := run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c)); rep.Due != 0 || !exists(t, st, "owner", "t-sys") {
		t.Fatalf("a day after opt-in: %+v", rep)
	}
	setArchivedAt(t, ss.DB(), "owner", "t-sys", time.Now().Add(-91*day))
	run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c))
	c.pass(day + time.Minute)
	if rep := run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c)); rep.Deleted != 1 || exists(t, st, "owner", "t-sys") || !exists(t, st, "owner", "t-null") {
		t.Fatalf("after opt-in: %+v", rep)
	}
}

// No memo, no deletion: budget (20 h wait), model error (backoff,
// progress kept), draining (stops, no backoff); then it resumes.
func TestPrunerNoDeletionWithoutMemo(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := dueThread(t, ss, st, "m_ana", "t-long", 6, 4000, 91*day)
	c := newClk()
	enableLongAgo(t, st, c, threads.DeletionOn)
	run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c)) // first seen due
	c.pass(day + time.Minute)

	refused := &fakeSummarizer{refuse: &threads.ReasonError{Reason: threads.ReasonBudget, Err: errors.New("budget")}}
	rep := run(t, pruner(st, refused, fakeGate{}, c))
	m, _ := st.MemoFor(ctx, "m_ana", key)
	if rep.Deleted != 0 || reason(rep, "t-long") != threads.ReasonBudget || m.State != threads.MemoWaiting ||
		m.NextAttempt.Sub(rep.Trusted) != 20*time.Hour {
		t.Fatalf("budget: %+v memo %+v", rep, m)
	}
	run(t, pruner(st, refused, fakeGate{}, c))
	if refused.opens["m_ana"] != 1 {
		t.Fatalf("retried during the budget wait: %v", refused.opens)
	}
	c.pass(21 * time.Hour)
	failing := &fakeSummarizer{perCall: 0.01, fail: func(n int) error {
		if n == 2 {
			return errors.New("provider down")
		}
		return nil
	}}
	rep = run(t, pruner(st, failing, fakeGate{}, c))
	m, _ = st.MemoFor(ctx, "m_ana", key)
	if reason(rep, "t-long") != threads.ReasonModelError || m.State != threads.MemoInProgress || m.Coverage != threads.CoveragePartial ||
		m.ChunksRead != 1 || !m.NextAttempt.After(rep.Trusted) || m.CostUSD <= 0 || !exists(t, st, "m_ana", "t-long") {
		t.Fatalf("model error: %+v memo %+v", rep, m)
	}
	again := &fakeSummarizer{}
	run(t, pruner(st, again, fakeGate{}, c))
	if len(again.opens) != 0 {
		t.Fatal("retried during the backoff")
	}
	c.pass(30 * time.Hour)
	draining := &fakeSummarizer{}
	rep = run(t, pruner(st, draining, fakeGate{f: threads.Facts{Draining: true}}, c))
	if len(draining.opens) != 0 || reason(rep, "t-long") != threads.BlockDraining || !exists(t, st, "m_ana", "t-long") {
		t.Fatalf("draining = %+v", rep)
	}
	resume := &fakeSummarizer{}
	rep = run(t, pruner(st, resume, fakeGate{}, c))
	if rep.Deleted != 0 || reason(rep, "t-long") != threads.ReasonReview || strings.Contains(strings.Join(resume.prompts, ""), "<t-long-0000>") {
		t.Fatalf("resume = %+v", rep)
	}
	// A summary waits its review time (default 7 days) once ready.
	c.pass(6 * day)
	if rep = run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c)); rep.Deleted != 0 || reason(rep, "t-long") != threads.ReasonReview {
		t.Fatalf("6 days into the review: %+v", rep)
	}
	c.pass(day + time.Minute)
	if rep = run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c)); rep.Deleted != 1 {
		t.Fatalf("after the review: %+v", rep)
	}
	m, _ = st.MemoFor(ctx, "m_ana", key)
	if m.Kind != threads.MemoKindSummary || !strings.Contains(m.Notes, "Part 1: The parties discussed Acme") {
		t.Fatalf("evidence notes = %q", m.Notes)
	}
}

// Main, kept, open, running and approval-pending threads are never
// deleted.
func TestPrunerNeverDeletes(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	dueThread(t, ss, st, "owner", "t-kept", 2, 50, 91*day)
	if _, _, _, err := st.SetKeep(ctx, "owner", "t-kept", true); err != nil {
		t.Fatal(err)
	}
	st.Create(ctx, "owner", "t-open", "open", false, session(t, ss, "u1"))
	dueThread(t, ss, st, "owner", "t-due", 2, 50, 91*day)
	c := newClk()
	enableLongAgo(t, st, c, threads.DeletionOn)
	run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c))
	c.pass(day + time.Minute)
	for _, f := range []threads.Facts{{Busy: true}, {ApprovalPending: true}} {
		rep := run(t, pruner(st, &fakeSummarizer{}, fakeGate{f: f}, c))
		if rep.Deleted != 0 || len(rep.Items) != 1 || rep.Items[0].ThreadID != "t-due" {
			t.Fatalf("facts %+v: %+v", f, rep)
		}
	}
	if !exists(t, st, "owner", "t-due") || !exists(t, st, "owner", "t-kept") || !exists(t, st, "owner", "t-open") {
		t.Fatal("a protected thread was deleted")
	}
}

// Session bookkeeping that writes no message (activity marks, context)
// does not invalidate a memo; a message written does.
func TestCoverageIgnoresSessionBookkeeping(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := dueThread(t, ss, st, "owner", "t-a", 2, 50, 91*day)
	th, _ := st.Get(ctx, "owner", "t-a")
	cov, err := st.CoverageOf(ctx, th)
	if err != nil {
		t.Fatal(err)
	}
	m, err := st.SaveMemo(ctx, th, cov, threads.MemoResult{Summary: "x", Kind: threads.MemoKindVerbatim})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	ss.MarkSessionActivity(key)
	if err := ss.SetSessionContext(key, "topic_hint", "Acme"); err != nil {
		t.Fatal(err)
	}
	th, _ = st.Get(ctx, "owner", "t-a")
	now, _ := st.CoverageOf(ctx, th)
	if !m.Covers(th, now) {
		t.Fatal("session bookkeeping invalidated the memo")
	}
	ss.AddMessage(key, "user", "one more", nil)
	now, _ = st.CoverageOf(ctx, th)
	if m.Covers(th, now) {
		t.Fatal("a new message did not invalidate the memo")
	}
}
