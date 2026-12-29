package gateway

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/sessions"
)

// A member's turns run one at a time across their sessions; the next one
// waits (members.Store.AdmitTurn).

type memberTurnRun struct {
	sink *recordingSink
	done chan *TurnResult
}

func (q memberTurnRun) wait(t *testing.T) *TurnResult {
	t.Helper()
	select {
	case res := <-q.done:
		return res
	case <-time.After(10 * time.Second):
		t.Fatal("the waiting turn never ended")
		return nil
	}
}

func (q memberTurnRun) notices() int {
	q.sink.mu.Lock()
	defer q.sink.mu.Unlock()
	return q.sink.queued
}

func runMemberTurn(gw *Gateway, id, text string, s *sessions.Session) memberTurnRun {
	p, _ := principal.Member(id)
	q := memberTurnRun{sink: &recordingSink{}, done: make(chan *TurnResult, 1)}
	go func() {
		q.done <- gw.turns().Run(context.Background(), TurnRequest{Session: s, Text: text, Principal: p,
			Origin: &approval.Origin{Source: "websocket"}}, q.sink)
	}()
	return q
}

// memberTurnQueue is a gateway with one turn of m_ana running (provider
// call 1, held) and a second one, in another session, waiting for it.
func memberTurnQueue(t *testing.T, setup ...func(*Gateway)) (gw *Gateway, root string, store *sessions.Store, p *turnProvider, first, second memberTurnRun) {
	t.Helper()
	gw, store, p = newTurnTestGateway(t)
	root = enableTestMembers(t, gw, "m_ana", "m_bo")
	for _, f := range setup {
		f(gw)
	}
	p.hold(1)
	first = runMemberTurn(gw, "m_ana", "one", mustSession(t, store, "ws_ana_1", "principal:m_ana", "websocket"))
	waitEntered(t, p, 1)
	second = runMemberTurn(gw, "m_ana", "two", mustSession(t, store, "ws_ana_2", "principal:m_ana", "websocket"))
	waitForCond(t, "the second turn is told it waits", func() bool { return second.notices() == 1 })
	return gw, root, store, p, first, second
}

func TestMemberQueue_SecondTurnWaitsAndRuns(t *testing.T) {
	gw, _, store, p, first, second := memberTurnQueue(t)
	// The waiting thread reads as busy, not failed, and its message is not
	// stored yet, like any queued one.
	if !gw.sessionBusy("ws_ana_2") {
		t.Fatal("a waiting thread does not read as busy")
	}
	if tr := transcript(t, store, "ws_ana_2"); len(tr) != 0 {
		t.Fatalf("stored before it ran: %v", tr)
	}
	// Another member is not held up.
	bo := runMemberTurn(gw, "m_bo", "hi", mustSession(t, store, "ws_bo", "principal:m_bo", "websocket"))
	waitEntered(t, p, 2)
	if res := bo.wait(t); res.Err != nil || bo.notices() != 0 {
		t.Fatalf("other member's turn = %+v", res)
	}
	p.release(1)
	if res := first.wait(t); res.Err != nil {
		t.Fatal(res.Err)
	}
	if res := second.wait(t); res.Err != nil || res.Dropped {
		t.Fatalf("second turn = %+v", res)
	}
	if n := second.notices(); n != 1 {
		t.Fatalf("told %d times that it waits", n)
	}
	if tr := transcript(t, store, "ws_ana_2"); len(tr) != 2 || tr[0] != "user:two" {
		t.Fatalf("transcript = %v", tr)
	}
	if gw.sessionBusy("ws_ana_2") {
		t.Fatal("still busy after its turn")
	}
}

func TestMemberQueue_StopWhileWaiting(t *testing.T) {
	gw, _, store, p, first, second := memberTurnQueue(t)
	gw.turns().Stop("ws_ana_2")
	res := second.wait(t)
	if !res.Dropped {
		t.Fatalf("stopped while waiting = %+v", res)
	}
	if st := gw.turns(); st.Busy("ws_ana_2") || !st.Busy("ws_ana_1") {
		t.Fatal("/stop in one thread must end only that thread's turn")
	}
	if tr := transcript(t, store, "ws_ana_2"); len(tr) != 0 {
		t.Fatalf("a turn that never ran left %v", tr)
	}
	p.release(1)
	if res := first.wait(t); res.Err != nil {
		t.Fatal(res.Err)
	}
	if n := p.callCount(); n != 1 {
		t.Fatalf("provider calls = %d, want 1", n)
	}
	// The slot is free again.
	if res := runMemberTurn(gw, "m_ana", "three", mustContextSession(t, store, "ws_ana_2")).wait(t); res.Err != nil {
		t.Fatalf("turn after the stop = %v", res.Err)
	}
}

func TestMemberQueue_DrainWhileWaiting(t *testing.T) {
	var draining atomic.Bool
	_, _, _, p, first, second := memberTurnQueue(t, func(gw *Gateway) { gw.turns().draining = draining.Load })
	draining.Store(true)
	if res := second.wait(t); !res.Dropped {
		t.Fatalf("drained while waiting = %+v", res)
	}
	p.release(1)
	if res := first.wait(t); res.Err != nil {
		t.Fatalf("the running turn must finish during a drain: %v", res.Err)
	}
}

func TestMemberQueue_DisabledWhileWaiting(t *testing.T) {
	gw, root, _, p, first, second := memberTurnQueue(t)
	setMemberDisabled(t, root, "m_ana")
	res := second.wait(t) // while the first still runs
	if res.Err == nil || res.Dropped {
		t.Fatalf("disabled while waiting = %+v", res)
	}
	p.release(1)
	first.wait(t)
	if n := p.callCount(); n != 1 {
		t.Fatalf("provider calls = %d, want 1", n)
	}
	if !hasEvent(auditEvents(t, root, "m_ana"), "turn_refused") {
		t.Fatal("the refusal is not in the audit")
	}
	_ = gw
}

func TestMemberQueue_WaitIsBounded(t *testing.T) {
	old := memberTurnWait
	memberTurnWait = 50 * time.Millisecond
	t.Cleanup(func() { memberTurnWait = old })
	_, _, _, p, first, second := memberTurnQueue(t)
	res := second.wait(t)
	if res.Err == nil || !strings.Contains(res.Err.Error(), "still running") {
		t.Fatalf("after the longest wait = %+v", res)
	}
	p.release(1)
	first.wait(t)
}
