package gateway

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"conduit/internal/ai"
	"conduit/internal/protocol"
	"conduit/internal/tools"
)

// Thread sync Phase 3 (threads.live.v1): mirror, sequence numbers,
// catch-up, message ids, and that nothing changes for other connections.

// liveClient registers an owner connection with threads.v1 and, when live,
// threads.live.v1, named name in its hello.
func liveClient(t *testing.T, gw *Gateway, id, user, name string, live bool) *Client {
	t.Helper()
	c := threadClient(t, gw, id, user)
	c.setClientName(name)
	gw.handleThreadsLiveHello(c, live)
	drainAll(t, c)
	return c
}

// turnFrames drains c and keeps the turn frames (stream_*, tool_event,
// error_response, thread_message, approval frames).
func turnFrames(t *testing.T, c *Client) []map[string]interface{} {
	t.Helper()
	var out []map[string]interface{}
	for _, m := range drainAll(t, c) {
		switch m["type"] {
		case "stream_start", "stream_delta", "stream_end", "tool_event", "error_response", "thread_message",
			"approval_resolved":
			out = append(out, m)
		case "command_response":
			if m["command"] == "approval" || m["command"] == "dropped" || m["command"] == "steered" {
				out = append(out, m)
			}
		}
	}
	return out
}

// runSinkTurn plays a turn through a wsTurnSink started by starter.
func runSinkTurn(t *testing.T, gw *Gateway, starter *Client, key string, mid func()) {
	t.Helper()
	s := &wsTurnSink{g: gw, client: starter, sessionKey: key, requestID: "r1", userText: "compare Acme quotes"}
	ctx := ai.WithCurrentUserMessageID(context.Background(), "m-1")
	cb := s.Begin(ctx)
	cb("Acme ", false)
	s.ToolEvent(ctx, tools.ToolEventInfo{ToolName: "WebSearch", EventType: "start"})
	if mid != nil {
		mid()
	}
	cb("quotes", true)
	s.Finish(ctx, &TurnResult{Content: "Acme quotes", Raw: "Acme quotes", ReplyMessageID: "m-2"})
}

func seqOf(m map[string]interface{}) int {
	f, _ := m["seq"].(float64)
	return int(f)
}

// A live connection of the same principal that has the session open gets
// the turn as mirror frames with the starter's numbering; a threads.v1
// connection without live, and a member's connection, get nothing; the
// starter's frames carry seq and the message ids.
func TestLive_MirrorAndSequence(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	enableTestMembers(t, gw, "m_ana")
	sess, _ := store.GetOrCreateSession("u-a", "tui_a")
	a := liveClient(t, gw, "a", "u-a", "aegis-mac", true)
	b := liveClient(t, gw, "b", "u-b", "aegis-iphone", true)
	c := liveClient(t, gw, "c", "u-c", "aegis-old", false)
	m := newMemberWSClient("m", "m_ana")
	registerClient(gw, m)
	gw.handleThreadsHello(m, true)
	gw.handleThreadsLiveHello(m, true)
	drainAll(t, m)
	for _, cl := range []*Client{a, b, c, m} {
		cl.Watch(sess.Key)
	}
	runSinkTurn(t, gw, a, sess.Key, nil)

	af, bf := turnFrames(t, a), turnFrames(t, b)
	if len(af) != 5 || len(bf) != 5 {
		t.Fatalf("starter %d frames, mirror %d frames: %v / %v", len(af), len(bf), af, bf)
	}
	for i := range af {
		if seqOf(af[i]) != i+1 || seqOf(bf[i]) != i+1 || af[i]["type"] != bf[i]["type"] {
			t.Fatalf("frame %d: starter %v, mirror %v", i, af[i], bf[i])
		}
		if af[i]["mirror"] != nil || bf[i]["mirror"] != true || bf[i]["by"] != "aegis-mac" || bf[i]["request_id"] != "r1" {
			t.Fatalf("frame %d live fields: starter %v, mirror %v", i, af[i], bf[i])
		}
	}
	if af[0]["user_message_id"] != "m-1" || af[0]["user_message"] != nil {
		t.Fatalf("starter stream_start = %v", af[0])
	}
	um, _ := bf[0]["user_message"].(map[string]interface{})
	if um == nil || um["id"] != "m-1" || um["content"] != "compare Acme quotes" || um["role"] != "user" {
		t.Fatalf("mirror stream_start = %v", bf[0])
	}
	if af[4]["type"] != "stream_end" || af[4]["message_id"] != "m-2" || bf[4]["content"] != "Acme quotes" {
		t.Fatalf("stream_end: %v / %v", af[4], bf[4])
	}
	if got := turnFrames(t, c); len(got) != 0 {
		t.Fatalf("a connection without threads.live.v1 got %v", got)
	}
	if got := turnFrames(t, m); len(got) != 0 {
		t.Fatalf("a member's connection got the owner's turn: %v", got)
	}
	if gw.liveTurns().get(sess.Key) != nil {
		t.Fatal("the turn's live state outlived it")
	}
}

// A starter without threads.live.v1 gets byte-identical frames except
// the two optional ids (no seq, no mirror fields).
func TestLive_StarterWithoutLiveUnchanged(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_a")
	a := liveClient(t, gw, "a", "u-a", "aegis-old", false)
	b := liveClient(t, gw, "b", "u-b", "aegis-iphone", true)
	a.Watch(sess.Key)
	b.Watch(sess.Key)
	runSinkTurn(t, gw, a, sess.Key, nil)
	var raw []string
	for _, f := range rawFrames(a) {
		if strings.Contains(f, `"type":"stream_`) || strings.Contains(f, `"type":"tool_event"`) {
			raw = append(raw, normalizeFrame(f, []string{sess.Key}))
		}
	}
	want := []string{
		`{"type":"stream_start","id":"X","timestamp":"X","session_key":"KEYA","request_id":"r1","user_message_id":"m-1"}`,
		`{"type":"stream_delta","id":"X","timestamp":"X","session_key":"KEYA","request_id":"r1","delta":"Acme "}`,
		`{"type":"tool_event","id":"X","timestamp":"X","session_key":"KEYA","request_id":"r1","tool_name":"WebSearch","event_type":"start"}`,
		`{"type":"stream_delta","id":"X","timestamp":"X","session_key":"KEYA","request_id":"r1","delta":"quotes"}`,
		`{"type":"stream_end","id":"X","timestamp":"X","session_key":"KEYA","request_id":"r1","content":"Acme quotes","message_id":"m-2"}`,
	}
	if strings.Join(raw, "\n") != strings.Join(want, "\n") {
		t.Fatalf("frames:\n%s\nwant:\n%s", strings.Join(raw, "\n"), strings.Join(want, "\n"))
	}
	if bf := turnFrames(t, b); len(bf) != 5 || bf[0]["mirror"] != true {
		t.Fatalf("mirror = %v", bf)
	}
}

// A live connection that opens the session mid-turn gets the turn so far
// (merged deltas, tool events, original seqs, catchup), then live frames:
// no gap, no duplicate.
func TestLive_LateJoinCatchUp(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_a")
	a := liveClient(t, gw, "a", "u-a", "aegis-mac", true)
	b := liveClient(t, gw, "b", "u-b", "aegis-iphone", true)
	a.Watch(sess.Key)
	s := &wsTurnSink{g: gw, client: a, sessionKey: sess.Key, requestID: "r1", userText: "go"}
	ctx := ai.WithCurrentUserMessageID(context.Background(), "m-1")
	cb := s.Begin(ctx)
	cb("one ", false)
	cb("two ", false)
	s.ToolEvent(ctx, tools.ToolEventInfo{ToolName: "WebSearch", EventType: "start"})
	cb("three ", false)
	if got := turnFrames(t, b); len(got) != 0 {
		t.Fatalf("b got frames before opening the session: %v", got)
	}
	b.Watch(sess.Key)
	gw.liveJoin(b, sess.Key)
	cb("four", true)
	s.Finish(ctx, &TurnResult{Content: "one two three four", Raw: "x", ReplyMessageID: "m-2"})

	bf := turnFrames(t, b)
	var types []string
	last := 0
	for _, f := range bf {
		types = append(types, f["type"].(string))
		if seqOf(f) <= last {
			t.Fatalf("seq not increasing: %v", bf)
		}
		last = seqOf(f)
	}
	if strings.Join(types, ",") != "stream_start,stream_delta,tool_event,stream_delta,stream_delta,stream_end" {
		t.Fatalf("b frames = %v", types)
	}
	if bf[0]["catchup"] != true || bf[1]["catchup"] != true || bf[1]["delta"] != "one two " || seqOf(bf[1]) != 3 ||
		bf[3]["delta"] != "three " || bf[3]["catchup"] != true || bf[4]["catchup"] != nil || bf[4]["delta"] != "four" {
		t.Fatalf("catch-up = %v", bf)
	}
	text := ""
	for _, f := range bf {
		if d, ok := f["delta"].(string); ok {
			text += d
		}
	}
	if text != "one two three four" {
		t.Fatalf("text through the catch-up = %q", text)
	}
}

// The catch-up buffer is bounded; past the bound the catch-up says
// truncated and keeps the newest text.
func TestLive_CatchUpBounded(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_a")
	a := liveClient(t, gw, "a", "u-a", "aegis-mac", true)
	a.Send = make(chan []byte, 4096)
	a.Watch(sess.Key)
	s := &wsTurnSink{g: gw, client: a, sessionKey: sess.Key, requestID: "r1"}
	ctx := context.Background()
	cb := s.Begin(ctx)
	chunk := strings.Repeat("x", 8<<10)
	for i := 0; i < 40; i++ {
		cb(chunk, false)
		s.ToolEvent(ctx, tools.ToolEventInfo{ToolName: "Probe", EventType: "start"})
		cb(chunk, false)
	}
	cb("END", false)
	lt := gw.liveTurns().get(sess.Key)
	lt.mu.Lock()
	text, nTools, trunc := lt.text, lt.tools, lt.truncated
	lt.mu.Unlock()
	if text > liveMaxText || nTools > liveMaxTools || !trunc {
		t.Fatalf("buffer: %d bytes, %d tools, truncated %v", text, nTools, trunc)
	}
	b := liveClient(t, gw, "b", "u-b", "aegis-iphone", true)
	b.Send = make(chan []byte, 4096)
	b.Watch(sess.Key)
	gw.liveJoin(b, sess.Key)
	bf := turnFrames(t, b)
	if bf[0]["truncated"] != true {
		t.Fatalf("catch-up start = %v", bf[0])
	}
	if d, _ := bf[len(bf)-1]["delta"].(string); !strings.HasSuffix(d, "END") {
		t.Fatal("the newest text is not in the catch-up")
	}
	s.Finish(ctx, &TurnResult{Content: "x", Raw: "x"})
	drainAll(t, a)
}

// History-less open: a threads.v1 connection's watch/switch with
// "history": false is answered without history; the default is unchanged.
func TestLive_HistoryLessOpen(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	sess, _ := store.GetOrCreateSession("u-a", "tui_a")
	store.AddMessage(sess.Key, "user", "hello Acme", nil)
	a := liveClient(t, gw, "a", "u-a", "aegis-mac", true)
	var req protocol.SessionSwitch
	if err := json.Unmarshal([]byte(`{"type":"session_switch","action":"watch","session_key":"`+sess.Key+`","history":false}`), &req); err != nil {
		t.Fatal(err)
	}
	gw.handleWebSocketSessionSwitch(a, &req)
	for _, f := range drainAll(t, a) {
		if f["type"] == "session_switch" && f["history"] != nil {
			t.Fatalf("history sent: %v", f)
		}
	}
	req.History = nil
	gw.handleWebSocketSessionSwitch(a, &req)
	got := false
	for _, f := range drainAll(t, a) {
		if f["type"] == "session_switch" && f["history"] != nil {
			got = true
		}
	}
	if !got {
		t.Fatal("default watch lost its history")
	}
	var sw protocol.SessionSwitch
	if err := json.Unmarshal([]byte(`{"action":"switch","history":[{"role":"user","content":"x","timestamp":"2026-01-01T00:00:00Z"}]}`), &sw); err != nil || len(sw.History) != 1 || sw.HistoryOff() {
		t.Fatalf("a history list still decodes: %v %+v", err, sw)
	}
}

// threads.live.v1 is honoured only with threads.v1.
func TestLive_NegotiationNeedsThreads(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	c := newTestWSClient("x")
	registerClient(gw, c)
	gw.handleThreadsHello(c, false)
	gw.handleThreadsLiveHello(c, true)
	if c.LiveCapable() {
		t.Fatal("live without threads.v1")
	}
	bot := newAutomationWSClient("bot")
	registerClient(gw, bot)
	gw.handleThreadsHello(bot, true)
	gw.handleThreadsLiveHello(bot, true)
	if bot.LiveCapable() {
		t.Fatal("an automation token is live")
	}
}
