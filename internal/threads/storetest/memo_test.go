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

// Retention with memos (decision 8, reviews of PR #68) against a migrated
// gateway DB. Helpers here; the cases are in memo_*_test.go.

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
			strings.Repeat("Acme figures. ", 220), Stop: "end_turn"}, nil
	}
	return threads.Answer{Text: "The parties discussed Acme. " + strings.Repeat("n", 1200), Stop: "end_turn"}, nil
}

func (s *fakeSession) Model() string  { return "model-a" }
func (s *fakeSession) Cost() float64  { return s.cost }
func (s *fakeSession) Close() float64 { return s.cost }

type fakeGate struct{ f threads.Facts }

func (g fakeGate) Facts(string) threads.Facts { return g.f }

type fakeBrain struct{ got, deleted map[string][]string } // principal -> keys

func (b *fakeBrain) WriteMemo(_ context.Context, principalID, key string, _ threads.Memo) error {
	if b.got == nil {
		b.got = map[string][]string{}
	}
	b.got[principalID] = append(b.got[principalID], key)
	return nil
}

func (b *fakeBrain) DeleteMemo(_ context.Context, principalID, key string) error {
	if b.deleted == nil {
		b.deleted = map[string][]string{}
	}
	b.deleted[principalID] = append(b.deleted[principalID], key)
	return nil
}

// outbox counts the queued outbox rows of kind.
func outbox(t *testing.T, db *sql.DB, kind string) int {
	t.Helper()
	return count(t, db, `SELECT COUNT(*) FROM thread_outbox WHERE kind = ?`, kind)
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

// clk is a test gateway process's clocks: wall and monotonic, and its one
// trusted clock (restart() starts a new process).
type clk struct {
	wall time.Time
	mono time.Duration
	tc   *threads.TrustedClock
}

func newClk() *clk { return &clk{wall: time.Now()} }

// pass advances both clocks (time really passing).
func (c *clk) pass(d time.Duration) { c.wall, c.mono = c.wall.Add(d), c.mono+d }

// restart starts a new process: the monotonic clock restarts and the
// trusted clock's in-process state is lost.
func (c *clk) restart() { c.tc, c.mono = nil, 0 }

func (c *clk) clock(st *threads.Store) *threads.TrustedClock {
	if c.tc == nil || c.tc.Store != st {
		c.tc = &threads.TrustedClock{Store: st, Wall: func() time.Time { return c.wall }, Mono: func() time.Duration { return c.mono }}
	}
	return c.tc
}

// pruner returns a Pruner of c's process with deletion on.
func pruner(st *threads.Store, s threads.Summarizer, g threads.Gate, c *clk) *threads.Pruner {
	return &threads.Pruner{
		Store: st, Clock: c.clock(st), Mode: threads.DeletionOn, Summarizer: s, Gate: g, MaxCalls: 1000,
		DeleteSession: deleteSession, Days: days,
	}
}

// enableLongAgo records deletion as enabled long before c's wall time, so
// the 14-day enable grace has passed.
func enableLongAgo(t *testing.T, st *threads.Store, c *clk, mode string) {
	t.Helper()
	if _, err := st.ApplyDeletionMode(context.Background(), threads.DeletionOff, c.wall.Add(-30*day)); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyDeletionMode(context.Background(), mode, c.wall.Add(-15*day)); err != nil {
		t.Fatal(err)
	}
}

// dueThread creates a thread of who archived by its user ago, with n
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

func reason(rep threads.Report, id string) string {
	for _, it := range rep.Items {
		if it.ThreadID == id {
			return it.Reason
		}
	}
	return "(not in the run)"
}
