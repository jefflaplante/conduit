package storetest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"conduit/internal/sessions"
	"conduit/internal/threads"
)

// fakeSummarizer counts opens and calls; refuse or fail make it refuse an
// open or fail a call.
type fakeSummarizer struct {
	mu      sync.Mutex
	opens   map[string]int
	calls   int
	refuse  error
	fail    error
	perCall float64
	closed  map[string]float64
}

func (f *fakeSummarizer) Open(_ context.Context, principalID string) (threads.MemoSession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.opens == nil {
		f.opens, f.closed = map[string]int{}, map[string]float64{}
	}
	f.opens[principalID]++
	if f.refuse != nil {
		return nil, f.refuse
	}
	return &fakeSession{f: f, p: principalID}, nil
}

type fakeSession struct {
	f    *fakeSummarizer
	p    string
	cost float64
}

func (s *fakeSession) Call(_ context.Context, prompt string) (string, error) {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	s.f.calls++
	s.cost += s.f.perCall
	if s.f.fail != nil {
		return "", s.f.fail
	}
	if !strings.Contains(prompt, "<<<") {
		return "", errors.New("prompt without fenced material")
	}
	return "Summary of the discussion about Acme.", nil
}

func (s *fakeSession) Model() string { return "test-model" }
func (s *fakeSession) Close() float64 {
	s.f.mu.Lock()
	defer s.f.mu.Unlock()
	s.f.closed[s.p] += s.cost
	return s.cost
}

type fakeGate struct{ f threads.Facts }

func (g fakeGate) Facts(string) threads.Facts { return g.f }

type fakeBrain struct{ got map[string][]string } // principal -> keys

func (b *fakeBrain) WriteMemo(_ context.Context, principalID, key, _ string) error {
	if principalID == "m_noBrain" {
		return threads.ErrNoBrain
	}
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

func pruner(st *threads.Store, s threads.Summarizer, g threads.Gate) *threads.Pruner {
	policy := threads.RetentionPolicy{DefaultDays: 90}
	return &threads.Pruner{
		Store: st, Summarizer: s, Gate: g, MaxModelMemos: 10, DeleteSession: deleteSession,
		Days: func(p string, chosen *int) int { return policy.Effective(strings.HasPrefix(p, "m_"), chosen) },
	}
}

// dueThread creates an archived thread of who archived 91 days ago with n
// user/assistant messages.
func dueThread(t *testing.T, ss *sessions.Store, st *threads.Store, who, id string, n int) string {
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
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		if _, err := ss.AddMessage(key, role, fmt.Sprintf("message %d about Acme", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, _, err := st.Archive(ctx, who, id); err != nil {
		t.Fatal(err)
	}
	setArchivedAt(t, ss.DB(), who, id, time.Now().Add(-91*24*time.Hour))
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

// A short thread gets a memo without a model call, then is deleted with
// its session and messages; the memo outlives it. A dry run first plans
// and changes nothing.
func TestPrunerTrivialMemoThenDelete(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := dueThread(t, ss, st, "owner", "t-short", 2)
	sum := &fakeSummarizer{}
	dry := pruner(st, sum, fakeGate{})
	dry.DryRun = true
	rep, err := dry.Run(ctx)
	if err != nil || rep.Due != 1 || rep.Items[0].Action != threads.ActWouldSummary || !exists(t, st, "owner", "t-short") {
		t.Fatalf("dry run = %+v %v", rep, err)
	}
	if _, err := st.MemoFor(ctx, "owner", key); !errors.Is(err, threads.ErrNotFound) {
		t.Fatalf("dry run wrote a memo: %v", err)
	}
	brain := &fakeBrain{}
	p := pruner(st, sum, fakeGate{})
	p.Brain = brain
	var deleted []string
	p.Deleted = func(th threads.Thread, _ int64) { deleted = append(deleted, th.ID) }
	rep, err = p.Run(ctx)
	if err != nil || rep.Deleted != 1 || rep.MemosWritten != 1 || rep.ModelMemos != 0 || len(deleted) != 1 {
		t.Fatalf("run = %+v %v", rep, err)
	}
	if sum.calls != 0 || len(sum.opens) != 0 {
		t.Fatalf("a short thread made model calls: %d opens %v", sum.calls, sum.opens)
	}
	if exists(t, st, "owner", "t-short") || count(t, ss.DB(), `SELECT COUNT(*) FROM sessions WHERE key = ?`, key) != 0 ||
		count(t, ss.DB(), `SELECT COUNT(*) FROM messages WHERE session_key = ?`, key) != 0 {
		t.Fatal("thread, session or messages left")
	}
	m, err := st.MemoFor(ctx, "owner", key)
	if err != nil || m.State != threads.MemoDeleted || m.DeletedAt.IsZero() || m.Model != "" ||
		!strings.HasPrefix(m.Summary, "Short conversation.") || m.MessageCount != 2 {
		t.Fatalf("memo = %+v %v", m, err)
	}
	if len(brain.got["owner"]) != 1 || m.BrainKey != brain.got["owner"][0] {
		t.Fatalf("brain = %v key %q", brain.got, m.BrainKey)
	}
	list, _, err := st.Memos(ctx, "owner", "", 10)
	if err != nil || len(list) != 1 {
		t.Fatalf("memo list = %v %v", list, err)
	}
	if hits, err := st.SearchMemos(ctx, "owner", "acme", 10); err != nil || len(hits) != 1 {
		t.Fatalf("search = %v %v", hits, err)
	}
}

// No memo, no deletion: a refused summariser (member over budget), a
// failed model call and draining all leave the thread, and a failure
// backs off.
func TestPrunerNoDeletionWithoutMemo(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := dueThread(t, ss, st, "m_ana", "t-long", 6)

	refused := &fakeSummarizer{refuse: &threads.ReasonError{Reason: "over_budget", Err: errors.New("budget")}}
	rep, _ := pruner(st, refused, fakeGate{}).Run(ctx)
	if rep.Deleted != 0 || rep.Items[0].Reason != "over_budget" || !exists(t, st, "m_ana", "t-long") {
		t.Fatalf("over budget = %+v", rep)
	}
	m, err := st.MemoFor(ctx, "m_ana", key)
	if err != nil || m.State != threads.MemoWaiting || m.Reason != "over_budget" || !m.NextAttempt.After(time.Now()) || m.Attempts != 1 {
		t.Fatalf("waiting memo = %+v %v", m, err)
	}
	// Backoff: the next run does not try again yet.
	again := &fakeSummarizer{}
	rep, _ = pruner(st, again, fakeGate{}).Run(ctx)
	if len(again.opens) != 0 || rep.Items[0].Reason != "over_budget" || !exists(t, st, "m_ana", "t-long") {
		t.Fatalf("retried during backoff: %+v opens %v", rep, again.opens)
	}

	// After the backoff a failing model call still deletes nothing and
	// records its cost.
	if _, err := ss.DB().Exec(`UPDATE thread_memos SET next_attempt_at = ? WHERE principal = 'm_ana'`,
		time.Now().Add(-time.Minute).UTC().Format(threads.StoredTimeLayout)); err != nil {
		t.Fatal(err)
	}
	failing := &fakeSummarizer{fail: errors.New("provider down"), perCall: 0.01}
	rep, _ = pruner(st, failing, fakeGate{}).Run(ctx)
	if rep.Deleted != 0 || rep.Items[0].Reason != "model_error" || !exists(t, st, "m_ana", "t-long") {
		t.Fatalf("model error = %+v", rep)
	}
	if m, _ := st.MemoFor(ctx, "m_ana", key); m.Attempts != 2 || m.CostUSD <= 0 || failing.closed["m_ana"] <= 0 {
		t.Fatalf("after a model error: %+v closed %v", m, failing.closed)
	}

	// Draining: nothing is opened and the run stops.
	if _, err := ss.DB().Exec(`UPDATE thread_memos SET next_attempt_at = NULL WHERE principal = 'm_ana'`); err != nil {
		t.Fatal(err)
	}
	dueThread(t, ss, st, "owner", "t-other", 6)
	draining := &fakeSummarizer{}
	rep, _ = pruner(st, draining, fakeGate{f: threads.Facts{Draining: true}}).Run(ctx)
	if len(draining.opens) != 0 || len(rep.Items) != 1 || rep.Items[0].Reason != threads.BlockDraining {
		t.Fatalf("draining = %+v opens %v", rep, draining.opens)
	}
	if !exists(t, st, "m_ana", "t-long") || !exists(t, st, "owner", "t-other") {
		t.Fatal("deleted while draining")
	}
}

// A crash between the memo commit and the delete: the next run deletes
// without summarising again. A thread that changed after its memo is
// summarised again.
func TestPrunerCrashBetweenAndChanged(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	dueThread(t, ss, st, "owner", "t-a", 6)
	dueThread(t, ss, st, "owner", "t-b", 6)
	for _, id := range []string{"t-a", "t-b"} {
		th, _ := st.Get(ctx, "owner", id)
		if _, err := st.SaveMemo(ctx, th, "Earlier memo.", "test-model", 0.02); err != nil {
			t.Fatal(err)
		}
	}
	// t-b gets a message after its memo (as an unarchive + turn + archive
	// would leave it).
	tb, _ := st.Get(ctx, "owner", "t-b")
	time.Sleep(5 * time.Millisecond)
	if _, err := ss.AddMessage(tb.SessionKey, "user", "one more", nil); err != nil {
		t.Fatal(err)
	}
	sum := &fakeSummarizer{}
	rep, err := pruner(st, sum, fakeGate{}).Run(ctx)
	if err != nil || rep.Deleted != 2 || rep.ModelMemos != 1 || sum.opens["owner"] != 1 {
		t.Fatalf("run = %+v %v opens %v", rep, err, sum.opens)
	}
	mb, _ := st.MemoFor(ctx, "owner", tb.SessionKey)
	if mb.Summary == "Earlier memo." || mb.MessageCount != 7 || mb.State != threads.MemoDeleted {
		t.Fatalf("changed thread's memo = %+v", mb)
	}
}

// The delete transaction re-checks the thread and its memo: a memo
// deleted meanwhile, or a thread unarchived, keeps the thread.
func TestDeleteWithMemoRechecks(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	dueThread(t, ss, st, "owner", "t-a", 2)
	th, _ := st.Get(ctx, "owner", "t-a")
	m, err := st.SaveMemo(ctx, th, "Memo.", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteMemo(ctx, "owner", m.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteWithMemo(ctx, th, m, deleteSession); !errors.Is(err, threads.ErrChanged) {
		t.Fatalf("deleted memo: %v", err)
	}
	m, _ = st.SaveMemo(ctx, th, "Memo.", "", 0)
	if _, _, _, err := st.Unarchive(ctx, "owner", "t-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DeleteWithMemo(ctx, th, m, deleteSession); !errors.Is(err, threads.ErrChanged) || !exists(t, st, "owner", "t-a") {
		t.Fatalf("unarchived: %v", err)
	}
	if kept, err := st.MemoFor(ctx, "owner", th.SessionKey); err != nil || kept.State != threads.MemoReady {
		t.Fatalf("an unarchived thread's memo = %+v %v", kept, err)
	}
}

// Main, kept, open, not-due, running and approval-pending threads are
// never deleted, and the current retention setting applies.
func TestPrunerNeverDeletes(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	dueThread(t, ss, st, "owner", "t-kept", 2)
	if _, _, _, err := st.SetKeep(ctx, "owner", "t-kept", true); err != nil {
		t.Fatal(err)
	}
	st.Create(ctx, "owner", "t-open", "open", false, session(t, ss, "u1"))
	dueThread(t, ss, st, "owner", "t-due", 2)
	for _, f := range []threads.Facts{{Busy: true}, {ApprovalPending: true}} {
		rep, _ := pruner(st, &fakeSummarizer{}, fakeGate{f: f}).Run(ctx)
		if rep.Deleted != 0 || len(rep.Items) != 1 || rep.Items[0].ThreadID != "t-due" {
			t.Fatalf("facts %+v: %+v", f, rep)
		}
	}
	// A longer setting chosen before the run keeps it.
	if err := st.SetRetentionChoice(ctx, "owner", 365); err != nil {
		t.Fatal(err)
	}
	rep, _ := pruner(st, &fakeSummarizer{}, fakeGate{}).Run(ctx)
	if rep.Due != 0 || !exists(t, st, "owner", "t-due") || !exists(t, st, "owner", "t-kept") || !exists(t, st, "owner", "t-open") {
		t.Fatalf("365 days: %+v", rep)
	}
	now := time.Now()
	main := threads.Thread{Main: true}
	if b := threads.Blocker(main, 1, now, threads.Facts{}); b != threads.BlockMain {
		t.Fatalf("main blocker = %q", b)
	}
}

// At most MaxModelMemos model memos per run; transcripts are chunked
// within MaxModelCalls; each principal's calls are opened for it.
func TestPrunerRunLimitAndChunks(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	for i := 0; i < 3; i++ {
		dueThread(t, ss, st, "owner", fmt.Sprintf("t-%d", i), 4)
	}
	big := dueThread(t, ss, st, "m_ana", "t-big", 0)
	long := strings.Repeat("Acme report line. ", 2000)
	for i := 0; i < 60; i++ {
		ss.AddMessage(big, []string{"user", "assistant"}[i%2], long, nil)
	}
	sum := &fakeSummarizer{}
	p := pruner(st, sum, fakeGate{})
	p.MaxModelMemos = 2
	rep, err := p.Run(ctx)
	if err != nil || rep.ModelMemos != 2 || rep.Deleted != 2 {
		t.Fatalf("run = %+v %v", rep, err)
	}
	limited := 0
	for _, it := range rep.Items {
		if it.Reason == threads.ReasonRunLimit {
			limited++
		}
	}
	if limited != 2 {
		t.Fatalf("run-limited = %d (%+v)", limited, rep.Items)
	}
	sum2 := &fakeSummarizer{}
	p = pruner(st, sum2, fakeGate{})
	rep, _ = p.Run(ctx)
	if rep.Deleted != 2 || sum2.opens["m_ana"] != 1 || sum2.calls > threads.MaxModelCalls+1 {
		t.Fatalf("second run = %+v opens %v calls %d", rep, sum2.opens, sum2.calls)
	}
}

// Memos are scoped by principal in SQL.
func TestMemoScoping(t *testing.T) {
	ctx := context.Background()
	ss, st := newStores(t)
	key := dueThread(t, ss, st, "m_ana", "t-a", 2)
	dueThread(t, ss, st, "owner", "t-o", 2)
	brain := &fakeBrain{}
	p := pruner(st, &fakeSummarizer{}, fakeGate{})
	p.Brain = brain
	if rep, _ := p.Run(ctx); rep.Deleted != 2 {
		t.Fatalf("run = %+v", rep)
	}
	if len(brain.got["m_ana"]) != 1 || len(brain.got["owner"]) != 1 {
		t.Fatalf("brain writes = %v", brain.got)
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
	if hits, _ := st.SearchMemos(ctx, "m_bob", "acme", 10); len(hits) != 0 {
		t.Fatalf("m_bob found %d memos", len(hits))
	}
	if list, _, _ := st.Memos(ctx, "owner", "", 10); len(list) != 1 {
		t.Fatalf("owner lists %d memos", len(list))
	}
	if _, err := st.Memo(ctx, "m_ana", id); err != nil {
		t.Fatal(err)
	}
}
