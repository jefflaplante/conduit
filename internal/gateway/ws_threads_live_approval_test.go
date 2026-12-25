package gateway

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/sessions"
	"conduit/internal/tools"
)

// Thread sync Phase 3 fix round: approvals across devices (M1, M2, M3,
// M5, result notices, prompts to heirs), with real turns where the turn
// matters.

// approvalToolRegistry runs every tool call as a request for approval of
// one action; with block it then waits for gate (or the turn's end).
type approvalToolRegistry struct {
	gw    *Gateway
	block bool
	gate  chan struct{}
	asked chan string // the ticket code ("" when the request was refused)
	ran   atomic.Int32
	slow  chan struct{} // when set, the approved action waits for it
	// stubborn: a blocked tool waits for gate only, not for the turn's
	// end, so a stopped turn is still unwinding while the test acts.
	stubborn bool
}

func (r *approvalToolRegistry) ExecuteTool(ctx context.Context, name string, _ map[string]interface{}) (*tools.ToolResult, error) {
	tk, err := r.gw.approvals.Request(ctx, approval.Action{
		Kind: "test.send", Title: "send to Acme",
		Fingerprint: approval.Fingerprint("test.send", map[string]string{"to": "acme"}),
	}, func(context.Context, approval.Ticket) (string, error) {
		if r.slow != nil {
			<-r.slow
		}
		r.ran.Add(1)
		return "sent", nil
	})
	if err != nil {
		r.asked <- ""
		return &tools.ToolResult{Success: false, Content: err.Error()}, nil
	}
	r.asked <- tk.Code
	if r.block && r.stubborn {
		<-r.gate
	} else if r.block {
		select {
		case <-r.gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &tools.ToolResult{Success: true, Content: "waiting for approval " + tk.Code}, nil
}

func (r *approvalToolRegistry) code(t *testing.T) string {
	t.Helper()
	select {
	case c := <-r.asked:
		if c == "" {
			t.Fatal("the approval request was refused")
		}
		return c
	case <-time.After(10 * time.Second):
		t.Fatal("no approval was requested")
	}
	return ""
}

// newApprovalTurnGateway is a gateway with approvals and a real tool loop:
// provider call 1 asks for one tool call (an approval request), every later
// call answers.
func newApprovalTurnGateway(t *testing.T, block bool) (*Gateway, *sessions.Store, *turnProvider, *approvalToolRegistry) {
	t.Helper()
	gw, store, _ := newTestGatewayWithRouter(t)
	gw.logger = newTestLogger()
	gw.initApprovals()
	t.Cleanup(gw.approvals.Close)
	reg := &approvalToolRegistry{gw: gw, block: block, gate: make(chan struct{}), asked: make(chan string, 4)}
	engine := tools.NewExecutionEngine(reg, 1, 0, 10)
	router, err := ai.NewRouterWithExecution(gw.config.AI, nil, tools.NewExecutionEngineAdapter(engine))
	if err != nil {
		t.Fatalf("NewRouterWithExecution: %v", err)
	}
	router.SetSessionStore(store)
	p := newTurnProvider()
	p.honorCancel = true
	p.toolCalls = func(n int) []ai.ToolCall {
		if n == 1 {
			return []ai.ToolCall{{ID: "c1", Name: "Probe", Args: map[string]interface{}{}}}
		}
		return nil
	}
	router.RegisterProvider("testprov", p)
	gw.ai = router
	return gw, store, p, reg
}

func (r *wsRecorder) approvalPrompts() []map[string]interface{} {
	var out []map[string]interface{}
	for _, m := range r.find("command_response", "approval") {
		if strings.HasPrefix(m["response"].(string), "APPROVAL NEEDED") {
			out = append(out, m)
		}
	}
	return out
}

func (r *wsRecorder) results(code string) []map[string]interface{} {
	var out []map[string]interface{}
	for _, m := range r.find("command_response", "approval") {
		if !strings.HasPrefix(m["response"].(string), "APPROVAL NEEDED") && strings.Contains(m["response"].(string), code) {
			out = append(out, m)
		}
	}
	return out
}

// final is the last approval_resolved for code that is not "resolving".
func (r *wsRecorder) final(code string) map[string]interface{} {
	var out map[string]interface{}
	for _, m := range r.resolved(code) {
		if m["resolving"] == nil {
			out = m
		}
	}
	return out
}

func (r *wsRecorder) resolved(code string) []map[string]interface{} {
	var out []map[string]interface{}
	for _, m := range r.find("approval_resolved", "") {
		if m["approval_code"] == code {
			out = append(out, m)
		}
	}
	return out
}

// M5: an interrupt from device B stops A's turn; the approval that turn
// asked for is revoked (denied, turn_stopped) on every live device, the
// prompt's audience gets the cancellation notice, and B's later "yes"
// executes nothing and is answered with the same resolution.
func TestLiveApproval_InterruptRevokesTurnApprovals(t *testing.T) {
	gw, store, _, reg := newApprovalTurnGateway(t, true)
	sess, _ := store.GetOrCreateSession("u-a", "tui_u-a")
	a, ra := liveRec(t, gw, "a", "u-a", "aegis-mac")
	b, rb := liveRec(t, gw, "b", "u-b", "aegis-iphone")
	b.Watch(sess.Key)
	done := make(chan struct{})
	go func() {
		defer close(done)
		gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "r1", Text: "send it"})
	}()
	code := reg.code(t)
	waitForCond(t, "B shown the prompt", func() bool { return len(rb.approvalPrompts()) == 1 })
	gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "r2", Text: "never mind", Mode: protocol.ChatModeInterrupt})
	<-done
	for name, r := range map[string]*wsRecorder{"A": ra, "B": rb} {
		waitForCond(t, name+" told it was revoked", func() bool { return len(r.resolved(code)) == 1 })
		if f := r.resolved(code)[0]; f["decision"] != "denied" || f["reason"] != "turn_stopped" || f["by"] != nil {
			t.Fatalf("%s approval_resolved = %v", name, f)
		}
		waitForCond(t, name+" cancellation notice", func() bool { return len(r.results(code)) == 1 })
		if n := r.results(code)[0]; n["approval_code"] != code || !strings.Contains(n["response"].(string), "Cancelled") {
			t.Fatalf("%s notice = %v", name, n)
		}
	}
	if len(gw.approvals.Pending(sess.Key)) != 0 {
		t.Fatal("the stopped turn's approval is still pending")
	}
	gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "y1", Text: "yes " + code})
	gw.approvals.Wait()
	waitForCond(t, "B answered", func() bool { return len(rb.resolved(code)) == 2 })
	if f := rb.resolved(code)[1]; f["decision"] != "denied" || f["reason"] != "turn_stopped" {
		t.Fatalf("answer after revoke = %v", f)
	}
	if reg.ran.Load() != 0 {
		t.Fatal("a revoked approval executed")
	}
}

// M5: a turn that ended normally leaves its approval answerable; B (a
// mirror) approves, the action runs once, the result notice reaches every
// connection that was shown the prompt with the code, and the resolution
// names B (M2).
func TestLiveApproval_NormalEndThenApprove(t *testing.T) {
	gw, store, _, reg := newApprovalTurnGateway(t, false)
	sess, _ := store.GetOrCreateSession("u-a", "tui_u-a")
	a, ra := liveRec(t, gw, "a", "u-a", "aegis-mac")
	b, rb := liveRec(t, gw, "b", "u-b", "aegis-iphone")
	b.Watch(sess.Key)
	gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "r1", Text: "send it"})
	code := reg.code(t)
	waitForCond(t, "A's turn ended", func() bool { return len(ra.withRequest("stream_end", "r1")) == 1 })
	gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "y1", Text: "yes " + code})
	gw.approvals.Wait()
	if reg.ran.Load() != 1 {
		t.Fatalf("action ran %d times", reg.ran.Load())
	}
	for name, r := range map[string]*wsRecorder{"A": ra, "B": rb} {
		waitForCond(t, name+" result notice", func() bool { return len(r.results(code)) == 1 })
		if n := r.results(code)[0]; n["approval_code"] != code || !strings.Contains(n["response"].(string), "Approved ("+code+") and done") {
			t.Fatalf("%s result = %v", name, n)
		}
		waitForCond(t, name+" resolved", func() bool { return r.final(code) != nil })
		if f := r.resolved(code)[0]; f["resolving"] != true || f["by"] != "aegis-iphone" {
			t.Fatalf("%s first approval_resolved (at the bind) = %v", name, f)
		}
		if f := r.final(code); f["decision"] != "approved" || f["by"] != "aegis-iphone" {
			t.Fatalf("%s approval_resolved = %v", name, f)
		}
	}
}

// M1: a second answer while the approved action still runs is answered
// with approval_resolved resolving:true, never a wrong code; three of them
// do not revoke the session's other pending approval; once the action is
// done every device gets the final frame naming the winner (M2).
func TestLiveApproval_AnswersWhileResolving(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	gw.initApprovals()
	t.Cleanup(gw.approvals.Close)
	sess, _ := store.GetOrCreateSession("u-a", "tui_u-a")
	a, ra := liveRec(t, gw, "a", "u-a", "aegis-mac")
	b, rb := liveRec(t, gw, "b", "u-b", "aegis-iphone")
	a.Watch(sess.Key)
	b.Watch(sess.Key)
	ctx := approval.WithInteractiveOrigin(principal.With(context.Background(), principal.Owner), approval.Origin{
		Source: "websocket", ChannelID: sess.ChannelID, UserID: "u-a", SessionKey: sess.Key,
		Notify: gw.wsApprovalNotifier(a, sess.Key),
	})
	slow := make(chan struct{})
	var runs atomic.Int32
	tk, err := gw.approvals.Request(ctx, approval.Action{Kind: "k", Title: "send to Acme", Fingerprint: "f1"},
		func(context.Context, approval.Ticket) (string, error) { <-slow; runs.Add(1); return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	other, _ := gw.approvals.Request(ctx, approval.Action{Kind: "k", Title: "send to Rex", Fingerprint: "f2"},
		func(context.Context, approval.Ticket) (string, error) { return "", nil })
	gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "y1", Text: "yes " + tk.Code})
	for i := 0; i < 3; i++ {
		gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "y2", Text: "no " + tk.Code})
	}
	// One frame when the "yes" bound, then one per later answer.
	waitForCond(t, "B answered three times", func() bool { return len(rb.resolved(tk.Code)) == 4 })
	for _, f := range rb.resolved(tk.Code) {
		if f["resolving"] != true || f["decision"] != "approved" || f["by"] != "aegis-mac" {
			t.Fatalf("answer while resolving = %v", f)
		}
	}
	for _, m := range rb.find("command_response", "approval") {
		if strings.Contains(m["response"].(string), "No pending approval") {
			t.Fatalf("a second answer was treated as a wrong code: %v", m)
		}
	}
	if p := gw.approvals.Pending(sess.Key); len(p) != 1 || p[0].Code != other.Code {
		t.Fatalf("other approvals were revoked: %+v", p)
	}
	close(slow)
	gw.approvals.Wait()
	waitForCond(t, "final frame on A", func() bool { return ra.final(tk.Code) != nil })
	if f := ra.final(tk.Code); f["resolving"] != nil || f["by"] != "aegis-mac" || f["decision"] != "approved" {
		t.Fatalf("final = %v", f)
	}
	if runs.Load() != 1 {
		t.Fatalf("ran %d", runs.Load())
	}
}

// M1 through the WebSocket path: approve on A and deny on B at the same
// moment; exactly one wins, the action runs at most once, the loser is
// answered and nothing is a wrong code.
func TestLiveApproval_SimultaneousAnswers(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	gw.initApprovals()
	t.Cleanup(gw.approvals.Close)
	sess, _ := store.GetOrCreateSession("u-a", "tui_u-a")
	a, ra := liveRec(t, gw, "a", "u-a", "aegis-mac")
	b, rb := liveRec(t, gw, "b", "u-b", "aegis-iphone")
	a.Watch(sess.Key)
	b.Watch(sess.Key)
	ctx := approval.WithInteractiveOrigin(principal.With(context.Background(), principal.Owner), approval.Origin{
		Source: "websocket", ChannelID: sess.ChannelID, UserID: "u-a", SessionKey: sess.Key,
		Notify: gw.wsApprovalNotifier(a, sess.Key),
	})
	var runs atomic.Int32
	tk, _ := gw.approvals.Request(ctx, approval.Action{Kind: "k", Title: "send", Fingerprint: "f"},
		func(context.Context, approval.Ticket) (string, error) { runs.Add(1); return "", nil })
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: sess.Key, Text: "yes " + tk.Code})
	}()
	go func() {
		defer wg.Done()
		gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: sess.Key, Text: "no " + tk.Code})
	}()
	wg.Wait()
	gw.approvals.Wait()
	waitForCond(t, "final frames", func() bool {
		n := 0
		for _, f := range append(ra.resolved(tk.Code), rb.resolved(tk.Code)...) {
			if f["resolving"] == nil {
				n++
			}
		}
		return n >= 2
	})
	if runs.Load() > 1 {
		t.Fatalf("ran %d times", runs.Load())
	}
	for _, r := range []*wsRecorder{ra, rb} {
		for _, m := range r.find("command_response", "approval") {
			if strings.Contains(m["response"].(string), "No pending approval") {
				t.Fatalf("the loser was treated as a wrong code: %v", m)
			}
		}
	}
	final := ra.final(tk.Code)
	switch final["decision"] {
	case "approved":
		if runs.Load() != 1 || final["by"] != "aegis-mac" {
			t.Fatalf("approved: runs %d, frame %v", runs.Load(), final)
		}
	case "denied":
		if runs.Load() != 0 || final["by"] != "aegis-iphone" {
			t.Fatalf("denied: runs %d, frame %v", runs.Load(), final)
		}
	default:
		t.Fatalf("final = %v", final)
	}
}

// Required test 5: an approval answered from a connection that is not live
// (an older app on the same user): the live devices get approval_resolved
// and `by` is that connection's hello client name.
func TestLiveApproval_AnsweredFromNonLiveClient(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	gw.initApprovals()
	t.Cleanup(gw.approvals.Close)
	sess, _ := store.GetOrCreateSession("u-a", "tui_u-a")
	a, ra := liveRec(t, gw, "a", "u-a", "aegis-mac")
	old := liveClient(t, gw, "old", "u-a", "aegis-old", false)
	a.Watch(sess.Key)
	ctx := approval.WithInteractiveOrigin(principal.With(context.Background(), principal.Owner), approval.Origin{
		Source: "websocket", ChannelID: sess.ChannelID, UserID: "u-a", SessionKey: sess.Key,
		Notify: gw.wsApprovalNotifier(a, sess.Key),
	})
	tk, _ := gw.approvals.Request(ctx, approval.Action{Kind: "k", Title: "send", Fingerprint: "f"},
		func(context.Context, approval.Ticket) (string, error) { return "", nil })
	gw.handleWebSocketChat(context.Background(), old, &protocol.ChatMessage{SessionKey: sess.Key, Text: "yes " + tk.Code})
	gw.approvals.Wait()
	waitForCond(t, "A told", func() bool { return ra.final(tk.Code) != nil })
	if f := ra.final(tk.Code); f["decision"] != "approved" || f["by"] != "aegis-old" {
		t.Fatalf("approval_resolved = %v", f)
	}
	for _, f := range drainAll(t, old) {
		if f["type"] == "approval_resolved" || f["approval_code"] != nil {
			t.Fatalf("a connection that is not live got a live field: %v", f)
		}
	}
}

// A device that opens the session after the turn that asked has ended
// (a tapped push notification) is shown the waiting prompt as a card with
// its code, may answer it, and gets the result; a second open shows it no
// second time; a member's connection and a prompt already bound are never
// shown it.
func TestLiveApproval_LateJoinerShownWaitingPrompt(t *testing.T) {
	gw, store, _, reg := newApprovalTurnGateway(t, false)
	sess, _ := store.GetOrCreateSession("u-a", "tui_u-a")
	a, ra := liveRec(t, gw, "a", "u-a", "aegis-mac")
	gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "r1", Text: "send it"})
	code := reg.code(t)
	waitForCond(t, "A's turn ended", func() bool { return len(ra.withRequest("stream_end", "r1")) == 1 })
	if gw.liveTurns().get(sess.Key) != nil {
		t.Fatal("the turn is still live")
	}

	b, rb := liveRec(t, gw, "b", "u-b", "aegis-iphone")
	b.Watch(sess.Key)
	gw.liveJoin(b, sess.Key)
	waitForCond(t, "B shown the prompt", func() bool { return len(rb.approvalPrompts()) == 1 })
	p := rb.approvalPrompts()[0]
	if p["approval_code"] != code || p["mirror"] != true || p["by"] != "aegis-mac" || p["session_key"] != sess.Key {
		t.Fatalf("late prompt = %v", p)
	}
	gw.liveJoin(b, sess.Key)
	time.Sleep(50 * time.Millisecond)
	if n := len(rb.approvalPrompts()); n != 1 {
		t.Fatalf("prompt shown %d times", n)
	}

	gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "y1", Text: "yes " + code})
	gw.approvals.Wait()
	if reg.ran.Load() != 1 {
		t.Fatalf("action ran %d times", reg.ran.Load())
	}
	waitForCond(t, "B result notice", func() bool { return len(rb.results(code)) == 1 })

	c, rc := liveRec(t, gw, "c", "u-c", "aegis-ipad")
	c.Watch(sess.Key)
	gw.liveJoin(c, sess.Key)
	time.Sleep(50 * time.Millisecond)
	if n := len(rc.approvalPrompts()); n != 0 {
		t.Fatalf("a settled prompt was shown to a newcomer: %d", n)
	}
}

func TestApprovalAudience_JoinableSkipsOthersAndClosed(t *testing.T) {
	var a approvalAudience
	c := &Client{}
	msg := &protocol.CommandResponse{Command: "approval", ApprovalCode: "K7Q2", Response: "APPROVAL NEEDED"}
	a.remember("s1", principal.Owner.ID, "aegis-mac", msg)
	open := map[string]bool{"K7Q2": true}
	if got := a.joinable("s2", principal.Owner.ID, c, open); len(got) != 0 {
		t.Fatal("shown in another session")
	}
	if got := a.joinable("s1", "m_kid", c, open); len(got) != 0 {
		t.Fatal("shown to another principal")
	}
	if got := a.joinable("s1", principal.Owner.ID, c, map[string]bool{}); len(got) != 0 {
		t.Fatal("shown after the manager let it go")
	}
	a.close("K7Q2")
	if got := a.joinable("s1", principal.Owner.ID, c, open); len(got) != 0 {
		t.Fatal("shown after a yes bound it")
	}
}
