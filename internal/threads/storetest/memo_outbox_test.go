package storetest

import (
	"context"
	"errors"
	"testing"
	"time"

	"conduit/internal/threads"
)

// An explicit thread delete takes the thread's memo with it (text,
// evidence notes, media ids) and its due record, in the same transaction
// that queues the search purge, the Brain removal and the audit line
// (review round 4, M1). Another thread's memo stays.
func TestThreadDeleteRemovesMemo(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := dueThread(t, ss, st, "owner", "t-a", 2, 50, 91*day)
	ss.AddMessage(key, "user", "see this", map[string]string{threads.MetadataMediaIDs: "img1"})
	dueThread(t, ss, st, "owner", "t-b", 2, 50, 91*day)
	c := newClk()
	// Deletion off (the default) still prepares verbatim memos.
	off := pruner(st, &fakeSummarizer{}, fakeGate{}, c)
	off.Mode = threads.DeletionOff
	run(t, off)
	if n := count(t, ss.DB(), `SELECT COUNT(*) FROM thread_memos`); n != 2 {
		t.Fatalf("memos prepared = %d", n)
	}
	if n := count(t, ss.DB(), `SELECT COUNT(*) FROM thread_due WHERE session_key = ?`, key); n != 1 {
		t.Fatalf("due record = %d", n)
	}
	gone, _, memos, err := st.Delete(ctx, "owner", "t-a", deleteSession, map[string]any{"event": "thread_deleted", "by": "cli"})
	if err != nil || gone.SessionKey != key || memos != 1 {
		t.Fatalf("delete: %+v %d %v", gone, memos, err)
	}
	if n := count(t, ss.DB(), `SELECT COUNT(*) FROM thread_memos WHERE session_key = ?`, key); n != 0 {
		t.Fatal("the deleted thread's memo is left")
	}
	if n := count(t, ss.DB(), `SELECT COUNT(*) FROM thread_due WHERE session_key = ?`, key); n != 0 {
		t.Fatal("the deleted thread's due record is left")
	}
	if ids, _ := st.MemoMediaIDs(ctx); len(ids) != 0 {
		t.Fatalf("media kept alive by a deleted memo: %v", ids)
	}
	if hits, _ := st.SearchMemos(ctx, "owner", "t-a", 10); len(hits) != 0 {
		t.Fatal("the deleted thread's text is still searchable")
	}
	if outbox(t, ss.DB(), threads.OutboxPurge) != 1 || outbox(t, ss.DB(), threads.OutboxBrainDelete) != 1 || outbox(t, ss.DB(), threads.OutboxAudit) != 1 {
		t.Fatal("purge, Brain removal or audit not queued in the delete transaction")
	}
	if n := count(t, ss.DB(), `SELECT COUNT(*) FROM thread_memos`); n != 1 {
		t.Fatal("another thread's memo went too")
	}
	// The queue is drained; failures stay.
	brain := &fakeBrain{}
	var audited []map[string]any
	res, err := st.DrainOutbox(ctx, threads.OutboxHandlers{
		Purge:       func(context.Context, string) error { return errors.New("search.db busy") },
		BrainDelete: brain.DeleteMemo,
		Audit:       func(ev map[string]any) error { audited = append(audited, ev); return nil },
	})
	if err != nil || res.Failed != 1 || res.Done != 2 || len(brain.deleted["owner"]) != 1 || brain.deleted["owner"][0] != threads.MemoBrainKey(threads.MemoID("owner", key)) {
		t.Fatalf("drain = %+v %v brain %v", res, err, brain.deleted)
	}
	if len(audited) != 1 || audited[0]["memos"] != float64(1) || audited[0]["thread"] != "t-a" {
		t.Fatalf("audit = %v", audited)
	}
	if outbox(t, ss.DB(), threads.OutboxPurge) != 1 {
		t.Fatal("a failed purge was dropped")
	}
}

// A memo deleted while its session's search purge is pending never loses
// the purge; retries run whatever the clock says (review round 4, M2).
func TestPurgeSurvivesMemoDeleteAndClockAnomaly(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := dueThread(t, ss, st, "owner", "t-a", 2, 50, 91*day)
	c := newClk()
	enableLongAgo(t, st, c, threads.DeletionOn)
	fails := true
	var purged []string
	p := pruner(st, &fakeSummarizer{}, fakeGate{}, c)
	p.Purge = func(_ context.Context, k string) error {
		if fails {
			return errors.New("search.db busy")
		}
		purged = append(purged, k)
		return nil
	}
	run(t, p)
	c.pass(day + time.Minute)
	if rep := run(t, p); rep.Deleted != 1 || rep.Purged != 0 || rep.OutboxLeft == 0 {
		t.Fatalf("delete with a failing purge: %+v", rep)
	}
	m, err := st.MemoFor(ctx, "owner", key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteMemo(ctx, "owner", m.ID, map[string]any{"event": "memo_deleted", "by": "client"}); err != nil {
		t.Fatal(err)
	}
	if outbox(t, ss.DB(), threads.OutboxPurge) != 1 {
		t.Fatal("deleting the memo dropped its session's pending purge")
	}
	// The wall clock jumps: deletion is suspended, the retry is not.
	fails = false
	c.wall = c.wall.Add(10 * day)
	c.restart()
	q := pruner(st, nil, fakeGate{}, c)
	q.Purge = p.Purge
	rep := run(t, q)
	if rep.Clock != threads.ClockJump || rep.Purged != 1 || len(purged) != 1 || purged[0] != key || outbox(t, ss.DB(), threads.OutboxPurge) != 0 {
		t.Fatalf("retry under a clock anomaly: %+v purged %v", rep, purged)
	}
}

// A summary memo leads to deletion only after its review time, checked
// again inside the delete transaction (review round 4, M4).
func TestSummaryReview(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := dueThread(t, ss, st, "owner", "t-long", 4, 6000, 91*day)
	c := newClk()
	enableLongAgo(t, st, c, threads.DeletionOn)
	run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c))
	c.pass(day + time.Minute)
	p := pruner(st, &fakeSummarizer{}, fakeGate{}, c)
	p.SummaryReview = 3 * day
	rep := run(t, p)
	m, _ := st.MemoFor(ctx, "owner", key)
	if m.Kind != threads.MemoKindSummary || m.State != threads.MemoReady || reason(rep, "t-long") != threads.ReasonReview {
		t.Fatalf("summary written: %+v memo %+v", rep, m)
	}
	if want := m.ReadyAt.Add(3 * day); !rep.Items[0].DeleteAfter.Equal(want) {
		t.Fatalf("delete_after %v, want %v", rep.Items[0].DeleteAfter, want)
	}
	th, _ := st.Get(ctx, "owner", "t-long")
	if da := st.DeleteAfter(ctx, th, 90, rep.Trusted, threads.DeletionOn, 3*day, &m); !da.Equal(m.ReadyAt.Add(3 * day)) {
		t.Fatalf("DeleteAfter = %v", da)
	}
	if da := st.DeleteAfter(ctx, th, 90, rep.Trusted, threads.DeletionVerbatim, 3*day, &m); !da.IsZero() {
		t.Fatalf("a summary under deletion verbatim shows %v", da)
	}
	c.pass(2 * day)
	if rep = run(t, p); rep.Deleted != 0 {
		t.Fatalf("within the review: %+v", rep)
	}
	c.pass(day + time.Minute)
	if rep = run(t, p); rep.Deleted != 1 {
		t.Fatalf("after the review: %+v", rep)
	}
}

// A wall clock stuck 60 days ahead, with a restart every day for 90 days,
// never earns restart credit: nothing becomes deletable and the anomaly
// is still reported (review round 4, M3).
func TestTrustedClockStuckAhead(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	dueThread(t, ss, st, "owner", "t-a", 2, 50, 40*day) // really due in 50 days
	c := newClk()
	enableLongAgo(t, st, c, threads.DeletionOn)
	run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c))
	c.wall = c.wall.Add(60 * day)
	for i := 0; i < 90; i++ {
		c.restart()
		rep := run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c))
		if rep.Clock != threads.ClockJump || rep.Deleted != 0 || !exists(t, st, "owner", "t-a") {
			t.Fatalf("day %d: %+v", i, rep)
		}
		c.pass(day)
	}
	rs, err := st.RetentionStatus(ctx)
	if err != nil || rs.Anomaly != threads.ClockJump {
		t.Fatalf("status %+v %v", rs, err)
	}
	ro, _ := (&threads.TrustedClock{Store: st, Wall: func() time.Time { return c.wall }, ReadOnly: true}).Read(ctx)
	if ro.Anomaly != threads.ClockJump {
		t.Fatalf("read-only reading %+v", ro)
	}
	if count(t, ss.DB(), `SELECT COUNT(*) FROM thread_due`) != 0 {
		t.Fatal("due records kept during the anomaly")
	}
}
