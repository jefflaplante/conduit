package gateway

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/approval"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/protocol"
)

// H1: a member's spend is charged however the turn ends, one turn runs at
// a time per member, and a turn stops between rounds at the cap.

// setTestMemberLimits rewrites member id's limits in the registry.
func setTestMemberLimits(t *testing.T, root, id string, lim members.Limits) {
	t.Helper()
	f, err := members.Load(members.Path(root))
	if err != nil {
		t.Fatal(err)
	}
	for i := range f.Members {
		if f.Members[i].ID == id {
			f.Members[i].Limits = lim
		}
	}
	if err := members.Save(members.Path(root), f); err != nil {
		t.Fatal(err)
	}
}

func memberDaySpend(t *testing.T, gw *Gateway, id string) float64 {
	t.Helper()
	l, err := gw.members.Ledger(id)
	if err != nil {
		t.Fatal(err)
	}
	return l.DayUSD
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func memberMsg(text string) *protocol.IncomingMessage {
	return &protocol.IncomingMessage{ChannelID: "telegram", UserID: "77", Text: text, Principal: "m_ana"}
}

// $1 per million prompt tokens (enableTestMembers): 100k tokens = $0.10.
const tenCents = 100_000

func TestMemberBudget_StoppedTurnIsCharged(t *testing.T) {
	gw, _, p, reg := newSteerTestGateway(t)
	enableTestMembers(t, gw, "m_ana")
	p.usage = ai.Usage{PromptTokens: tenCents}

	done := make(chan struct{})
	go func() { defer close(done); gw.handleIncomingMessage(context.Background(), memberMsg("look this up")) }()
	waitEntered(t, p, 1)
	reg.waitEntered(t) // round 1 ran; its tool is in flight
	gw.handleIncomingMessage(context.Background(), memberMsg("/stop"))
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("stopped turn never finished")
	}
	// Every provider call that answered is charged ($0.10 each), the
	// first round's included, although the turn was stopped.
	want := 0.10 * float64(p.callCount())
	if got := memberDaySpend(t, gw, "m_ana"); got < 0.10 || !near(got, want) {
		t.Fatalf("stopped turn charged $%v, want $%v (%d calls)", got, want, p.callCount())
	}
}

func TestMemberBudget_ErroredTurnIsCharged(t *testing.T) {
	gw, _, p, reg := newSteerTestGateway(t)
	enableTestMembers(t, gw, "m_ana")
	p.usage = ai.Usage{PromptTokens: tenCents}
	p.fail = func(n int) error {
		if n >= 2 {
			return errors.New("provider down")
		}
		return nil
	}
	close(reg.gate)
	gw.handleIncomingMessage(context.Background(), memberMsg("look this up"))
	if got := memberDaySpend(t, gw, "m_ana"); !near(got, 0.10) {
		t.Fatalf("errored turn charged $%v, want $0.10", got)
	}
}

// One running turn per member across sessions: a second session's turn is
// refused (not queued), so concurrent turns cannot overrun the cap.
func TestMemberBudget_OneTurnAtATimeAcrossSessions(t *testing.T) {
	gw, store, p := newTurnTestGateway(t)
	enableTestMembers(t, gw, "m_ana")
	ana, _ := principal.Member("m_ana")
	s1 := mustSession(t, store, "ws_ana_1", "principal:m_ana", "websocket")
	s2 := mustSession(t, store, "ws_ana_2", "principal:m_ana", "websocket")
	p.hold(1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		gw.turns().Run(context.Background(), TurnRequest{Session: s1, Text: "one", Principal: ana,
			Origin: &approval.Origin{Source: "websocket"}}, discardTurnSink{})
	}()
	waitEntered(t, p, 1)
	res := gw.turns().Run(context.Background(), TurnRequest{Session: s2, Text: "two", Principal: ana,
		Origin: &approval.Origin{Source: "websocket"}}, discardTurnSink{})
	if res.Err == nil || !strings.Contains(res.Err.Error(), "still running") {
		t.Fatalf("second session's turn = %+v", res)
	}
	p.release(1)
	<-done
	if n := p.callCount(); n != 1 {
		t.Fatalf("provider calls = %d, want 1", n)
	}
	// The slot is free again.
	if res := gw.turns().Run(context.Background(), TurnRequest{Session: s2, Text: "three", Principal: ana,
		Origin: &approval.Origin{Source: "websocket"}}, discardTurnSink{}); res.Err != nil {
		t.Fatalf("turn after release = %v", res.Err)
	}
}

// The tool loop stops between rounds once the running turn's own cost
// reaches the cap; the reply says so and the cost is charged.
func TestMemberBudget_MidTurnCapStopsLoop(t *testing.T) {
	gw, store, p, reg := newSteerTestGateway(t)
	root := enableTestMembers(t, gw, "m_ana")
	setTestMemberLimits(t, root, "m_ana", members.Limits{DailyUSD: 0.25, MonthlyUSD: 10, TurnReserveUSD: 0.1})
	p.usage = ai.Usage{PromptTokens: 3 * tenCents}

	gw.handleIncomingMessage(context.Background(), memberMsg("look this up"))
	select {
	case <-reg.entered:
		t.Fatal("a tool ran after the cap was reached")
	default:
	}
	if got := memberDaySpend(t, gw, "m_ana"); !near(got, 0.30) {
		t.Fatalf("charged $%v, want $0.30", got)
	}
	sess, err := store.GetLatestSession("77", "telegram")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, line := range transcript(t, store, sess.Key) {
		if strings.Contains(line, "spending limit") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no limit reply in %v", transcript(t, store, sess.Key))
	}
	// The next turn is refused at admission.
	calls := p.callCount()
	gw.handleIncomingMessage(context.Background(), memberMsg("again"))
	if p.callCount() != calls {
		t.Fatal("a turn over the cap reached the model")
	}
}

// A turn body that panics after a charged call is still charged (settle
// runs from runLocked's defer).
func TestMemberBudget_SettleChargesWithoutFinish(t *testing.T) {
	gw, store, _ := newTurnTestGateway(t)
	enableTestMembers(t, gw, "m_ana")
	ana, _ := principal.Member("m_ana")
	s := mustSession(t, store, "ws_ana", "principal:m_ana", "websocket")
	if _, err := store.StampSessionPrincipal(s.Key, "m_ana"); err != nil {
		t.Fatal(err)
	}
	s = mustContextSession(t, store, s.Key)
	r := gw.turns()
	ctx := principal.With(context.Background(), ana)
	ctx, _, settle, err := r.admitPrincipal(ctx, s, TurnRequest{Session: s}, discardTurnSink{})
	if err != nil {
		t.Fatal(err)
	}
	ai.CallLedgerFrom(ctx).Add(ai.Usage{CostUSD: 0.07})
	settle()
	settle() // once only
	if got := memberDaySpend(t, gw, "m_ana"); !near(got, 0.07) {
		t.Fatalf("charged $%v, want $0.07", got)
	}
}
