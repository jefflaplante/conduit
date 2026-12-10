package storetest

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"conduit/internal/sessions"
	"conduit/internal/threads"
)

var markRe = regexp.MustCompile(`<t-big-\d{4}>`)

// A large thread is read in full across runs: every message exactly once
// at the first level, each run within its call budget (a quarter of it
// per thread), restarts in between.
func TestPrunerFullCoverageAcrossRuns(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := dueThread(t, ss, st, "owner", "t-big", 500, 2000, 91*day)
	big := strings.Repeat("Z", 50000) // one 50,000-character message: split, never cut
	if _, err := ss.AddMessage(key, "assistant", big, nil); err != nil {
		t.Fatal(err)
	}
	c := newClk()
	enableLongAgo(t, st, c, threads.DeletionOn)
	sum := &fakeSummarizer{}
	runs := 0
	for ; runs < 40 && exists(t, st, "owner", "t-big"); runs++ {
		if runs%3 == 2 {
			c.restart()
		}
		p := pruner(st, sum, fakeGate{}, c)
		p.MaxCalls = 80
		rep := run(t, p)
		if rep.ModelCalls > 20 {
			t.Fatalf("run %d made %d calls (a quarter of 80 per thread)", runs, rep.ModelCalls)
		}
		c.pass(day + time.Minute)
	}
	if exists(t, st, "owner", "t-big") || runs < 4 {
		t.Fatalf("not deleted after %d runs", runs)
	}
	seen := map[string]int{}
	zs := 0
	for _, pr := range sum.prompts {
		if !strings.Contains(pr, "of a conversation is between") {
			continue
		}
		for _, mk := range markRe.FindAllString(pr, -1) {
			seen[mk]++
		}
		zs += strings.Count(pr, "Z")
	}
	for i := 0; i < 500; i++ {
		if k := fmt.Sprintf("<t-big-%04d>", i); seen[k] != 1 {
			t.Fatalf("%s read %d times", k, seen[k])
		}
	}
	if zs != len(big) {
		t.Fatalf("the long message: %d of %d characters read", zs, len(big))
	}
	m, _ := st.MemoFor(ctx, "owner", key)
	if m.Kind != threads.MemoKindSummary || m.Coverage != threads.CoverageFull || m.CharsRead != m.TotalChars || m.ChunksRead < 60 || m.Notes == "" {
		t.Fatalf("memo = %+v", m)
	}
}

// Smaller threads go first; one principal's huge thread does not take
// the other principal's share of a run.
func TestPrunerFairness(t *testing.T) {
	ss, st := newStores(t)
	dueThread(t, ss, st, "owner", "t-huge", 200, 2000, 92*day)
	mid := dueThread(t, ss, st, "m_ana", "t-mid", 4, 6000, 91*day)
	dueThread(t, ss, st, "owner", "t-small", 2, 50, 91*day)
	c := newClk()
	enableLongAgo(t, st, c, threads.DeletionOn)
	sum := &fakeSummarizer{}
	p := pruner(st, sum, fakeGate{}, c)
	p.MaxCalls = 12
	rep := run(t, p)
	if len(rep.Items) != 3 || rep.Items[0].ThreadID != "t-small" || rep.Items[2].ThreadID != "t-huge" {
		t.Fatalf("order = %+v", rep.Items)
	}
	c.pass(day + time.Minute)
	rep = run(t, p)
	if m, _ := st.MemoFor(context.Background(), "m_ana", mid); m.State != threads.MemoReady || reason(rep, "t-mid") != threads.ReasonReview ||
		reason(rep, "t-huge") != threads.ReasonRunLimit || rep.ModelCalls > 12 {
		t.Fatalf("second run: %+v", rep)
	}
	if sum.opens["m_ana"] != 1 {
		t.Fatalf("opens = %v", sum.opens)
	}
}

// A thread that changes while its summary is in progress starts again;
// one unarchived and archived again during memo writing, or whose
// setting changed, is not deleted.
func TestPrunerChangedMidway(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := dueThread(t, ss, st, "owner", "t-a", 20, 3000, 91*day)
	c := newClk()
	enableLongAgo(t, st, c, threads.DeletionOn)
	run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c))
	c.pass(day + time.Minute)
	p := pruner(st, &fakeSummarizer{}, fakeGate{}, c)
	p.MaxCalls = 8 // 2 per thread
	run(t, p)
	if m, _ := st.MemoFor(ctx, "owner", key); m.ChunksRead != 2 {
		t.Fatalf("partial = %+v", m)
	}
	ss.AddMessage(key, "user", "one more", nil)
	p.MaxCalls = 4 // 1 per thread
	run(t, p)
	if m, _ := st.MemoFor(ctx, "owner", key); m.ChunksRead != 1 || m.Cov.Messages != 21 {
		t.Fatalf("a changed thread did not start again: %+v", m)
	}

	// Unarchived and archived again while its memo is written.
	dueThread(t, ss, st, "owner", "t-b", 2, 20000, 91*day)
	c.pass(day + time.Minute)
	run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c))
	c.pass(day + time.Minute)
	flip := &fakeSummarizer{hook: func(n int) {
		if n == 1 {
			st.Unarchive(ctx, "owner", "t-b")
			st.Archive(ctx, "owner", "t-b", threads.ArchivedByUser)
			setArchivedAt(t, ss.DB(), "owner", "t-b", time.Now().Add(-91*day+time.Second))
		}
	}}
	run(t, pruner(st, flip, fakeGate{}, c))
	if !exists(t, st, "owner", "t-b") {
		t.Fatal("deleted after unarchive and re-archive during memo writing")
	}
	// The setting raised while the memo is written.
	dueThread(t, ss, st, "owner", "t-c", 2, 20000, 91*day)
	c.pass(day + time.Minute)
	run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, c))
	c.pass(day + time.Minute)
	raise := &fakeSummarizer{hook: func(n int) {
		if n == 1 {
			st.SetRetentionChoice(ctx, "owner", 365)
		}
	}}
	run(t, pruner(st, raise, fakeGate{}, c))
	if !exists(t, st, "owner", "t-c") {
		t.Fatal("deleted after the setting was raised during the run")
	}
}

// DeleteWithMemo re-checks inside its transaction: mode, enable grace,
// current retention (longer, forever), grace, archive, memo.
func TestDeleteWithMemoRechecks(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	dueThread(t, ss, st, "owner", "t-a", 2, 50, 91*day)
	th, _ := st.Get(ctx, "owner", "t-a")
	cov, _ := st.CoverageOf(ctx, th)
	now := time.Now()
	m, err := st.SaveMemo(ctx, th, cov, threads.MemoResult{Summary: "x", Kind: threads.MemoKindVerbatim})
	if err != nil {
		t.Fatal(err)
	}
	chk := threads.DeleteCheck{Days: days, Now: now, Grace: threads.DueGrace, Mode: threads.DeletionOn}
	try := func(name string, c threads.DeleteCheck) {
		t.Helper()
		if _, err := st.DeleteWithMemo(ctx, th, m.ID, c, deleteSession); !errors.Is(err, threads.ErrChanged) || !exists(t, st, "owner", "t-a") {
			t.Fatalf("%s: %v", name, err)
		}
	}
	try("never enabled", chk)
	st.ApplyDeletionMode(ctx, threads.DeletionOn, now.Add(-day))
	try("within the enable grace", chk)
	st.ApplyDeletionMode(ctx, threads.DeletionOff, now)
	st.ApplyDeletionMode(ctx, threads.DeletionOn, now.Add(-15*day))
	try("never seen due", chk)
	st.ObserveDue(ctx, th, 90, now.Add(-day-time.Minute))
	off := chk
	off.Mode = threads.DeletionOff
	try("mode off", off)
	for name, d := range map[string]int{"longer": 365, "forever": threads.Forever} {
		c := chk
		c.Days = func(string, *int) int { return d }
		try(name, c)
	}
	st.SetRetentionChoice(ctx, "owner", 180) // also forgets the due record
	try("after a setting change", chk)
	st.SetRetentionChoice(ctx, "owner", 90)
	st.ObserveDue(ctx, th, 90, now.Add(-day-time.Minute))
	ss.AddMessage(th.SessionKey, "user", "late", nil)
	try("a message since the memo", chk)
	cov, _ = st.CoverageOf(ctx, th)
	m, _ = st.SaveMemo(ctx, th, cov, threads.MemoResult{Summary: "x", Kind: threads.MemoKindVerbatim})
	if _, err := st.DeleteMemo(ctx, "owner", m.ID, nil); err != nil {
		t.Fatal(err)
	}
	try("deleted memo", chk)
	m, _ = st.SaveMemo(ctx, th, cov, threads.MemoResult{Summary: "x", Kind: threads.MemoKindVerbatim})
	st.Unarchive(ctx, "owner", "t-a")
	try("unarchived", chk)
	if kept, err := st.MemoFor(ctx, "owner", th.SessionKey); err != nil || kept.State != threads.MemoReady {
		t.Fatalf("an unarchived thread's memo = %+v %v", kept, err)
	}
	if count(t, ss.DB(), `SELECT COUNT(*) FROM thread_due`) != 0 {
		t.Fatal("unarchive kept the due record")
	}
	// Each other in-transaction re-check, on a thread otherwise deletable
	// (review round 4): kept meanwhile, archived by the gateway, a Main's
	// home session, a summary under deletion verbatim or within its
	// review, and the session gone.
	bkey := dueThread(t, ss, st, "owner", "t-b", 2, 50, 91*day)
	tb, _ := st.Get(ctx, "owner", "t-b")
	bcov, _ := st.CoverageOf(ctx, tb)
	st.ObserveDue(ctx, tb, 90, now.Add(-day-time.Minute))
	mb, _ := st.SaveMemo(ctx, tb, bcov, threads.MemoResult{Summary: "x", Kind: threads.MemoKindVerbatim})
	tryB := func(name string, c threads.DeleteCheck) {
		t.Helper()
		if _, err := st.DeleteWithMemo(ctx, tb, mb.ID, c, deleteSession); !errors.Is(err, threads.ErrChanged) || !exists(t, st, "owner", "t-b") {
			t.Fatalf("%s: %v", name, err)
		}
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := ss.DB().Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE threads SET keep = 1 WHERE id = 't-b'`)
	tryB("kept meanwhile", chk)
	exec(`UPDATE threads SET keep = 0, archived_by = 'system' WHERE id = 't-b'`)
	tryB("archived by the gateway", chk)
	exec(`UPDATE threads SET archived_by = 'user' WHERE id = 't-b'`)
	exec(`INSERT INTO threads (id, principal, session_key, home_session_key, main, created_at, updated_at)
		VALUES ('t-main-x', 'm_zed', 'k-main-x', ?, 1, '2026-01-01 00:00:00.000000000', '2026-01-01 00:00:00.000000000')`, bkey)
	tryB("a Main's home session", chk)
	exec(`DELETE FROM threads WHERE id = 't-main-x'`)
	sm, _ := st.SaveMemo(ctx, tb, bcov, threads.MemoResult{Summary: "x", Kind: threads.MemoKindSummary, At: now.Add(-2 * day)})
	verb := chk
	verb.Mode = threads.DeletionVerbatim
	tryB("a summary under deletion verbatim", verb)
	tryB("a summary within its review", chk)
	quick := chk
	quick.SummaryReview = day
	if _, err := st.DeleteWithMemo(ctx, tb, sm.ID, quick, deleteSession); err != nil || exists(t, st, "owner", "t-b") {
		t.Fatalf("a reviewed summary: %v", err)
	}
	// The session gone (a thread without messages, so its coverage stays).
	ckey := dueThread(t, ss, st, "owner", "t-c", 0, 0, 91*day)
	tc, _ := st.Get(ctx, "owner", "t-c")
	ccov, _ := st.CoverageOf(ctx, tc)
	st.ObserveDue(ctx, tc, 90, now.Add(-day-time.Minute))
	mc, _ := st.SaveMemo(ctx, tc, ccov, threads.MemoResult{Summary: "x", Kind: threads.MemoKindVerbatim})
	exec(`DELETE FROM sessions WHERE key = ?`, ckey)
	if _, err := st.DeleteWithMemo(ctx, tc, mc.ID, chk, deleteSession); !errors.Is(err, threads.ErrChanged) || !exists(t, st, "owner", "t-c") {
		t.Fatalf("session gone: %v", err)
	}

	// Unreadable due_seen_at is "not seen".
	st.Archive(ctx, "owner", "t-a", threads.ArchivedByUser)
	setArchivedAt(t, ss.DB(), "owner", "t-a", time.Now().Add(-91*day))
	th, _ = st.Get(ctx, "owner", "t-a")
	if _, err := ss.DB().Exec(`INSERT INTO thread_due (principal, session_key, thread_id, archived_at, days, due_seen_at)
		VALUES ('owner', ?, 't-a', ?, 90, 'garbage')`, th.SessionKey, th.ArchivedAt.UTC().Format(threads.StoredTimeLayout)); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := st.DueSeen(ctx, th, 90); ok || err != nil {
		t.Fatalf("garbage due_seen_at read as seen: %v %v", ok, err)
	}
}

// Memos are scoped by principal; Brain copies go to their own principal
// only, after the delete; a failed search purge is retried; a member
// purge takes the member's memo rows and returns pending purge keys;
// memos keep the media their threads referenced.
func TestMemoScopingPurgeAndMemberPurge(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := dueThread(t, ss, st, "m_ana", "t-a", 2, 50, 91*day)
	okey := dueThread(t, ss, st, "owner", "t-o", 0, 0, 91*day)
	ss.AddMessage(okey, "user", "see this", map[string]string{threads.MetadataMediaIDs: "img1,img2"})
	c := newClk()
	enableLongAgo(t, st, c, threads.DeletionOn)
	brain := &fakeBrain{}
	fails := true
	p := pruner(st, &fakeSummarizer{}, fakeGate{}, c)
	p.Brain = brain
	p.Purge = func(context.Context, string) error {
		if fails {
			return errors.New("search.db busy")
		}
		return nil
	}
	run(t, p)
	if len(brain.got) != 0 {
		t.Fatal("a Brain copy written before the thread was deleted")
	}
	c.pass(day + time.Minute)
	if rep := run(t, p); rep.Deleted != 2 {
		t.Fatalf("run = %+v", rep)
	}
	if len(brain.got["m_ana"]) != 1 || len(brain.got["owner"]) != 1 {
		t.Fatalf("brain writes = %v", brain.got)
	}
	if ids, _ := st.MemoMediaIDs(ctx); strings.Join(ids, ",") != "img1,img2" {
		t.Fatalf("memo media = %v", ids)
	}
	if n := outbox(t, ss.DB(), threads.OutboxPurge); n != 2 {
		t.Fatalf("pending purges = %d", n)
	}
	id := threads.MemoID("m_ana", key)
	for _, who := range []string{"owner", "m_bob"} {
		if _, err := st.Memo(ctx, who, id); !errors.Is(err, threads.ErrNotFound) {
			t.Fatalf("%s read m_ana's memo: %v", who, err)
		}
		if _, err := st.DeleteMemo(ctx, who, id, nil); !errors.Is(err, threads.ErrNotFound) {
			t.Fatalf("%s deleted m_ana's memo: %v", who, err)
		}
	}
	if hits, _ := st.SearchMemos(ctx, "m_bob", "t-a", 10); len(hits) != 0 {
		t.Fatalf("m_bob found %d memos", len(hits))
	}
	// The member purge returns the still-pending key and removes the rows
	// (the queued purge stays for the gateway: purging twice is harmless).
	st.AddMemoSpend(ctx, "m_ana", "2026-01-01", 0.5)
	res, err := sessions.PurgePrincipalSessions(ctx, ss.DB(), "m_ana")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(res.SessionKeys, ","), key) || res.Memos != 1 {
		t.Fatalf("purge result: keys %v memos %d", res.SessionKeys, res.Memos)
	}
	for _, table := range []string{"thread_memos", "thread_memo_spend", "thread_due"} {
		if n := count(t, ss.DB(), `SELECT COUNT(*) FROM `+table+` WHERE principal = 'm_ana'`); n != 0 {
			t.Fatalf("%s rows of a purged member: %d", table, n)
		}
	}
	fails = false
	c.pass(day)
	if rep := run(t, p); rep.Purged != 2 || outbox(t, ss.DB(), threads.OutboxPurge) != 0 {
		t.Fatalf("purges retried = %+v", rep)
	}
}
