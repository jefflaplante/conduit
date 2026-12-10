package storetest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"conduit/internal/sessions"
	"conduit/internal/threads"
)

// Retention with memos (decision 8, review of PR #68) against a migrated
// gateway DB.

const day = 24 * time.Hour

// fakeSummarizer answers notes and a valid memo. refuse makes Open
// refuse; fail(n) may fail call n (1-based, across sessions); hook runs
// before each call.
type fakeSummarizer struct {
	mu      sync.Mutex
	opens   map[string]int
	prompts []string // successful calls only
	calls   int
	refuse  error
	fail    func(n int) error
	hook    func(n int)
	perCall float64
}

func (f *fakeSummarizer) Open(_ context.Context, principalID string) (threads.MemoSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.opens == nil {
		f.opens = map[string]int{}
	}
	f.opens[principalID]++
	if f.refuse != nil {
		return nil, f.refuse
	}
	return &fakeSession{f: f}, nil
}

type fakeSession struct {
	f    *fakeSummarizer
	cost float64
}

func (s *fakeSession) Call(_ context.Context, prompt string) (threads.Answer, error) {
	f := s.f
	f.mu.Lock()
	f.calls++
	n := f.calls
	hook, fail := f.hook, f.fail
	f.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	s.cost += f.perCall
	if fail != nil {
		if err := fail(n); err != nil {
			return threads.Answer{}, err
		}
	}
	f.mu.Lock()
	f.prompts = append(f.prompts, prompt)
	f.mu.Unlock()
	if strings.Contains(prompt, "Write the memo") {
		return threads.Answer{Text: "Discussed: Acme planning.\nDecisions: none.\nOpen items: none.\nNotable facts: " +
			strings.Repeat("Acme ", 100), Stop: "end_turn"}, nil
	}
	return threads.Answer{Text: "Notes about Acme " + strings.Repeat("n", 1200), Stop: "end_turn"}, nil
}

func (s *fakeSession) Model() string  { return "model-a" }
func (s *fakeSession) Cost() float64  { return s.cost }
func (s *fakeSession) Close() float64 { return s.cost }

type fakeGate struct{ f threads.Facts }

func (g fakeGate) Facts(string) threads.Facts { return g.f }

type fakeBrain struct{ got map[string][]string } // principal -> keys

func (b *fakeBrain) WriteMemo(_ context.Context, principalID, key string, _ threads.Memo) error {
	if b.got == nil {
		b.got = map[string][]string{}
	}
	b.got[principalID] = append(b.got[principalID], key)
	return nil
}

func deleteSession(ctx context.Context, tx *sql.Tx, key string) error {
	tables, err := sessions.DetectDependentTables(ctx, tx)
	if err != nil {
		return err
	}
	return sessions.DeleteSessionWithSurfaceTx(ctx, tx, key, tables)
}

var policy = threads.RetentionPolicy{DefaultDays: 90}

func days(p string, chosen *int) int { return policy.Effective(strings.HasPrefix(p, "m_"), chosen) }

// pruner returns a Pruner whose clock is *now.
func pruner(st *threads.Store, s threads.Summarizer, g threads.Gate, now *time.Time) *threads.Pruner {
	return &threads.Pruner{
		Store: st, Summarizer: s, Gate: g, MaxCalls: 1000, DeleteSession: deleteSession, Days: days,
		Now: func() time.Time { return *now },
	}
}

// dueThread creates an archived thread of who, archived ago, with n
// user/assistant messages of size characters, and returns its session.
func dueThread(t *testing.T, ss *sessions.Store, st *threads.Store, who, id string, n, size int, ago time.Duration) string {
	t.Helper()
	ctx := context.Background()
	user := "u1"
	if who != "owner" {
		user = "principal:" + who
	}
	key := session(t, ss, user)
	if _, _, _, err := st.Create(ctx, who, id, "Talk "+id, false, key); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		body := fmt.Sprintf("<%s-%04d> ", id, i)
		body += strings.Repeat("a", max(size-len(body), 0))
		if _, err := ss.AddMessage(key, []string{"user", "assistant"}[i%2], body, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, _, err := st.Archive(ctx, who, id, threads.ArchivedByUser); err != nil {
		t.Fatal(err)
	}
	setArchivedAt(t, ss.DB(), who, id, time.Now().Add(-ago))
	return key
}

func exists(t *testing.T, st *threads.Store, who, id string) bool {
	t.Helper()
	_, err := st.Get(context.Background(), who, id)
	if err != nil && !errors.Is(err, threads.ErrNotFound) {
		t.Fatal(err)
	}
	return err == nil
}

func count(t *testing.T, db *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func run(t *testing.T, p *threads.Pruner) threads.Report {
	t.Helper()
	rep, err := p.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return rep
}

// A short thread is its own memo (no model call), deleted only on a run
// at least DueGrace after the first that saw it due; purge, Brain copy
// and audit follow the delete.
func TestPrunerVerbatimTwoPhase(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := dueThread(t, ss, st, "owner", "t-short", 3, 50, 91*day)
	now := time.Now()
	sum := &fakeSummarizer{}
	brain := &fakeBrain{}
	var purged []string
	var events []string
	p := pruner(st, sum, fakeGate{}, &now)
	p.Brain = brain
	p.Purge = func(_ context.Context, k string) error { purged = append(purged, k); return nil }
	p.Audit = func(ev map[string]any) {
		for _, v := range ev {
			if s, ok := v.(string); ok && strings.Contains(s, "Acme") {
				t.Errorf("audit line carries text: %v", ev)
			}
		}
		events = append(events, ev["event"].(string))
	}

	dry := pruner(st, sum, fakeGate{}, &now)
	dry.DryRun = true
	if rep := run(t, dry); rep.Items[0].Reason != threads.ReasonGrace || rep.Items[0].DeleteAfter.Before(now.Add(day-time.Minute)) {
		t.Fatalf("dry run = %+v", rep)
	}
	if rep := run(t, p); rep.Deleted != 0 || rep.Items[0].Reason != threads.ReasonGrace {
		t.Fatalf("first run = %+v", rep)
	}
	now = now.Add(23 * time.Hour)
	if rep := run(t, p); rep.Deleted != 0 || !exists(t, st, "owner", "t-short") {
		t.Fatalf("run before the grace = %+v", rep)
	}
	now = now.Add(time.Hour + time.Minute)
	rep := run(t, p)
	if rep.Deleted != 1 || rep.MemosWritten != 1 || rep.ModelCalls != 0 || len(sum.opens) != 0 {
		t.Fatalf("run after the grace = %+v opens %v", rep, sum.opens)
	}
	if exists(t, st, "owner", "t-short") || count(t, ss.DB(), `SELECT COUNT(*) FROM messages WHERE session_key = ?`, key) != 0 ||
		count(t, ss.DB(), `SELECT COUNT(*) FROM thread_due`) != 0 {
		t.Fatal("thread, messages or due record left")
	}
	m, err := st.MemoFor(ctx, "owner", key)
	if err != nil || m.State != threads.MemoDeleted || m.Kind != threads.MemoKindVerbatim || m.Coverage != threads.CoverageFull ||
		m.CharsRead != m.TotalChars || !strings.Contains(m.Summary, "<t-short-0002> ") || m.PurgePending {
		t.Fatalf("memo = %+v %v", m, err)
	}
	if len(purged) != 1 || purged[0] != key || len(brain.got["owner"]) != 1 || m.BrainKey != brain.got["owner"][0] {
		t.Fatalf("purged %v brain %v key %q", purged, brain.got, m.BrainKey)
	}
	if strings.Join(events, ",") != "memo_written,thread_deleted" {
		t.Fatalf("audit events = %v", events)
	}
	if hits, err := st.SearchMemos(ctx, "owner", "t-short-0001", 10); err != nil || len(hits) != 1 {
		t.Fatalf("search = %v %v", hits, err)
	}
}

// No memo, no deletion: a refused summariser (budget), a failed model
// call and draining all leave the thread. Budget refusals retry at the
// next run; model errors back off; progress made is kept.
func TestPrunerNoDeletionWithoutMemo(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := dueThread(t, ss, st, "m_ana", "t-long", 6, 4000, 91*day)
	now := time.Now()
	run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, &now)) // first seen due
	now = now.Add(day + time.Minute)

	refused := &fakeSummarizer{refuse: &threads.ReasonError{Reason: threads.ReasonBudget, Err: errors.New("budget")}}
	rep := run(t, pruner(st, refused, fakeGate{}, &now))
	m, _ := st.MemoFor(ctx, "m_ana", key)
	if rep.Deleted != 0 || rep.Items[0].Reason != threads.ReasonBudget || m.State != threads.MemoWaiting ||
		!m.NextAttempt.IsZero() || !exists(t, st, "m_ana", "t-long") {
		t.Fatalf("budget: %+v memo %+v", rep, m)
	}
	// Retried at the very next run (no backoff for budget).
	run(t, pruner(st, refused, fakeGate{}, &now))
	if refused.opens["m_ana"] != 2 {
		t.Fatalf("opens after a budget refusal = %v", refused.opens)
	}

	// A model error part way: progress kept, backoff set, nothing deleted.
	failing := &fakeSummarizer{perCall: 0.01, fail: func(n int) error {
		if n == 2 {
			return errors.New("provider down")
		}
		return nil
	}}
	rep = run(t, pruner(st, failing, fakeGate{}, &now))
	m, _ = st.MemoFor(ctx, "m_ana", key)
	if rep.Items[0].Reason != threads.ReasonModelError || m.State != threads.MemoInProgress || m.Coverage != threads.CoveragePartial ||
		m.ChunksRead != 1 || m.Attempts != 1 || !m.NextAttempt.After(now) || m.CostUSD <= 0 || !exists(t, st, "m_ana", "t-long") {
		t.Fatalf("model error: %+v memo %+v", rep, m)
	}
	// During the backoff nothing is opened.
	again := &fakeSummarizer{}
	run(t, pruner(st, again, fakeGate{}, &now))
	if len(again.opens) != 0 {
		t.Fatal("retried during the backoff")
	}

	// Draining: nothing is opened and the run stops.
	now = now.Add(2 * time.Hour)
	draining := &fakeSummarizer{}
	rep = run(t, pruner(st, draining, fakeGate{f: threads.Facts{Draining: true}}, &now))
	if len(draining.opens) != 0 || rep.Items[0].Reason != threads.BlockDraining || !exists(t, st, "m_ana", "t-long") {
		t.Fatalf("draining = %+v", rep)
	}
	// After the backoff it resumes from the saved chunk, not from the start.
	resume := &fakeSummarizer{}
	rep = run(t, pruner(st, resume, fakeGate{}, &now))
	if rep.Deleted != 1 || strings.Contains(strings.Join(resume.prompts, ""), "<t-long-0000>") {
		t.Fatalf("resume = %+v (first chunk read again: %v)", rep, strings.Contains(strings.Join(resume.prompts, ""), "<t-long-0000>"))
	}
}

var markRe = regexp.MustCompile(`<t-big-\d{4}>`)

// A large thread is read in full across runs: every message exactly once
// at the first level, each run within its call budget, a fresh Pruner
// each run (as after a restart).
func TestPrunerFullCoverageAcrossRuns(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := dueThread(t, ss, st, "owner", "t-big", 500, 2000, 91*day)
	big := strings.Repeat("Z", 50000) // one 50,000-character message: split, never cut
	if _, err := ss.AddMessage(key, "assistant", big, nil); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	sum := &fakeSummarizer{}
	runs := 0
	for ; runs < 20 && exists(t, st, "owner", "t-big"); runs++ {
		p := pruner(st, sum, fakeGate{}, &now)
		p.MaxCalls = 20
		rep := run(t, p)
		if rep.ModelCalls > 20 {
			t.Fatalf("run %d made %d calls", runs, rep.ModelCalls)
		}
		now = now.Add(day + time.Minute)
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
	if m.Kind != threads.MemoKindSummary || m.Coverage != threads.CoverageFull || m.CharsRead != m.TotalChars || m.ChunksRead < 60 {
		t.Fatalf("memo = %+v", m)
	}
}

// A thread that changes while its summary is in progress starts again;
// one unarchived and archived again during memo writing, or whose
// setting changed, is not deleted.
func TestPrunerChangedMidway(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := dueThread(t, ss, st, "owner", "t-a", 20, 3000, 91*day)
	now := time.Now()
	run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, &now))
	now = now.Add(day + time.Minute)
	p := pruner(st, &fakeSummarizer{}, fakeGate{}, &now)
	p.MaxCalls = 2
	run(t, p)
	if m, _ := st.MemoFor(ctx, "owner", key); m.ChunksRead != 2 {
		t.Fatalf("partial = %+v", m)
	}
	time.Sleep(2 * time.Millisecond)
	ss.AddMessage(key, "user", "one more", nil)
	p.MaxCalls = 1
	run(t, p)
	if m, _ := st.MemoFor(ctx, "owner", key); m.ChunksRead != 1 || m.MessageCount != 21 {
		t.Fatalf("a changed thread did not start again: %+v", m)
	}

	// Unarchived and archived again while its memo is written: the new
	// archive is not the one the memo covers, so nothing is deleted.
	dueThread(t, ss, st, "owner", "t-b", 2, 20000, 91*day) // > VerbatimChars: summarised
	now = now.Add(day + time.Minute)
	run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, &now)) // t-b first seen due
	now = now.Add(day + time.Minute)
	flip := &fakeSummarizer{hook: func(n int) {
		if n == 1 {
			st.Unarchive(ctx, "owner", "t-b")
			st.Archive(ctx, "owner", "t-b", threads.ArchivedByUser)
			setArchivedAt(t, ss.DB(), "owner", "t-b", time.Now().Add(-91*day+time.Second))
		}
	}}
	rep := run(t, pruner(st, flip, fakeGate{}, &now))
	if !exists(t, st, "owner", "t-b") {
		t.Fatalf("deleted after unarchive and re-archive: %+v", rep)
	}
	// The setting raised while the memo is written: not deleted.
	dueThread(t, ss, st, "owner", "t-c", 2, 20000, 91*day)
	now = now.Add(day + time.Minute)
	run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, &now))
	now = now.Add(day + time.Minute)
	raise := &fakeSummarizer{hook: func(n int) {
		if n == 1 {
			st.SetRetentionChoice(ctx, "owner", 365)
		}
	}}
	run(t, pruner(st, raise, fakeGate{}, &now))
	if !exists(t, st, "owner", "t-c") {
		t.Fatal("deleted after the setting was raised during the run")
	}
}

// DeleteWithMemo re-checks inside its transaction: current retention
// (longer, forever), grace, archive, and that the memo still exists.
func TestDeleteWithMemoRechecks(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	dueThread(t, ss, st, "owner", "t-a", 2, 50, 91*day)
	th, _ := st.Get(ctx, "owner", "t-a")
	now := time.Now()
	m, err := st.SaveMemo(ctx, th, threads.MemoResult{Summary: "x", Kind: threads.MemoKindVerbatim})
	if err != nil {
		t.Fatal(err)
	}
	chk := threads.DeleteCheck{Days: days, Now: now, Grace: threads.DueGrace}
	if _, err := st.DeleteWithMemo(ctx, th, m.ID, chk, deleteSession); !errors.Is(err, threads.ErrChanged) {
		t.Fatalf("never seen due: %v", err)
	}
	if _, err := st.ObserveDue(ctx, th, 90, now.Add(-day-time.Minute)); err != nil {
		t.Fatal(err)
	}
	for name, d := range map[string]int{"longer": 365, "forever": threads.Forever} {
		longer := chk
		longer.Days = func(string, *int) int { return d }
		if _, err := st.DeleteWithMemo(ctx, th, m.ID, longer, deleteSession); !errors.Is(err, threads.ErrChanged) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if err := st.SetRetentionChoice(ctx, "owner", 180); err != nil { // also forgets the due record
		t.Fatal(err)
	}
	if _, err := st.DeleteWithMemo(ctx, th, m.ID, chk, deleteSession); !errors.Is(err, threads.ErrChanged) {
		t.Fatalf("after a setting change: %v", err)
	}
	st.SetRetentionChoice(ctx, "owner", 90)
	st.ObserveDue(ctx, th, 90, now.Add(-day-time.Minute))
	if _, err := st.DeleteMemo(ctx, "owner", m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteWithMemo(ctx, th, m.ID, chk, deleteSession); !errors.Is(err, threads.ErrChanged) {
		t.Fatalf("deleted memo: %v", err)
	}
	m, _ = st.SaveMemo(ctx, th, threads.MemoResult{Summary: "x", Kind: threads.MemoKindVerbatim})
	if _, _, _, err := st.Unarchive(ctx, "owner", "t-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteWithMemo(ctx, th, m.ID, chk, deleteSession); !errors.Is(err, threads.ErrChanged) || !exists(t, st, "owner", "t-a") {
		t.Fatalf("unarchived: %v", err)
	}
	if kept, err := st.MemoFor(ctx, "owner", th.SessionKey); err != nil || kept.State != threads.MemoReady {
		t.Fatalf("an unarchived thread's memo = %+v %v", kept, err)
	}
	if count(t, ss.DB(), `SELECT COUNT(*) FROM thread_due`) != 0 {
		t.Fatal("unarchive kept the due record")
	}
}

// Lowering the setting deletes nothing for DueGrace; a clock jump or a
// clock behind skips the run.
func TestPrunerGraceAndClock(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	dueThread(t, ss, st, "owner", "t-a", 2, 50, 40*day) // not due at 90
	now := time.Now()
	p := pruner(st, &fakeSummarizer{}, fakeGate{}, &now)
	if rep := run(t, p); rep.Due != 0 {
		t.Fatalf("due at 90 days: %+v", rep)
	}
	st.SetRetentionChoice(ctx, "owner", 30)
	now = now.Add(time.Hour)
	run(t, p) // first seen due
	now = now.Add(23 * time.Hour)
	if run(t, p); !exists(t, st, "owner", "t-a") {
		t.Fatal("deleted within a day of lowering the setting")
	}
	now = now.Add(time.Hour + time.Minute)
	if rep := run(t, p); rep.Deleted != 1 {
		t.Fatalf("not deleted after the grace: %+v", rep)
	}

	// Clock jump: a thread not due yet becomes due only by a +7 day jump.
	dueThread(t, ss, st, "owner", "t-b", 2, 50, 25*day)
	run(t, p)
	now = now.Add(7 * day)
	if rep := run(t, p); rep.Skipped != threads.ClockJump || !exists(t, st, "owner", "t-b") {
		t.Fatalf("clock jump: %+v", rep)
	}
	now = now.Add(day)
	if run(t, p); !exists(t, st, "owner", "t-b") {
		t.Fatal("deleted on the first run after a jump")
	}
	// Clock behind the last run: skipped.
	behind := now.Add(-time.Hour)
	pb := pruner(st, &fakeSummarizer{}, fakeGate{}, &behind)
	if rep := run(t, pb); rep.Skipped != threads.ClockBehind {
		t.Fatalf("clock behind: %+v", rep)
	}
	now = now.Add(day + time.Minute)
	if rep := run(t, p); rep.Deleted != 1 {
		t.Fatalf("not deleted on the next good run: %+v", rep)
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
	now := time.Now()
	run(t, pruner(st, &fakeSummarizer{}, fakeGate{}, &now))
	now = now.Add(day + time.Minute)
	for _, f := range []threads.Facts{{Busy: true}, {ApprovalPending: true}} {
		rep := run(t, pruner(st, &fakeSummarizer{}, fakeGate{f: f}, &now))
		if rep.Deleted != 0 || len(rep.Items) != 1 || rep.Items[0].ThreadID != "t-due" {
			t.Fatalf("facts %+v: %+v", f, rep)
		}
	}
	if !exists(t, st, "owner", "t-due") || !exists(t, st, "owner", "t-kept") || !exists(t, st, "owner", "t-open") {
		t.Fatal("a protected thread was deleted")
	}
	if b := threads.Blocker(threads.Thread{Main: true}, 1, now, threads.Facts{}); b != threads.BlockMain {
		t.Fatalf("main blocker = %q", b)
	}
}

// Memos are scoped by principal in SQL; Brain copies go to their own
// principal only; a failed search purge is retried; a member purge takes
// the member's memo rows.
func TestMemoScopingPurgeAndMemberPurge(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := dueThread(t, ss, st, "m_ana", "t-a", 2, 50, 91*day)
	dueThread(t, ss, st, "owner", "t-o", 2, 50, 91*day)
	now := time.Now()
	brain := &fakeBrain{}
	fails := true
	p := pruner(st, &fakeSummarizer{}, fakeGate{}, &now)
	p.Brain = brain
	p.Purge = func(context.Context, string) error {
		if fails {
			return errors.New("search.db busy")
		}
		return nil
	}
	run(t, p)
	now = now.Add(day + time.Minute)
	if rep := run(t, p); rep.Deleted != 2 {
		t.Fatalf("run = %+v", rep)
	}
	if len(brain.got["m_ana"]) != 1 || len(brain.got["owner"]) != 1 {
		t.Fatalf("brain writes = %v", brain.got)
	}
	if pend, _ := st.PendingPurges(ctx); len(pend) != 2 {
		t.Fatalf("pending purges = %d", len(pend))
	}
	fails = false
	now = now.Add(day)
	if rep := run(t, p); rep.Purged != 2 {
		t.Fatalf("purges retried = %+v", rep)
	}
	id := threads.MemoID("m_ana", key)
	for _, who := range []string{"owner", "m_bob"} {
		if _, err := st.Memo(ctx, who, id); !errors.Is(err, threads.ErrNotFound) {
			t.Fatalf("%s read m_ana's memo: %v", who, err)
		}
		if _, err := st.DeleteMemo(ctx, who, id); !errors.Is(err, threads.ErrNotFound) {
			t.Fatalf("%s deleted m_ana's memo: %v", who, err)
		}
	}
	if hits, _ := st.SearchMemos(ctx, "m_bob", "t-a", 10); len(hits) != 0 {
		t.Fatalf("m_bob found %d memos", len(hits))
	}
	if list, _, _ := st.Memos(ctx, "owner", "", 10); len(list) != 1 {
		t.Fatalf("owner lists %d memos", len(list))
	}
	if err := st.AddMemoSpend(ctx, "m_ana", "2026-01-01", 0.5); err != nil {
		t.Fatal(err)
	}
	if _, err := sessions.PurgePrincipalSessions(ctx, ss.DB(), "m_ana"); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"thread_memos", "thread_memo_spend", "thread_due"} {
		if n := count(t, ss.DB(), `SELECT COUNT(*) FROM `+table+` WHERE principal = 'm_ana'`); n != 0 {
			t.Fatalf("%s rows of a purged member: %d", table, n)
		}
	}
	if count(t, ss.DB(), `SELECT COUNT(*) FROM thread_memos WHERE principal = 'owner'`) != 1 {
		t.Fatal("the owner's memo went with the member")
	}
}
