package gateway

import (
	"context"
	"strings"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/tools"
)

// Thread sync Phase 3 fix round: joining through session_switch, slow
// mirrors, a starter that disconnects, the catch-up buffer bound, and the
// window between stream_end and the turn's release.

// openSession opens key on c through the real session_switch path.
func openSession(gw *Gateway, c *Client, action, key string) {
	gw.handleWebSocketSessionSwitch(c, &protocol.SessionSwitch{Action: action, SessionKey: key})
}

// startSinkTurn begins a turn through a wsTurnSink started by starter and
// sends one delta.
func startSinkTurn(gw *Gateway, starter *Client, key, requestID string) (*wsTurnSink, ai.StreamCallback, context.Context) {
	s := &wsTurnSink{g: gw, client: starter, sessionKey: key, requestID: requestID, userText: "compare Acme quotes"}
	ctx := ai.WithCurrentUserMessageID(context.Background(), "m-1")
	cb := s.Begin(ctx)
	cb("Acme ", false)
	return s, cb, ctx
}

func liveMember(t *testing.T, gw *Gateway, id, member string) *Client {
	t.Helper()
	m := newMemberWSClient(id, member)
	registerClient(gw, m)
	gw.handleThreadsHello(m, true)
	gw.handleThreadsLiveHello(m, true)
	m.setClientName("aegis-" + id)
	drainAll(t, m)
	if !m.LiveCapable() {
		t.Fatalf("member %s is not live", id)
	}
	return m
}

// Required test 1: a member who tries to watch or switch into the owner's
// session, or another member's, mid-turn is refused and gets no catch-up,
// no mirror frame and no approval frame; the owner trying a member's
// session likewise.
func TestLiveJoin_CrossPrincipalRefused(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	enableTestMembers(t, gw, "m_ana", "m_bo")
	gw.initApprovals()
	t.Cleanup(gw.approvals.Close)
	owner := liveClient(t, gw, "o", "u-a", "aegis-mac", true)
	ownerSess, _ := store.GetOrCreateSession("u-a", "tui_a")
	ana := liveMember(t, gw, "ana", "m_ana")
	bo := liveMember(t, gw, "bo", "m_bo")
	boSess := mustSession(t, store, "ws_bo_1", "principal:m_bo", "websocket")
	if _, err := store.StampSessionPrincipal(boSess.Key, "m_bo"); err != nil {
		t.Fatal(err)
	}
	owner.Watch(ownerSess.Key)
	bo.Watch(boSess.Key)
	ownerTurn, ocb, octx := startSinkTurn(gw, owner, ownerSess.Key, "r-o")
	boTurn, bcb, bctx := startSinkTurn(gw, bo, boSess.Key, "r-b")
	// The owner's turn raises a prompt.
	octxA := approval.WithInteractiveOrigin(principal.With(context.Background(), principal.Owner), approval.Origin{
		Source: "websocket", ChannelID: ownerSess.ChannelID, UserID: "u-a", SessionKey: ownerSess.Key,
		Notify: gw.wsApprovalNotifier(owner, ownerSess.Key),
	})
	if _, err := gw.approvals.Request(octxA, approval.Action{Kind: "k", Title: "send", Fingerprint: "f"},
		func(context.Context, approval.Ticket) (string, error) { return "", nil }); err != nil {
		t.Fatal(err)
	}
	drainAll(t, owner)
	drainAll(t, bo)
	for _, action := range []string{"watch", "switch"} {
		openSession(gw, ana, action, ownerSess.Key)
		openSession(gw, ana, action, boSess.Key)
		openSession(gw, owner, action, boSess.Key)
	}
	ocb("more", true)
	bcb("more", true)
	ownerTurn.Finish(octx, &TurnResult{Content: "x", Raw: "x"})
	boTurn.Finish(bctx, &TurnResult{Content: "x", Raw: "x"})
	refusals := 0
	for _, f := range drainAll(t, ana) {
		switch f["type"] {
		case "error_response":
			if f["code"] != "forbidden" {
				t.Fatalf("ana got %v", f)
			}
			refusals++
		default:
			t.Fatalf("ana got a frame of a turn she may not see: %v", f)
		}
	}
	if refusals != 4 {
		t.Fatalf("ana refused %d times, want 4", refusals)
	}
	for _, f := range drainAll(t, owner) {
		if f["request_id"] == "r-b" || f["session_key"] == boSess.Key && f["type"] != "error_response" {
			t.Fatalf("the owner got a frame of a member's turn: %v", f)
		}
	}
}

// Required test 2: a mirror whose send buffer is full loses deltas and is
// closed on its first other frame; the starter's stream is whole, and no
// frame is sent with the turn's lock held.
func TestLiveJoin_SlowMirror(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_a")
	a := liveClient(t, gw, "a", "u-a", "aegis-mac", true)
	b := liveClient(t, gw, "b", "u-b", "aegis-iphone", true)
	a.Watch(sess.Key)
	openSession(gw, b, "watch", sess.Key)
	drainAll(t, b)
	b.Send = make(chan []byte, 1)
	b.CloseFrame = make(chan []byte, 1)
	b.Send <- []byte(`{}`) // full
	locked := 0
	liveSendObserver = func(lt *wsLiveTurn, _ *Client) {
		if !lt.mu.TryLock() {
			locked++
			return
		}
		lt.mu.Unlock()
	}
	t.Cleanup(func() { liveSendObserver = nil })
	runSinkTurn(t, gw, a, sess.Key, nil)
	if locked != 0 {
		t.Fatalf("%d frames were sent with the turn's lock held", locked)
	}
	af := turnFrames(t, a)
	if len(af) != 5 || af[4]["type"] != "stream_end" || af[4]["content"] != "Acme quotes" {
		t.Fatalf("starter frames = %v", af)
	}
	select {
	case <-b.CloseFrame:
	default:
		t.Fatal("the slow mirror was not closed")
	}
}

// Required test 3: the starter disconnects mid-turn while a live and a
// non-live connection of the owner watch: each gets every later frame
// once (mirror frames for the live one, plain for the other); a prompt
// raised then goes to both, never to an automation token watching the
// session under the same user name (L5).
func TestLiveJoin_StarterGone(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	gw.initApprovals()
	t.Cleanup(gw.approvals.Close)
	sess, _ := store.GetOrCreateSession("u-a", "tui_a")
	a := liveClient(t, gw, "a", "u-a", "aegis-mac", true)
	live := liveClient(t, gw, "l", "u-b", "aegis-iphone", true)
	old := liveClient(t, gw, "o", "u-a", "aegis-old", false)
	bot := newAutomationWSClient("bot")
	bot.UserID = "u-a" // same identity as the starter: a turn heir, never an approver
	bot.setClientName("aegis-mac")
	registerClient(gw, bot)
	a.Watch(sess.Key)
	for _, c := range []*Client{live, old} {
		openSession(gw, c, "watch", sess.Key)
		drainAll(t, c)
	}
	bot.Watch(sess.Key)
	s, cb, ctx := startSinkTurn(gw, a, sess.Key, "r1")
	drainAll(t, live)
	drainAll(t, old)
	drainAll(t, bot)
	a.markDone()
	cb("two ", false)
	octx := approval.WithInteractiveOrigin(principal.With(context.Background(), principal.Owner), approval.Origin{
		Source: "websocket", ChannelID: sess.ChannelID, UserID: "u-a", SessionKey: sess.Key,
		Notify: gw.wsApprovalNotifier(a, sess.Key),
	})
	tk, err := gw.approvals.Request(octx, approval.Action{Kind: "k", Title: "send", Fingerprint: "f"},
		func(context.Context, approval.Ticket) (string, error) { return "", nil })
	if err != nil {
		t.Fatal(err)
	}
	cb("three", true)
	s.Finish(ctx, &TurnResult{Content: "Acme two three", Raw: "x"})

	lf := turnFrames(t, live)
	if types := liveTypes(lf); types != "stream_delta,command_response,stream_delta,stream_end" {
		t.Fatalf("live heir frames = %s", types)
	}
	for _, f := range lf {
		if f["mirror"] != true {
			t.Fatalf("live heir frame not a mirror: %v", f)
		}
	}
	if lf[1]["approval_code"] != tk.Code {
		t.Fatalf("live heir prompt = %v", lf[1])
	}
	// The prompt says when it stops taking an answer, for a countdown.
	if at, _ := lf[1]["approval_expires_at"].(string); at == "" || at != tk.ExpiresAt.UTC().Format(time.RFC3339) {
		t.Fatalf("live heir prompt expires at %q, ticket at %v", at, tk.ExpiresAt)
	}
	of := turnFrames(t, old)
	if types := liveTypes(of); types != "stream_delta,command_response,stream_delta,stream_end" {
		t.Fatalf("non-live heir frames = %s", types)
	}
	if of[1]["approval_code"] != nil || of[1]["approval_expires_at"] != nil || of[1]["seq"] != nil || !strings.HasPrefix(of[1]["response"].(string), "APPROVAL NEEDED") {
		t.Fatalf("non-live heir prompt = %v", of[1])
	}
	for _, f := range turnFrames(t, bot) {
		if f["command"] == "approval" {
			t.Fatalf("an automation token was shown the approval: %v", f)
		}
	}
}

func liveTypes(fs []map[string]interface{}) string {
	var out []string
	for _, f := range fs {
		out = append(out, f["type"].(string))
	}
	return strings.Join(out, ",")
}

// Required test 6: a member disabled mid-turn stops receiving mirror frames
// at the next frame after the registry check (liveMemberRecheck, 0 here).
func TestLiveJoin_MemberDisabledMidTurn(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	root := enableTestMembers(t, gw, "m_ana")
	old := liveMemberRecheck
	liveMemberRecheck = 0
	t.Cleanup(func() { liveMemberRecheck = old })
	sess := mustSession(t, store, "ws_ana_1", "principal:m_ana", "websocket")
	if _, err := store.StampSessionPrincipal(sess.Key, "m_ana"); err != nil {
		t.Fatal(err)
	}
	a := liveMember(t, gw, "a", "m_ana")
	b := liveMember(t, gw, "b", "m_ana")
	a.Watch(sess.Key)
	openSession(gw, b, "watch", sess.Key)
	drainAll(t, b)
	s, cb, ctx := startSinkTurn(gw, a, sess.Key, "r1")
	if got := turnFrames(t, b); len(got) != 2 {
		t.Fatalf("mirror before the disable = %v", got)
	}
	setMemberDisabled(t, root, "m_ana")
	cb("after", false)
	s.ToolEvent(ctx, tools.ToolEventInfo{ToolName: "WebSearch", EventType: "start"})
	s.Finish(ctx, &TurnResult{Content: "x", Raw: "x"})
	if got := turnFrames(t, b); len(got) != 0 {
		t.Fatalf("a disabled member's mirror got %v", got)
	}
}

// L1: once stream_end is out, a connection that opens the session gets no
// part of the turn, and session_info says not busy, although the runner
// still holds the session.
func TestLiveJoin_AfterStreamEnd(t *testing.T) {
	gw, store, _ := newTurnTestGateway(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_a")
	a := liveClient(t, gw, "a", "u-a", "aegis-mac", true)
	b := liveClient(t, gw, "b", "u-b", "aegis-iphone", true)
	b.mu.Lock()
	b.sessionInfo = true
	b.mu.Unlock()
	a.Watch(sess.Key)
	s, cb, ctx := startSinkTurn(gw, a, sess.Key, "r1")
	r := gw.turns()
	r.active.mu.Lock()
	r.active.get()[sess.Key] = func() {} // the runner still holds the session
	r.active.mu.Unlock()
	cb("done", true)
	s.streamEnd("Acme done", &TurnResult{})
	if gw.sessionBusy(sess.Key) {
		t.Fatal("thread.busy and session_info would say busy after stream_end")
	}
	openSession(gw, b, "switch", sess.Key)
	for _, f := range drainAll(t, b) {
		switch f["type"] {
		case "stream_start", "stream_delta", "stream_end", "tool_event":
			t.Fatalf("joiner got a frame of an ended turn: %v", f)
		case "session_info":
			if f["busy"] == true {
				t.Fatalf("session_info says busy after stream_end: %v", f)
			}
		}
	}
	s.Finish(ctx, &TurnResult{Content: "x", Raw: "x"})
	r.active.mu.Lock()
	delete(r.active.get(), sess.Key)
	r.active.mu.Unlock()
}

// M4: a large tool result is buffered cut to 2 KiB (truncated) while the
// live frames keep it whole; five minutes of thinking ticks buffer one
// frame; the buffer stays within its byte budget.
func TestLiveJoin_BufferBound(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_a")
	a := liveClient(t, gw, "a", "u-a", "aegis-mac", true)
	a.Send = make(chan []byte, 8192)
	a.Watch(sess.Key)
	s, cb, ctx := startSinkTurn(gw, a, sess.Key, "r1")
	big := strings.Repeat("r", 1<<20)
	s.ToolEvent(ctx, tools.ToolEventInfo{ToolName: "Read", EventType: "complete", Result: big})
	for i := 0; i < 100; i++ { // 5 minutes at one tick per 3 s
		s.ToolEvent(ctx, tools.ToolEventInfo{ToolName: "Thinking...", EventType: "thinking"})
	}
	lt := gw.liveTurns().get(sess.Key)
	lt.mu.Lock()
	var read *protocol.ToolEvent
	for _, f := range lt.frames {
		if te, ok := f.msg.(*protocol.ToolEvent); ok && te.ToolName == "Read" {
			read = te
		}
	}
	lt.mu.Unlock()
	if read == nil || len(read.Result) > liveToolFieldMax || !read.Truncated {
		t.Fatalf("buffered tool result not cut: %+v", read != nil)
	}
	chunk := strings.Repeat("<x>", 3<<10) // escapes to 6x in JSON
	for i := 0; i < 40; i++ {
		cb(chunk, false)
		s.ToolEvent(ctx, tools.ToolEventInfo{ToolName: "Probe", EventType: "start", Args: map[string]interface{}{"q": chunk}})
	}
	cb("END", false)
	lt.mu.Lock()
	bytes, trunc, thinking := lt.bytes, lt.truncated, lt.thinking
	nThinking := 0
	for _, f := range lt.frames {
		if te, ok := f.msg.(*protocol.ToolEvent); ok && te.EventType == "thinking" {
			nThinking++
		}
	}
	lt.mu.Unlock()
	if bytes > liveMaxBytes || !trunc || nThinking != 0 || thinking == nil {
		t.Fatalf("buffer: %d bytes, truncated %v, %d thinking frames, latest %v", bytes, trunc, nThinking, thinking)
	}
	var whole bool
	for _, f := range drainAll(t, a) {
		if f["tool_name"] == "Read" && len(f["result"].(string)) == 1<<20 {
			whole = true
		}
	}
	if !whole {
		t.Fatal("the starter did not get the whole tool result")
	}
	b := liveClient(t, gw, "b", "u-b", "aegis-iphone", true)
	b.Send = make(chan []byte, 8192)
	openSession(gw, b, "watch", sess.Key)
	var size int
	var startTrunc bool
	var last map[string]interface{}
	for _, f := range turnFrames(t, b) {
		if f["type"] == "stream_start" {
			startTrunc = f["truncated"] == true
		}
		if f["type"] == "tool_event" && f["tool_name"] != "Thinking..." {
			res, _ := f["result"].(string)
			args, _ := f["args"].(string)
			if len(res) > liveToolFieldMax || len(args) > liveToolFieldMax {
				t.Fatalf("buffered tool event not cut: result %d, args %d", len(res), len(args))
			}
			if (f["tool_name"] == "Read" || f["tool_name"] == "Probe") && f["truncated"] != true {
				t.Fatalf("cut tool event not marked truncated: %v", f["tool_name"])
			}
		}
		size++
		last = f
	}
	if !startTrunc || size == 0 {
		t.Fatalf("catch-up start truncated %v, %d frames", startTrunc, size)
	}
	if d, _ := last["delta"].(string); !strings.HasSuffix(d, "END") {
		t.Fatalf("the newest text is not last in the catch-up: %v", last["type"])
	}
	s.Finish(ctx, &TurnResult{Content: "x", Raw: "x"})
}

// L7 and L8: a folded message is a numbered frame of the turn and is in a
// late joiner's catch-up; a mirror that closed is dropped from seen.
func TestLiveJoin_SteerInSequenceAndSeenPruned(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_a")
	a := liveClient(t, gw, "a", "u-a", "aegis-mac", true)
	b := liveClient(t, gw, "b", "u-b", "aegis-iphone", true)
	a.Watch(sess.Key)
	openSession(gw, b, "watch", sess.Key)
	drainAll(t, b)
	s, cb, ctx := startSinkTurn(gw, a, sess.Key, "r1")
	gw.liveSteerStored(sess.Key, TurnRequest{ClientID: b.ID, ClientName: "aegis-iphone", RequestID: "r2",
		Text: "also job C", Principal: principal.Owner}, "m-3")
	af := turnFrames(t, a)
	if len(af) != 3 || af[2]["type"] != "thread_message" || seqOf(af[2]) != 3 || af[2]["into_request_id"] != "r1" {
		t.Fatalf("starter frames = %v", af)
	}
	if bf := turnFrames(t, b); len(bf) != 2 {
		t.Fatalf("the sender got its own folded message: %v", bf)
	}
	b.markDone()
	cb("x", false)
	lt := gw.liveTurns().get(sess.Key)
	lt.mu.Lock()
	_, kept := lt.seen[b]
	lt.mu.Unlock()
	if kept {
		t.Fatal("a closed connection stayed in seen")
	}
	c := liveClient(t, gw, "c", "u-c", "aegis-ipad", true)
	openSession(gw, c, "watch", sess.Key)
	cf := turnFrames(t, c)
	found := false
	for _, f := range cf {
		if f["type"] == "thread_message" && f["catchup"] == true && seqOf(f) == 3 {
			found = true
		}
	}
	if !found {
		t.Fatalf("catch-up lacks the folded message: %v", cf)
	}
	s.Finish(ctx, &TurnResult{Content: "x", Raw: "x"})
}
