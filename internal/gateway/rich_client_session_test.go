package gateway

import (
	"context"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/protocol"
)

// nextOfType drains the client's queue until a message of the given type.
func nextOfType(t *testing.T, c *Client, typ string) map[string]interface{} {
	t.Helper()
	for i := 0; i < 8; i++ {
		msg := drainClientMessage(t, c)
		if msg["type"] == typ {
			return msg
		}
	}
	t.Fatalf("no %s message was sent", typ)
	return nil
}

func TestSessionInfoDescribesTheSession(t *testing.T) {
	gw, store, _ := newTestGatewayWithRouter(t)
	sess, err := store.GetOrCreateSession("user1", "ws_test")
	if err != nil {
		t.Fatal(err)
	}

	// Defaults: the provider's model and its configured window.
	info := gw.buildSessionInfo(sess)
	if info.Model != "llama3" || !info.ModelIsDefault || info.Provider != "testprov" || info.ContextWindow != 8000 {
		t.Fatalf("default info = %+v", info)
	}
	if info.ContextTokens != 0 || len(info.Commands) == 0 {
		t.Fatalf("default info = %+v", info)
	}
	// Aliases come sorted, so a picker is stable.
	if len(info.Models) != 3 || info.Models[0].Alias != "custom" || info.Models[1].Alias != "haiku" || info.Models[2].Alias != "sonnet" {
		t.Fatalf("models = %+v", info.Models)
	}

	// After a turn and a model switch.
	_ = store.SetSessionContextBatch(sess.Key, map[string]string{
		"model": "claude-haiku-4-5-20251001", "last_prompt_tokens": "1234",
	})
	sess, _ = store.GetSession(sess.Key)
	info = gw.buildSessionInfo(sess)
	if info.Model != "claude-haiku-4-5-20251001" || info.ModelIsDefault || info.ContextTokens != 1234 {
		t.Fatalf("switched info = %+v", info)
	}
	current := ""
	for _, m := range info.Models {
		if m.Current {
			current += m.Alias
		}
	}
	if current != "haiku" {
		t.Fatalf("current alias = %q, want haiku", current)
	}

	// No session yet: what a new one would start with.
	if none := gw.buildSessionInfo(nil); none.Model != "llama3" || none.ContextTokens != 0 {
		t.Fatalf("info without a session = %+v", none)
	}
}

func TestSessionInfoFollowsCommandsForClientsThatAskedForIt(t *testing.T) {
	gw, store, _ := newTestGatewayWithRouter(t)
	sess, err := store.GetOrCreateSession("user1", "ws_test")
	if err != nil {
		t.Fatal(err)
	}
	_ = store.SetSessionContext(sess.Key, "last_prompt_tokens", "5000")

	// A client that did not declare the capability gets the command
	// response and nothing else.
	plain := newTestWSClient("plain")
	gw.handleWebSocketCommandFromChat(context.Background(), plain, "ws_test", "user1", sess.Key, "/context")
	if msg := drainClientMessage(t, plain); msg["type"] != string(protocol.TypeCommandResponse) {
		t.Fatalf("first message = %v", msg["type"])
	}
	if len(plain.Send) != 0 {
		t.Fatalf("a client without session.info.v1 was sent %d extra message(s)", len(plain.Send))
	}

	rich := newTestWSClient("rich")
	rich.setSessionInfoCapable(true)
	gw.handleWebSocketCommandFromChat(context.Background(), rich, "ws_test", "user1", sess.Key, "/reset")
	info := nextOfType(t, rich, string(protocol.TypeSessionInfo))
	if info["session_key"] != sess.Key || info["model"] != "llama3" {
		t.Fatalf("session_info = %v", info)
	}
	if _, has := info["context_tokens"]; has {
		t.Fatalf("context_tokens survived /reset: %v", info["context_tokens"])
	}

	// A hello with the capability is answered with the info as well.
	hello := newTestWSClient("hello")
	gw.handleClientHello(hello, &protocol.ClientHello{
		Client: "aegis-test", Capabilities: []string{protocol.CapabilitySessionInfoV1}, SessionKey: sess.Key,
	})
	if got := nextOfType(t, hello, string(protocol.TypeSessionInfo)); got["session_key"] != sess.Key {
		t.Fatalf("hello session_info = %v", got)
	}
}

// The context meter follows the conversation: stream_end reports how much
// of the window is occupied (cached prompt included), not the turn's
// uncached input, and a client that asked for session info gets it again
// after every turn.
func TestTurnEndReportsContextOccupancy(t *testing.T) {
	gw, store, _ := newTestGatewayWithRouter(t)
	sess, err := store.GetOrCreateSession("user1", "ws_test")
	if err != nil {
		t.Fatal(err)
	}
	// What the router records for the turn: occupancy, not the uncached sum.
	_ = store.SetSessionContext(sess.Key, "last_prompt_tokens", "41250")

	client := newTestWSClient("rich")
	client.setSessionInfoCapable(true)
	sink := &wsTurnSink{g: gw, client: client, sessionKey: sess.Key, requestID: "r1"}
	sink.Finish(context.Background(), &TurnResult{
		Content: "done", Raw: "done",
		// With prompt caching almost all of the prompt is a cache read.
		Usage: &ai.Usage{PromptTokens: 12, CompletionTokens: 300, CacheReadInputTokens: 41000, CacheCreationInputTokens: 238},
	})

	end := nextOfType(t, client, string(protocol.TypeStreamEnd))
	if end["context_tokens"] != float64(41250) || end["prompt_tokens"] != float64(12) || end["context_window"] != float64(8000) {
		t.Fatalf("stream_end = %v", end)
	}
	info := nextOfType(t, client, string(protocol.TypeSessionInfo))
	if info["context_tokens"] != float64(41250) || info["session_key"] != sess.Key {
		t.Fatalf("session_info after the turn = %v", info)
	}

	// A turn that reports no usage still refreshes the meter from the store.
	_ = store.SetSessionContext(sess.Key, "last_prompt_tokens", "52000")
	sink.Finish(context.Background(), &TurnResult{Content: "again", Raw: "again"})
	if info := nextOfType(t, client, string(protocol.TypeSessionInfo)); info["context_tokens"] != float64(52000) {
		t.Fatalf("session_info without usage = %v", info)
	}

	// A client that did not ask gets the stream end and nothing more.
	plain := newTestWSClient("plain")
	(&wsTurnSink{g: gw, client: plain, sessionKey: sess.Key, requestID: "r2"}).Finish(
		context.Background(), &TurnResult{Content: "x", Raw: "x"})
	if msg := drainClientMessage(t, plain); msg["type"] != string(protocol.TypeStreamEnd) || len(plain.Send) != 0 {
		t.Fatalf("plain client: %v, %d more queued", msg["type"], len(plain.Send))
	}
}

// A connection can have several sessions open (threads). Each stays
// watched after the client moves on, so its canvas and its session info
// still reach the connection.
func TestClientWatchesEverySessionItOpened(t *testing.T) {
	c := newTestWSClient("threads")
	if c.Watches("") || c.Watches("a") {
		t.Fatal("a new client watches nothing")
	}
	c.SetSessionKey("a")
	c.SetSessionKey("b")
	if c.SessionKey() != "b" || !c.Watches("a") || !c.Watches("b") || c.Watches("c") {
		t.Fatalf("after two sessions: active=%q", c.SessionKey())
	}
	// Bounded: the oldest is forgotten, the active one never is.
	for i := 0; i < maxWatchedSessions; i++ {
		c.SetSessionKey("s" + string(rune('A'+i)))
	}
	if c.Watches("a") || c.Watches("b") || !c.Watches(c.SessionKey()) {
		t.Fatal("the watch list is not bounded as intended")
	}
	// Coming back to a session moves it to the front of the line.
	c.SetSessionKey("sA")
	for i := 0; i < maxWatchedSessions-1; i++ {
		c.SetSessionKey("t" + string(rune('A'+i)))
	}
	if !c.Watches("sA") {
		t.Fatal("a re-opened session was evicted as if it were the oldest")
	}
}

func TestSessionInfoListsSubAgentsAndFollowsThem(t *testing.T) {
	gw, store, _ := newTestGatewayWithRouter(t)
	parent, err := store.GetOrCreateSession("user1", "ws_test")
	if err != nil {
		t.Fatal(err)
	}
	client := newTestWSClient("rich")
	client.setSessionInfoCapable(true)
	client.SetSessionKey(parent.Key)
	// The client has moved to another thread; the parent is still open.
	client.SetSessionKey("another-thread")
	gw.ws.ClientMu.Lock()
	gw.ws.Clients[client.ID] = client
	gw.ws.ClientMu.Unlock()

	gw.sendSessionInfo(client, parent.Key)
	info := nextOfType(t, client, string(protocol.TypeSessionInfo))
	if list, ok := info["subagents"].([]interface{}); !ok || len(list) != 0 {
		t.Fatalf("subagents without any = %v", info["subagents"])
	}

	gw.turns().RegisterSubAgent(SubAgentInfo{
		SessionKey: "subagent_1", ParentSessionKey: parent.Key, Label: "survey",
		Task: "Survey the alpha logs", Status: SubAgentRunning, StartedAt: time.Now(),
	}, func() {})
	gw.notifySubAgentChange(parent.Key)
	info = nextOfType(t, client, string(protocol.TypeSessionInfo))
	list, _ := info["subagents"].([]interface{})
	if len(list) != 1 {
		t.Fatalf("subagents = %v", info["subagents"])
	}
	sub := list[0].(map[string]interface{})
	if sub["label"] != "survey" || sub["status"] != "running" || sub["task"] != "Survey the alpha logs" || info["session_key"] != parent.Key {
		t.Fatalf("subagent = %v", sub)
	}

	gw.turns().finishSubAgent("subagent_1", SubAgentCompleted)
	gw.notifySubAgentChange(parent.Key)
	info = nextOfType(t, client, string(protocol.TypeSessionInfo))
	sub = info["subagents"].([]interface{})[0].(map[string]interface{})
	if sub["status"] != "completed" || sub["ended_at"] == nil {
		t.Fatalf("finished subagent = %v", sub)
	}

	// A connection that never opened the parent is not told.
	other := newTestWSClient("other")
	other.setSessionInfoCapable(true)
	gw.ws.ClientMu.Lock()
	gw.ws.Clients[other.ID] = other
	gw.ws.ClientMu.Unlock()
	gw.notifySubAgentChange(parent.Key)
	if len(other.Send) != 0 {
		t.Fatal("session info went to a connection that does not have the session open")
	}
}

func TestStopOneSubAgent(t *testing.T) {
	gw, store, _ := newTestGatewayWithRouter(t)
	parent, err := store.GetOrCreateSession("user1", "ws_test")
	if err != nil {
		t.Fatal(err)
	}
	runner := gw.turns()
	canceled := map[string]bool{}
	register := func(key, parentKey, label string) {
		runner.RegisterSubAgent(SubAgentInfo{SessionKey: key, ParentSessionKey: parentKey, Label: label, StartedAt: time.Now()},
			func() { canceled[key] = true })
	}
	register("sub_a", parent.Key, "survey")
	register("sub_b", parent.Key, "compare")
	register("sub_a_child", "sub_a", "dig")
	register("sub_other", "someone-else", "theirs")

	// By label: the sub-agent and the one below it, nothing else.
	resp, ok := stopSubAgentResponse(runner, parent.Key, "survey")
	if !ok || !canceled["sub_a"] || !canceled["sub_a_child"] || canceled["sub_b"] || canceled["sub_other"] {
		t.Fatalf("stop by label: %q ok=%v canceled=%v", resp, ok, canceled)
	}
	// By session key.
	if _, ok := stopSubAgentResponse(runner, parent.Key, "sub_b"); !ok || !canceled["sub_b"] {
		t.Fatalf("stop by key: canceled=%v", canceled)
	}
	// Another conversation's sub-agent is out of reach, by key or label.
	for _, target := range []string{"sub_other", "theirs", "nothing"} {
		if resp, ok := stopSubAgentResponse(runner, parent.Key, target); ok || canceled["sub_other"] {
			t.Fatalf("stop %q: %q ok=%v", target, resp, ok)
		}
	}
	// Twice is an error that says so, not a second cancel.
	if info, _ := runner.SubAgent("sub_b"); info.Status != SubAgentRunning {
		if resp, ok := stopSubAgentResponse(runner, parent.Key, "sub_b"); ok {
			t.Fatalf("stopping a stopped sub-agent succeeded: %q", resp)
		}
	}

	if stopTarget("/stop") != "" || stopTarget("/stop  survey ") != "survey" {
		t.Fatal("stopTarget")
	}

	// Over the WebSocket: "/stop <label>" answers and does not stop the tree.
	register("sub_c", parent.Key, "third")
	client := newTestWSClient("rich")
	gw.handleWebSocketCommandFromChat(context.Background(), client, "ws_test", "user1", parent.Key, "/stop third")
	msg := drainClientMessage(t, client)
	if msg["command"] != "/stop" || !canceled["sub_c"] {
		t.Fatalf("ws /stop third: %v canceled=%v", msg, canceled)
	}
}

func TestSessionHistoryDoesNotMoveTheClient(t *testing.T) {
	gw, store, _ := newTestGatewayWithRouter(t)
	mine, _ := store.GetOrCreateSession("user1", "ws_test")
	sub, _ := store.GetOrCreateSession("user1", "subagent_x")
	if _, err := store.AddMessage(sub.Key, "user", "Survey the alpha logs", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddMessage(sub.Key, "assistant", "Three things stand out.", nil); err != nil {
		t.Fatal(err)
	}

	client := newTestWSClient("rich")
	client.SetSessionKey(mine.Key)
	gw.handleWebSocketSessionSwitch(client, &protocol.SessionSwitch{Action: "history", SessionKey: sub.Key, RequestID: "sub-1"})
	msg := nextOfType(t, client, string(protocol.TypeSessionSwitch))
	history, _ := msg["history"].([]interface{})
	if msg["action"] != "history" || msg["request_id"] != "sub-1" || msg["session_key"] != sub.Key || len(history) != 2 {
		t.Fatalf("history answer = %v", msg)
	}
	if first := history[0].(map[string]interface{}); first["role"] != "user" || first["content"] != "Survey the alpha logs" {
		t.Fatalf("first message = %v", first)
	}
	if client.SessionKey() != mine.Key {
		t.Fatalf("reading history moved the client to %q", client.SessionKey())
	}

	// A token that does not own the session cannot read it.
	other := newTestWSClient("other")
	other.Owner = false
	other.UserID = "someone-else"
	gw.handleWebSocketSessionSwitch(other, &protocol.SessionSwitch{Action: "history", SessionKey: sub.Key})
	if msg := drainClientMessage(t, other); msg["type"] != string(protocol.TypeErrorResponse) || msg["code"] != "forbidden" {
		t.Fatalf("history for another user's session = %v", msg)
	}
}
