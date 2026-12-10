package approval

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Thread sync Phase 3 (M1, M2, M5): the reply that binds a ticket is the
// only one that acts; a later answer to the same code is told how it
// stands and never counts as a wrong code; a stopped turn's tickets are
// revoked.

func turnCtx(ch *fakeChannel, turnID string) context.Context {
	return WithInteractiveOrigin(context.Background(), Origin{
		Source: chID, ChannelID: chID, UserID: user, SessionKey: sess, Notify: ch.notify, TurnID: turnID,
	})
}

func (f *fakeChannel) kinds(k NoticeKind) []Notice {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []Notice
	for _, n := range f.notices {
		if n.Kind == k {
			out = append(out, n)
		}
	}
	return out
}

// Approve on one device and deny on another at the same moment: exactly
// one wins, the action runs at most once, the loser is answered, nothing
// is counted as a wrong code, and Resolution.By names the winner.
func TestHandleReply_SimultaneousAnswersOneWins(t *testing.T) {
	for i := 0; i < 50; i++ {
		var mu sync.Mutex
		var res []Resolution
		m := newTestManager(t, Config{OnResolved: func(r Resolution) { mu.Lock(); res = append(res, r); mu.Unlock() }})
		owner := &fakeChannel{}
		var runs atomic.Int32
		tk, err := m.Request(interactiveCtx(owner), testAction("a@x"), func(context.Context, Ticket) (string, error) {
			runs.Add(1)
			return "", nil
		})
		if err != nil {
			t.Fatal(err)
		}
		a, b := &fakeChannel{}, &fakeChannel{}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			in := inbound(a, "yes "+tk.Code)
			in.By = "device-a"
			m.HandleReply(context.Background(), in)
		}()
		go func() {
			defer wg.Done()
			in := inbound(b, "no "+tk.Code)
			in.By = "device-b"
			m.HandleReply(context.Background(), in)
		}()
		wg.Wait()
		m.Wait()
		if runs.Load() > 1 {
			t.Fatalf("action ran %d times", runs.Load())
		}
		if len(a.kinds(NoticeRejected))+len(b.kinds(NoticeRejected)) != 0 {
			t.Fatal("the losing answer was treated as a wrong code")
		}
		if len(a.kinds(NoticeAnswered))+len(b.kinds(NoticeAnswered)) != 1 {
			t.Fatalf("loser not answered: a %+v b %+v", a.notices, b.notices)
		}
		m.mu.Lock()
		bad := m.bad[sess]
		m.mu.Unlock()
		if bad != 0 {
			t.Fatalf("bad count = %d", bad)
		}
		mu.Lock()
		if len(res) != 1 {
			t.Fatalf("resolutions = %+v", res)
		}
		want := "device-b"
		if res[0].Decision == DecisionApproved {
			want = "device-a"
			if runs.Load() != 1 {
				t.Fatal("approved but the action did not run")
			}
		} else if runs.Load() != 0 {
			t.Fatal("denied but the action ran")
		}
		if res[0].By != want {
			t.Fatalf("By = %q, want the winner %q", res[0].By, want)
		}
		mu.Unlock()
	}
}

// A second answer while the approved action still runs is told it is
// being carried out; once it finished, the final state. Three such
// answers never revoke the session's other pending tickets.
func TestHandleReply_AnswerWhileResolving(t *testing.T) {
	m := newTestManager(t, Config{})
	ch := &fakeChannel{}
	release := make(chan struct{})
	tk, _ := m.Request(interactiveCtx(ch), testAction("a@x"), func(context.Context, Ticket) (string, error) {
		<-release
		return "", nil
	})
	other, _ := m.Request(interactiveCtx(ch), testAction("b@x"), newCounter().exec("B"))
	in := inbound(ch, "yes "+tk.Code)
	in.By = "device-a"
	m.HandleReply(context.Background(), in)
	for i := 0; i < 3; i++ {
		if !m.HandleReply(context.Background(), inbound(ch, "yes "+tk.Code)) {
			t.Fatal("not consumed")
		}
		n := ch.last()
		if n.Kind != NoticeAnswered || !n.Resolving || n.Decision != DecisionApproved || n.By != "device-a" || n.Code != tk.Code {
			t.Fatalf("answer %d while resolving = %+v", i, n)
		}
	}
	if got := m.Pending(sess); len(got) != 1 || got[0].Code != other.Code {
		t.Fatalf("other ticket revoked: %+v", got)
	}
	close(release)
	m.Wait()
	if res := ch.kinds(NoticeResult); len(res) != 1 || res[0].Code != tk.Code || res[0].By != "device-a" {
		t.Fatalf("result notice = %+v", res)
	}
	m.HandleReply(context.Background(), inbound(ch, "no "+tk.Code))
	if n := ch.last(); n.Kind != NoticeAnswered || n.Resolving || n.Decision != DecisionApproved {
		t.Fatalf("answer after done = %+v", n)
	}
}

// A code that expired is answered as expired, not counted as wrong.
func TestHandleReply_AfterExpiryAnswered(t *testing.T) {
	m := newTestManager(t, Config{TTL: 20 * time.Millisecond, MaxBadReplies: 1})
	ch := &fakeChannel{}
	tk, _ := m.Request(interactiveCtx(ch), testAction("a@x"), newCounter().exec("A"))
	other, _ := m.Request(interactiveCtx(ch), Action{Kind: "k", Title: "t", Fingerprint: "f", TTL: time.Minute}, newCounter().exec("B"))
	waitFor(t, func() bool { return len(ch.kinds(NoticeResult)) == 1 })
	m.HandleReply(context.Background(), inbound(ch, "yes "+tk.Code))
	if n := ch.last(); n.Kind != NoticeAnswered || n.Decision != DecisionExpired || n.By != "" {
		t.Fatalf("answer after expiry = %+v", n)
	}
	if got := m.Pending(sess); len(got) != 1 || got[0].Code != other.Code {
		t.Fatal("an answer to an expired code revoked the session's tickets")
	}
}

// A stopped turn's pending tickets are denied (reason turn_stopped) on its
// channel; a later answer gets the same state and runs nothing; the turn
// may not ask again; other turns' tickets stay.
func TestRevokeTurn(t *testing.T) {
	var mu sync.Mutex
	var res []Resolution
	m := newTestManager(t, Config{OnResolved: func(r Resolution) { mu.Lock(); res = append(res, r); mu.Unlock() }})
	ch := &fakeChannel{}
	c := newCounter()
	tk, err := m.Request(turnCtx(ch, "turn-1"), testAction("a@x"), c.exec("A"))
	if err != nil {
		t.Fatal(err)
	}
	keep, _ := m.Request(turnCtx(ch, "turn-2"), testAction("b@x"), c.exec("B"))
	if tk.TurnID != "turn-1" {
		t.Fatalf("ticket turn = %q", tk.TurnID)
	}
	if n := m.RevokeTurn("turn-1", ReasonTurnStopped); n != 1 {
		t.Fatalf("revoked %d", n)
	}
	r := ch.kinds(NoticeResult)
	if len(r) != 1 || r[0].Decision != DecisionDenied || r[0].Reason != ReasonTurnStopped || r[0].Code != tk.Code {
		t.Fatalf("notice = %+v", r)
	}
	mu.Lock()
	if len(res) != 1 || res[0].Reason != ReasonTurnStopped || res[0].Decision != DecisionDenied {
		t.Fatalf("resolution = %+v", res)
	}
	mu.Unlock()
	m.HandleReply(context.Background(), inbound(ch, "yes "+tk.Code))
	m.Wait()
	if n := ch.last(); n.Kind != NoticeAnswered || n.Reason != ReasonTurnStopped || n.Decision != DecisionDenied {
		t.Fatalf("later answer = %+v", n)
	}
	if got := c.get(); len(got) != 0 {
		t.Fatalf("ran %v", got)
	}
	if _, err := m.Request(turnCtx(ch, "turn-1"), testAction("c@x"), c.exec("C")); !errors.Is(err, ErrTurnStopped) {
		t.Fatalf("request after stop = %v", err)
	}
	if got := m.Pending(sess); len(got) != 1 || got[0].Code != keep.Code {
		t.Fatalf("pending = %+v", got)
	}
	// A cancelled request context registers nothing either.
	ctx, cancel := context.WithCancel(turnCtx(ch, "turn-3"))
	cancel()
	if _, err := m.Request(ctx, testAction("d@x"), c.exec("D")); !errors.Is(err, ErrTurnStopped) {
		t.Fatalf("request on a done context = %v", err)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// OnBound runs once when a "yes" binds, before the action, naming the
// answering client; OnResolved follows after the action.
func TestHandleReply_OnBoundBeforeAction(t *testing.T) {
	var mu sync.Mutex
	var events []string
	m := newTestManager(t, Config{
		OnBound:    func(r Resolution) { mu.Lock(); events = append(events, "bound:"+r.By); mu.Unlock() },
		OnResolved: func(r Resolution) { mu.Lock(); events = append(events, "resolved:"+r.By); mu.Unlock() },
	})
	ch := &fakeChannel{}
	tk, _ := m.Request(interactiveCtx(ch), testAction("a@x"), func(context.Context, Ticket) (string, error) {
		mu.Lock()
		events = append(events, "ran")
		mu.Unlock()
		return "", nil
	})
	if tk.Source != chID {
		t.Fatalf("ticket source = %q", tk.Source)
	}
	in := inbound(ch, "yes "+tk.Code)
	in.By = "device-a"
	m.HandleReply(context.Background(), in)
	m.Wait()
	mu.Lock()
	defer mu.Unlock()
	if got := strings.Join(events, ","); got != "bound:device-a,ran,resolved:device-a" {
		t.Fatalf("events = %s", got)
	}
}

// Tickets revoked for too many wrong codes are told on their channel.
func TestHandleReply_TooManyBadRepliesNotified(t *testing.T) {
	m := newTestManager(t, Config{MaxBadReplies: 2})
	owner := &fakeChannel{}
	tk, _ := m.Request(interactiveCtx(owner), testAction("a@x"), newCounter().exec("A"))
	for i := 0; i < 2; i++ {
		m.HandleReply(context.Background(), inbound(&fakeChannel{}, "yes ZZ9ZZ9"))
	}
	r := owner.kinds(NoticeResult)
	if len(r) != 1 || r[0].Code != tk.Code || r[0].Reason != ReasonTooManyBadReplies || r[0].Decision != DecisionDenied {
		t.Fatalf("notices = %+v", r)
	}
}

// StopTurn closes the tickets before it returns; finish notifies. The
// stopped-turn memory is capped.
func TestStopTurn_TwoStepsAndCap(t *testing.T) {
	m := newTestManager(t, Config{})
	ch := &fakeChannel{}
	tk, _ := m.Request(turnCtx(ch, "turn-1"), testAction("a@x"), newCounter().exec("A"))
	n, finish := m.StopTurn("turn-1", ReasonTurnStopped)
	if n != 1 || len(m.Pending(sess)) != 0 || len(ch.kinds(NoticeResult)) != 0 {
		t.Fatalf("step one: n %d pending %d", n, len(m.Pending(sess)))
	}
	m.HandleReply(context.Background(), inbound(ch, "yes "+tk.Code))
	if a := ch.kinds(NoticeAnswered); len(a) != 1 || a[0].Reason != ReasonTurnStopped {
		t.Fatalf("answer between the steps = %+v", a)
	}
	finish()
	if len(ch.kinds(NoticeResult)) != 1 {
		t.Fatal("finish sent no notice")
	}
	for i := 0; i < maxStopped+10; i++ {
		m.RevokeTurn("t"+strconv.Itoa(i), ReasonTurnStopped)
	}
	m.mu.Lock()
	size := len(m.stopped)
	m.mu.Unlock()
	if size > maxStopped {
		t.Fatalf("stopped turns kept: %d", size)
	}
}
