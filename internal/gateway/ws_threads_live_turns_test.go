package gateway

import (
	"context"
	"strings"
	"sync"
	"testing"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/tui"
)

// Thread sync Phase 3 with real turns: steering, interrupt and stop from a
// second device, and approvals answered on another device.

// liveRec is a live connection whose frames are recorded as they come.
func liveRec(t *testing.T, gw *Gateway, id, user, name string) (*Client, *wsRecorder) {
	t.Helper()
	c := liveClient(t, gw, id, user, name, true)
	return c, recordWS(t, c)
}

func (r *wsRecorder) withRequest(typ, requestID string) []map[string]interface{} {
	var out []map[string]interface{}
	for _, m := range r.find(typ, "") {
		if m["request_id"] == requestID {
			out = append(out, m)
		}
	}
	return out
}

// A message from device B into the turn device A started is folded into
// it: B gets queued (steer text) and steered with the stored id, A gets
// the folded message once, B sees A's turn as a mirror.
func TestLive_SteerFromSecondDevice(t *testing.T) {
	gw, store, p, reg := newSteerTestGateway(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_u-a")
	a, ra := liveRec(t, gw, "a", "u-a", "aegis-mac")
	b, rb := liveRec(t, gw, "b", "u-b", "aegis-iphone")

	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "r1", Text: "deploy"})
	}()
	waitEntered(t, p, 1)
	reg.waitEntered(t)
	doneB := make(chan struct{})
	go func() {
		defer close(doneB)
		gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "r2", Text: "use prod-2"})
	}()
	waitForCond(t, "B queued", func() bool { return len(rb.find("command_response", tui.QueuedNoticeCommand)) == 1 })
	if q := rb.find("command_response", tui.QueuedNoticeCommand)[0]; q["response"] != steerAckText {
		t.Fatalf("B queued = %v, want the steer text", q)
	}
	close(reg.gate)
	<-doneA
	<-doneB
	waitForCond(t, "B steered", func() bool { return len(rb.find("command_response", tui.SteeredNoticeCommand)) == 1 })
	st := rb.find("command_response", tui.SteeredNoticeCommand)[0]
	if st["request_id"] != "r2" || st["message_id"] == nil || st["message_id"] == "" {
		t.Fatalf("steered = %v", st)
	}
	waitForCond(t, "A told", func() bool { return len(ra.find("thread_message", "")) == 1 })
	tm := ra.find("thread_message", "")[0]
	msg, _ := tm["message"].(map[string]interface{})
	if tm["steered"] != true || tm["by"] != "aegis-iphone" || tm["into_request_id"] != "r1" || tm["request_id"] != "r2" ||
		msg["id"] != st["message_id"] || msg["content"] != "use prod-2" {
		t.Fatalf("thread_message = %v", tm)
	}
	if len(rb.find("thread_message", "")) != 0 {
		t.Fatal("the sender got its own folded message")
	}
	waitForCond(t, "B mirror end", func() bool { return len(rb.withRequest("stream_end", "r1")) == 1 })
	if e := rb.withRequest("stream_end", "r1")[0]; e["mirror"] != true || e["by"] != "aegis-mac" {
		t.Fatalf("B's mirror stream_end = %v", e)
	}
	if p.callCount() != 2 {
		t.Fatalf("provider calls = %d, want 2 (one turn)", p.callCount())
	}
}

// An interrupt from device B stops A's turn (its live stream_end says
// cancelled, by B; nothing of it is stored) and B's message runs next.
func TestLive_InterruptFromSecondDevice(t *testing.T) {
	gw, store, p := newTurnTestGateway(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_u-a")
	a, ra := liveRec(t, gw, "a", "u-a", "aegis-mac")
	b, rb := liveRec(t, gw, "b", "u-b", "aegis-iphone")
	p.hold(1)
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "r1", Text: "long job"})
	}()
	waitEntered(t, p, 1)
	gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "r2", Text: "do this instead", Mode: protocol.ChatModeInterrupt})
	<-doneA
	waitForCond(t, "A cancelled", func() bool { return len(ra.withRequest("stream_end", "r1")) == 1 })
	if e := ra.withRequest("stream_end", "r1")[0]; e["cancelled"] != true || e["by"] != "aegis-iphone" || e["content"] != "" {
		t.Fatalf("A's stream_end = %v", e)
	}
	waitForCond(t, "B's reply", func() bool { return len(rb.withRequest("stream_end", "r2")) == 1 })
	if e := rb.withRequest("stream_end", "r2")[0]; e["content"] != "reply 2" || e["message_id"] == nil {
		t.Fatalf("B's stream_end = %v", e)
	}
	want := "user:long job|user:do this instead|assistant:reply 2"
	if got := strings.Join(transcript(t, store, sess.Key), "|"); got != want {
		t.Fatalf("transcript = %s, want %s", got, want)
	}
	// An unknown mode is refused with the request id.
	gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "r3", Text: "x", Mode: "later"})
	waitForCond(t, "refusal", func() bool { return len(rb.withRequest("error_response", "r3")) == 1 })
	if e := rb.withRequest("error_response", "r3")[0]; e["code"] != "invalid_request" {
		t.Fatalf("refusal = %v", e)
	}
}

// /stop from device B stops the turn A started.
func TestLive_StopFromSecondDevice(t *testing.T) {
	gw, store, p := newTurnTestGateway(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_u-a")
	a, ra := liveRec(t, gw, "a", "u-a", "aegis-mac")
	b, _ := liveRec(t, gw, "b", "u-b", "aegis-iphone")
	p.hold(1)
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "r1", Text: "long job"})
	}()
	waitEntered(t, p, 1)
	gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "s1", Text: "/stop"})
	<-doneA
	waitForCond(t, "A cancelled", func() bool { return len(ra.withRequest("stream_end", "r1")) == 1 })
	if e := ra.withRequest("stream_end", "r1")[0]; e["cancelled"] != true || e["by"] != "aegis-iphone" {
		t.Fatalf("A's stream_end = %v", e)
	}
}

// An approval prompt raised by A's turn is shown on B too; B answers it,
// every live device is told it was answered by B, a second answer is told
// the same, and a member's connection sees nothing.
func TestLive_ApprovalAnsweredOnSecondDevice(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	enableTestMembers(t, gw, "m_ana")
	gw.initApprovals()
	sess, _ := store.GetOrCreateSession("u-a", "tui_u-a")
	a := liveClient(t, gw, "a", "u-a", "aegis-mac", true)
	b := liveClient(t, gw, "b", "u-b", "aegis-iphone", true)
	m := newMemberWSClient("m", "m_ana")
	registerClient(gw, m)
	gw.handleThreadsHello(m, true)
	gw.handleThreadsLiveHello(m, true)
	drainAll(t, m)
	for _, c := range []*Client{a, b, m} {
		c.Watch(sess.Key)
	}
	ctx := approval.WithInteractiveOrigin(context.Background(), approval.Origin{
		Source: "websocket", ChannelID: sess.ChannelID, UserID: "u-a", SessionKey: sess.Key,
		Notify: gw.wsApprovalNotifier(a, sess.Key),
	})
	ctx = principal.With(ctx, principal.Owner)
	ran := make(chan struct{})
	var once sync.Once
	tk, err := gw.approvals.Request(ctx, approval.Action{
		Kind: "email.send_as_owner", Title: "send to Acme",
		Fingerprint: approval.Fingerprint("email.send_as_owner", map[string]string{"to": "acme"}),
	}, func(context.Context, approval.Ticket) (string, error) {
		once.Do(func() { close(ran) })
		return "sent", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	af, bf := turnFrames(t, a), turnFrames(t, b)
	if len(af) != 1 || af[0]["approval_code"] != tk.Code || af[0]["mirror"] != nil {
		t.Fatalf("A's prompt = %v", af)
	}
	if len(bf) != 1 || bf[0]["approval_code"] != tk.Code || bf[0]["mirror"] != true || bf[0]["by"] != "aegis-mac" {
		t.Fatalf("B's prompt = %v", bf)
	}
	gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "y1", Text: "yes " + tk.Code})
	<-ran
	var ar, br []map[string]interface{}
	waitForCond(t, "approval_resolved on both", func() bool {
		for _, f := range drainAll(t, a) {
			if f["type"] == "approval_resolved" {
				ar = append(ar, f)
			}
		}
		for _, f := range drainAll(t, b) {
			if f["type"] == "approval_resolved" {
				br = append(br, f)
			}
		}
		// One "resolving" frame when the reply bound, then the final one.
		return len(ar) == 2 && len(br) == 2
	})
	if ar[0]["resolving"] != true || ar[1]["decision"] != "approved" || ar[1]["by"] != "aegis-iphone" || ar[1]["approval_code"] != tk.Code || ar[1]["resolving"] != nil {
		t.Fatalf("approval_resolved = %v", ar)
	}
	// A second answer from another device: told again, not a wrong code.
	gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: sess.Key, RequestID: "y2", Text: "yes " + tk.Code})
	again := turnFrames(t, a)
	if len(again) != 1 || again[0]["type"] != "approval_resolved" || again[0]["by"] != "aegis-iphone" {
		t.Fatalf("second answer = %v", again)
	}
	if got := turnFrames(t, m); len(got) != 0 {
		t.Fatalf("a member saw the owner's approval: %v", got)
	}
}
