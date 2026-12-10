package gateway

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/protocol"
)

// Thread sync Phase 3, second review: whoever is shown a prompt may answer
// it (M-A), a stop closes its turn's approvals at once (M-B), "yes" closes
// the prompt before the action runs, only deliberate stops revoke, and
// the catch-up keeps a bounded number of prompts.

func ownerOrigin(gw *Gateway, starter *Client, channelID, key string) context.Context {
	return approval.WithInteractiveOrigin(principal.With(context.Background(), principal.Owner), approval.Origin{
		Source: wsApprovalSource, ChannelID: channelID, UserID: "u-a", SessionKey: key,
		Notify: gw.wsApprovalNotifier(starter, key),
	})
}

// M-A: once the starter left, a non-live owner connection with another
// identity is shown the prompt and may answer it; a non-live owner
// connection that was not shown it may not (a wrong code, as before); an
// automation token with the starter's identity and client name is never
// shown it and cannot answer it.
func TestLiveApproval_ShownMayAnswer(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	gw.initApprovals()
	t.Cleanup(gw.approvals.Close)
	sess, _ := store.GetOrCreateSession("u-a", "tui_u-a")
	a := liveClient(t, gw, "a", "u-a", "aegis-mac", true)
	heir := liveClient(t, gw, "h", "u-z", "aegis-old", false)
	bot := newAutomationWSClient("bot")
	bot.UserID = "u-a"
	bot.setClientName("aegis-mac")
	registerClient(gw, bot)
	for _, c := range []*Client{a, heir, bot} {
		c.Watch(sess.Key)
	}
	a.markDone()
	var runs atomic.Int32
	tk, err := gw.approvals.Request(ownerOrigin(gw, a, sess.ChannelID, sess.Key), approval.Action{Kind: "k", Title: "send", Fingerprint: "f"},
		func(context.Context, approval.Ticket) (string, error) { runs.Add(1); return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	shown := false
	for _, f := range drainAll(t, heir) {
		if f["command"] == "approval" && strings.HasPrefix(f["response"].(string), "APPROVAL NEEDED") {
			shown = true
		}
	}
	if !shown {
		t.Fatal("the non-live heir was not shown the prompt")
	}
	for _, f := range drainAll(t, bot) {
		if f["command"] == "approval" {
			t.Fatalf("an automation token was shown the prompt: %v", f)
		}
	}
	// Not shown: refused, nothing runs.
	// A plain owner connection with another identity (a threads.v1
	// connection writing in Main acts on Main's chat, see "Main").
	other := newTestWSClient("o")
	other.UserID = "u-y"
	registerClient(gw, other)
	other.Watch(sess.Key)
	gw.handleWebSocketChat(context.Background(), other, &protocol.ChatMessage{SessionKey: sess.Key, Text: "yes " + tk.Code})
	// The automation token's "yes" is not an approval reply for it.
	gw.handleWebSocketChat(context.Background(), bot, &protocol.ChatMessage{SessionKey: sess.Key, Text: "yes " + tk.Code})
	gw.approvals.Wait()
	if runs.Load() != 0 || len(gw.approvals.Pending(sess.Key)) != 1 {
		t.Fatalf("a connection that was not shown the prompt answered it (runs %d)", runs.Load())
	}
	gw.handleWebSocketChat(context.Background(), heir, &protocol.ChatMessage{SessionKey: sess.Key, Text: "yes " + tk.Code})
	gw.approvals.Wait()
	if runs.Load() != 1 {
		t.Fatalf("the heir's answer ran the action %d times", runs.Load())
	}
}

// M-B: a stop closes the stopped turn's approvals before it returns, while
// the turn is still unwinding: an approval sent right after executes
// nothing and is answered denied/turn_stopped.
func TestLiveApproval_ApproveRightAfterStop(t *testing.T) {
	gw, store, _, reg := newApprovalTurnGateway(t, true)
	reg.stubborn = true
	sess, _ := store.GetOrCreateSession("u-a", "tui_u-a")
	a, _ := liveRec(t, gw, "a", "u-a", "aegis-mac")
	b, rb := liveRec(t, gw, "b", "u-b", "aegis-iphone")
	b.Watch(sess.Key)
	done := make(chan struct{})
	go func() {
		defer close(done)
		gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "r1", Text: "send it"})
	}()
	code := reg.code(t)
	gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: sess.Key, Text: "/stop"})
	if !gw.turns().Busy(sess.Key) {
		t.Fatal("the turn finished unwinding before the test could answer")
	}
	gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "y1", Text: "yes " + code})
	gw.approvals.Wait()
	if reg.ran.Load() != 0 {
		t.Fatal("an approval of a stopped turn executed")
	}
	waitForCond(t, "B answered", func() bool {
		for _, f := range rb.resolved(code) {
			if f["decision"] == "denied" && f["reason"] == "turn_stopped" {
				return true
			}
		}
		return false
	})
	close(reg.gate)
	<-done
}

// Low 1: a "yes" closes the prompt at once: a joiner while the action
// runs sees no open prompt and is told it is being carried out; a joiner
// after a "no" sees no prompt at all.
func TestLiveApproval_BoundPromptLeavesCatchUp(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	gw.initApprovals()
	t.Cleanup(gw.approvals.Close)
	sess, _ := store.GetOrCreateSession("u-a", "tui_u-a")
	a := liveClient(t, gw, "a", "u-a", "aegis-mac", true)
	a.Send = make(chan []byte, 256)
	a.Watch(sess.Key)
	s, _, ctx := startSinkTurn(gw, a, sess.Key, "r1")
	slow := make(chan struct{})
	yes, _ := gw.approvals.Request(ownerOrigin(gw, a, sess.ChannelID, sess.Key), approval.Action{Kind: "k", Title: "send", Fingerprint: "f1"},
		func(context.Context, approval.Ticket) (string, error) { <-slow; return "", nil })
	no, _ := gw.approvals.Request(ownerOrigin(gw, a, sess.ChannelID, sess.Key), approval.Action{Kind: "k", Title: "drop", Fingerprint: "f2"},
		func(context.Context, approval.Ticket) (string, error) { return "", nil })
	gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: sess.Key, Text: "yes " + yes.Code})
	gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: sess.Key, Text: "no " + no.Code})
	b := liveClient(t, gw, "b", "u-b", "aegis-iphone", true)
	openSession(gw, b, "watch", sess.Key)
	var prompts, resolving int
	for _, f := range drainAll(t, b) {
		if f["command"] == "approval" && f["approval_code"] != nil {
			prompts++
		}
		if f["type"] == "approval_resolved" && f["approval_code"] == yes.Code && f["resolving"] == true {
			resolving++
		}
	}
	if prompts != 0 || resolving != 1 {
		t.Fatalf("joiner: %d open prompts, %d resolving frames", prompts, resolving)
	}
	close(slow)
	gw.approvals.Wait()
	s.Finish(ctx, &TurnResult{Content: "x", Raw: "x"})
}

// Low 2: only a deliberate stop revokes. A turn that runs past its
// deadline, and a TUI turn whose client disconnects, leave their approval
// answerable; a TUI /stop revokes.
func TestLiveStop_OnlyDeliberateStopsRevoke(t *testing.T) {
	gw, store, p, reg := newApprovalTurnGateway(t, true)
	// Every call asks for the tool: each turn here ends inside it.
	p.toolCalls = func(int) []ai.ToolCall {
		return []ai.ToolCall{{ID: "c", Name: "Probe", Args: map[string]interface{}{}}}
	}
	sess, _ := store.GetOrCreateSession("u-a", "tui_u-a")
	notify := func(context.Context, approval.Notice) error { return nil }
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	gw.turns().Run(ctx, TurnRequest{Session: sess, ChannelID: sess.ChannelID, UserID: "u-a", Text: "send it", Principal: principal.Owner,
		Origin: &approval.Origin{Source: "tui", ChannelID: sess.ChannelID, UserID: "u-a", Notify: notify}}, discardTurnSink{})
	code := reg.code(t)
	if p := gw.approvals.Pending(sess.Key); len(p) != 1 || p[0].Code != code {
		t.Fatalf("a deadline revoked the approval: %+v", p)
	}

	tui := func() *DirectClient {
		return NewDirectClient(DirectClientConfig{ParentCtx: context.Background(), UserID: "u-t", Sessions: store,
			AI: gw.ai, Approvals: gw.approvals, Turns: gw.turns()})
	}
	run := func(c *DirectClient, key string) (string, chan struct{}) {
		s, _ := store.GetSession(key)
		done := make(chan struct{})
		go func() { defer close(done); c.streamChatWithID(s, "send it", "t1") }()
		return reg.code(t), done
	}
	s1, _ := store.GetOrCreateSession("u-t", "tui_t1")
	c1 := tui()
	code1, done1 := run(c1, s1.Key)
	c1.Close() // the TUI client goes away
	<-done1
	if p := gw.approvals.Pending(s1.Key); len(p) != 1 || p[0].Code != code1 {
		t.Fatalf("a TUI disconnect revoked the approval: %+v", p)
	}

	s2, _ := store.GetOrCreateSession("u-t", "tui_t2")
	c2 := tui()
	defer c2.Close()
	_, done2 := run(c2, s2.Key)
	c2.handleCommand(s2.Key, "/stop")
	if p := gw.approvals.Pending(s2.Key); len(p) != 0 {
		t.Fatalf("a TUI /stop left the approval pending: %+v", p)
	}
	<-done2
}

// Low 4: the catch-up keeps at most 16 open prompts, each cut to 4 KiB.
func TestLiveJoin_PromptCap(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_a")
	a := liveClient(t, gw, "a", "u-a", "aegis-mac", true)
	a.Send = make(chan []byte, 256)
	a.Watch(sess.Key)
	s, _, ctx := startSinkTurn(gw, a, sess.Key, "r1")
	for i := 0; i < 20; i++ {
		s.lt.deliver(&protocol.CommandResponse{BaseMessage: protocol.BaseMessage{Type: protocol.TypeCommandResponse},
			SessionKey: sess.Key, Command: "approval",
			Response: "APPROVAL NEEDED " + strings.Repeat("x", 8<<10), ApprovalCode: "C" + string(rune('A'+i)) + "2345"})
	}
	b := liveClient(t, gw, "b", "u-b", "aegis-iphone", true)
	b.Send = make(chan []byte, 256)
	openSession(gw, b, "watch", sess.Key)
	prompts := 0
	var start map[string]interface{}
	for _, f := range turnFrames(t, b) {
		if f["type"] == "stream_start" {
			start = f
		}
		if f["command"] == "approval" {
			prompts++
			if len(f["response"].(string)) > livePromptMax || f["truncated"] != true {
				t.Fatalf("buffered prompt not cut: %d", len(f["response"].(string)))
			}
		}
	}
	if prompts != livePromptsMax || start["truncated"] != true {
		t.Fatalf("catch-up: %d prompts, start %v", prompts, start)
	}
	s.Finish(ctx, &TurnResult{Content: "x", Raw: "x"})
}
