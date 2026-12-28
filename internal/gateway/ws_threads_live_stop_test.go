package gateway

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/approval"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/protocol"
)

// Thread sync Phase 3 fix round: interrupt and stop (L2, L3, M5 on other
// channels, required test 4).

// Required test 4: a member's interrupt stops the member's running turn,
// which is settled (charged, slot freed) before the interrupting message's
// turn is admitted; one running turn per member holds meanwhile; the
// mid-turn cap and the reserve hold for the interrupting turn.
func TestLiveStop_MemberInterrupt(t *testing.T) {
	gw, store, p, reg := newSteerTestGateway(t)
	root := enableTestMembers(t, gw, "m_ana")
	setTestMemberLimits(t, root, "m_ana", members.Limits{DailyUSD: 0.25, MonthlyUSD: 10, TurnReserveUSD: 0.1})
	p.usage = ai.Usage{PromptTokens: tenCents}
	p.honorCancel = true
	p.toolCalls = func(n int) []ai.ToolCall { // every call asks for a tool round
		return []ai.ToolCall{{ID: "c", Name: "Probe", Args: map[string]interface{}{}}}
	}
	s1 := mustSession(t, store, "ws_ana_1", "principal:m_ana", "websocket")
	s2 := mustSession(t, store, "ws_ana_2", "principal:m_ana", "websocket")
	for _, s := range []string{s1.Key, s2.Key} {
		if _, err := store.StampSessionPrincipal(s, "m_ana"); err != nil {
			t.Fatal(err)
		}
	}
	a := liveMember(t, gw, "a", "m_ana")
	b := liveMember(t, gw, "b", "m_ana")
	rb := recordWS(t, b)
	recordWS(t, a)
	b.Watch(s1.Key)

	done := make(chan struct{})
	go func() {
		defer close(done)
		gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: s1.Key, RequestID: "r1", Text: "look this up"})
	}()
	waitEntered(t, p, 1)
	reg.waitEntered(t) // turn 1's tool is running

	// One running turn per member: another session's turn waits, told so
	// once, and /stop there ends the wait.
	other := make(chan struct{})
	go func() {
		defer close(other)
		gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: s2.Key, RequestID: "x1", Text: "other thing"})
	}()
	waitForCond(t, "the other turn is told it waits", func() bool {
		return len(rb.withRequest("command_response", "x1")) == 1
	})
	if n := p.callCount(); n != 1 {
		t.Fatalf("a second running turn reached the model (%d calls)", n)
	}
	gw.turns().Stop(s2.Key)
	<-other

	// The interrupt: turn 1 stops; its round is charged before turn 2 is
	// admitted; turn 2 reaches the cap after its first call and stops
	// before running a tool.
	p.mu.Lock()
	p.usage = ai.Usage{PromptTokens: 3 * tenCents}
	p.mu.Unlock()
	gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: s1.Key, RequestID: "r2", Text: "do this instead", Mode: protocol.ChatModeInterrupt})
	<-done
	waitForCond(t, "turn 2 ended", func() bool { return len(rb.withRequest("stream_end", "r2")) == 1 })
	select {
	case <-reg.entered:
		t.Fatal("a tool ran after the cap was reached")
	default:
	}
	if got := memberDaySpend(t, gw, "m_ana"); !near(got, 0.40) {
		t.Fatalf("spend $%v, want $0.40 (turn 1 $0.10 + turn 2 $0.30)", got)
	}
	var order []string
	for _, e := range auditEvents(t, root, "m_ana") {
		if e.Event == members.EventTurnStart || e.Event == members.EventTurnEnd {
			order = append(order, e.Event)
		}
	}
	if got := strings.Join(order, ","); got != "turn_start,turn_end,turn_start,turn_end" {
		t.Fatalf("turn audit order = %s (the stopped turn must end before the next starts)", got)
	}
	// Over the reserve now: the next turn is refused at admission.
	calls := p.callCount()
	gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: s1.Key, RequestID: "r3", Text: "again", Mode: protocol.ChatModeInterrupt})
	if p.callCount() != calls {
		t.Fatal("a turn over the cap reached the model")
	}
}

// L2: an interrupt is validated before it stops anything: an empty one is
// refused invalid_request; one that is a command or an approval reply is
// handled as that and stops nothing; one with attachments that cannot be
// used is refused. The running turn then finishes normally.
func TestLiveStop_InterruptValidatedFirst(t *testing.T) {
	gw, store, p := newTurnTestGateway(t)
	gw.initApprovals()
	t.Cleanup(gw.approvals.Close)
	sess, _ := store.GetOrCreateSession("u-a", "tui_u-a")
	a, ra := liveRec(t, gw, "a", "u-a", "aegis-mac")
	b, rb := liveRec(t, gw, "b", "u-b", "aegis-iphone")
	p.hold(1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "r1", Text: "long job"})
	}()
	waitEntered(t, p, 1)
	send := func(id, text string, att []string) {
		gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: id, Text: text,
			Attachments: att, Mode: protocol.ChatModeInterrupt})
	}
	send("e1", "  ", nil)
	waitForCond(t, "empty refused", func() bool { return len(rb.withRequest("error_response", "e1")) == 1 })
	if e := rb.withRequest("error_response", "e1")[0]; e["code"] != "invalid_request" {
		t.Fatalf("empty interrupt = %v", e)
	}
	send("e2", "/help", nil)
	send("e3", "yes ABC234", nil)
	send("e4", "look", []string{"no-such-image"})
	// The attachment refusal carries no request id (unchanged error path).
	waitForCond(t, "attachment refused", func() bool { return len(rb.find("error_response", "")) >= 2 })
	if gw.turns().HasQueued(sess.Key) || !gw.turns().Busy(sess.Key) {
		t.Fatal("the running turn was stopped or a turn was queued")
	}
	p.release(1)
	<-done
	waitForCond(t, "turn 1 ended", func() bool { return len(ra.withRequest("stream_end", "r1")) == 1 })
	if e := ra.withRequest("stream_end", "r1")[0]; e["cancelled"] != nil || e["content"] != "reply 1" {
		t.Fatalf("turn 1 stream_end = %v", e)
	}
	if p.callCount() != 1 {
		t.Fatalf("provider calls = %d", p.callCount())
	}
}

// L3: the stopper is recorded against the stopped turn's id: the next
// turn, stopped by a stop that names no one, does not inherit it, and the
// record goes with the turn.
func TestLiveStop_StopperPerTurn(t *testing.T) {
	gw, store, p := newTurnTestGateway(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_u-a")
	a, ra := liveRec(t, gw, "a", "u-a", "aegis-mac")
	b, _ := liveRec(t, gw, "b", "u-b", "aegis-iphone")
	run := func(id string, n int, stop func()) map[string]interface{} {
		p.hold(n)
		done := make(chan struct{})
		go func() {
			defer close(done)
			gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: id, Text: "job"})
		}()
		waitEntered(t, p, n)
		stop()
		<-done
		waitForCond(t, id+" ended", func() bool { return len(ra.withRequest("stream_end", id)) == 1 })
		return ra.withRequest("stream_end", id)[0]
	}
	e1 := run("r1", 1, func() {
		gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: sess.Key, Text: "/stop"})
	})
	if e1["cancelled"] != true || e1["by"] != "aegis-iphone" {
		t.Fatalf("first stop = %v", e1)
	}
	e2 := run("r2", 2, func() { gw.turns().StopTree(sess.Key) })
	if e2["cancelled"] != true || e2["by"] != nil {
		t.Fatalf("an unnamed stop inherited a stopper: %v", e2)
	}
	r := gw.turns()
	r.mu.Lock()
	left := len(r.stoppers)
	r.mu.Unlock()
	if left != 0 {
		t.Fatalf("%d stop records outlived their turns", left)
	}
	// A stop with no running turn records nothing.
	gw.turns().StopTreeAs(sess.Key, "aegis-iphone")
	r.mu.Lock()
	left = len(r.stoppers)
	r.mu.Unlock()
	if left != 0 {
		t.Fatal("a stop without a running turn left a record")
	}
}

// M5 on another channel: a turn whose origin is a Telegram chat raises an
// approval and is stopped by /stop in that chat; the approval is revoked
// there (cancellation notice) and cannot be approved afterwards.
func TestLiveStop_TelegramStopRevokesApprovals(t *testing.T) {
	gw, store, _, reg := newApprovalTurnGateway(t, true)
	sess, err := store.GetOrCreateSession("42", "telegram")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var notices []approval.Notice
	notify := func(_ context.Context, n approval.Notice) error {
		mu.Lock()
		notices = append(notices, n)
		mu.Unlock()
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		gw.turns().Run(context.Background(), TurnRequest{Session: sess, ChannelID: "telegram", UserID: "42", Text: "send it",
			Principal: principal.Owner, Origin: &approval.Origin{Source: "telegram", ChannelID: "telegram", UserID: "42", Notify: notify}},
			discardTurnSink{})
	}()
	code := reg.code(t)
	gw.handleIncomingMessage(context.Background(), tgMsg("/stop"))
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the stopped turn never finished")
	}
	if len(gw.approvals.Pending(sess.Key)) != 0 {
		t.Fatal("the stopped turn's approval is still pending")
	}
	mu.Lock()
	var cancelled bool
	for _, n := range notices {
		if n.Kind == approval.NoticeResult && n.Code == code && n.Reason == approval.ReasonTurnStopped {
			cancelled = true
		}
	}
	mu.Unlock()
	if !cancelled {
		t.Fatalf("no cancellation notice on the turn's channel: %+v", notices)
	}
	gw.approvals.HandleReply(context.Background(), approval.Inbound{ChannelID: "telegram", UserID: "42", SessionKey: sess.Key,
		Text: "yes " + code, Notify: notify, Principal: principal.Owner})
	gw.approvals.Wait()
	if reg.ran.Load() != 0 {
		t.Fatal("a revoked approval executed")
	}
}
