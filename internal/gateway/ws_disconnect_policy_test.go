package gateway

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"conduit/internal/protocol"
)

func TestStopOnDisconnectIsOptInAndWaitsOutTheGrace(t *testing.T) {
	old := disconnectGraceUnit
	disconnectGraceUnit = 20 * time.Millisecond
	t.Cleanup(func() { disconnectGraceUnit = old })

	gw, store, _ := newTestGatewayWithRouter(t)
	plain, _ := store.GetOrCreateSession("user1", "tui_user1_plain")
	guarded, _ := store.GetOrCreateSession("user1", "tui_user1_guarded")
	kept, _ := store.GetOrCreateSession("user1", "tui_user1_kept")

	var plainStopped, guardedStopped, keptStopped atomic.Bool
	runner := gw.turns()
	register := func(key, parent string, flag *atomic.Bool) {
		runner.RegisterSubAgent(SubAgentInfo{SessionKey: key, ParentSessionKey: parent, StartedAt: time.Now()},
			func() { flag.Store(true) })
	}
	register("sub_plain", plain.Key, &plainStopped)
	register("sub_guarded", guarded.Key, &guardedStopped)
	register("sub_kept", kept.Key, &keptStopped)

	// The client asks for the policy on two of its three sessions.
	client := newTestWSClient("rich")
	client.setSessionInfoCapable(true)
	for _, s := range []string{plain.Key, guarded.Key, kept.Key} {
		client.SetSessionKey(s)
	}
	on := true
	for _, key := range []string{guarded.Key, kept.Key} {
		gw.handleWebSocketSessionSwitch(client, &protocol.SessionSwitch{
			Action: "policy", SessionKey: key, StopOnDisconnect: &on, GraceSeconds: 2,
		})
		info := nextOfType(t, client, string(protocol.TypeSessionInfo))
		if info["stop_on_disconnect"] != true || info["disconnect_grace_seconds"] != float64(2) {
			t.Fatalf("policy not reported: %v", info)
		}
	}

	// Another connection still has the "kept" session open.
	other := newTestWSClient("other")
	other.SetSessionKey(kept.Key)
	gw.ws.ClientMu.Lock()
	gw.ws.Clients[other.ID] = other
	gw.ws.ClientMu.Unlock()

	// The client goes away. Nothing stops inside the grace period.
	gw.armDisconnectStops(client)
	time.Sleep(10 * time.Millisecond)
	if guardedStopped.Load() {
		t.Fatal("stopped before the grace period ran out")
	}

	deadline := time.Now().Add(2 * time.Second)
	for !guardedStopped.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !guardedStopped.Load() {
		t.Fatal("the guarded session's work was not stopped")
	}
	if plainStopped.Load() {
		t.Fatal("a session without the policy was stopped")
	}
	if keptStopped.Load() {
		t.Fatal("a session another connection has open was stopped")
	}

	// The client that comes back is told once.
	back := newTestWSClient("back")
	back.setSessionInfoCapable(true)
	gw.sendSessionInfo(back, guarded.Key)
	if info := nextOfType(t, back, string(protocol.TypeSessionInfo)); info["disconnect_stopped_at"] == nil {
		t.Fatalf("the stop was not reported: %v", info)
	}
	gw.sendSessionInfo(back, guarded.Key)
	if info := nextOfType(t, back, string(protocol.TypeSessionInfo)); info["disconnect_stopped_at"] != nil {
		t.Fatalf("the stop was reported twice: %v", info)
	}
}

func TestReconnectInsideTheGraceKeepsTheWork(t *testing.T) {
	old := disconnectGraceUnit
	disconnectGraceUnit = 20 * time.Millisecond
	t.Cleanup(func() { disconnectGraceUnit = old })

	gw, store, _ := newTestGatewayWithRouter(t)
	session, _ := store.GetOrCreateSession("user1", "tui_user1_guarded")
	var stopped atomic.Bool
	gw.turns().RegisterSubAgent(SubAgentInfo{SessionKey: "sub", ParentSessionKey: session.Key, StartedAt: time.Now()},
		func() { stopped.Store(true) })

	gw.ws.disconnect.set(session.Key, true, 2)
	gone := newTestWSClient("gone")
	gone.SetSessionKey(session.Key)
	gw.armDisconnectStops(gone)

	back := newTestWSClient("back")
	back.SetSessionKey(session.Key)
	gw.ws.ClientMu.Lock()
	gw.ws.Clients[back.ID] = back
	gw.ws.ClientMu.Unlock()

	time.Sleep(120 * time.Millisecond)
	if stopped.Load() {
		t.Fatal("work was stopped although a connection came back for the session")
	}

	// Turning the policy off cancels a pending stop.
	gw.ws.disconnect.set(session.Key, false, 0)
	if _, on, _ := gw.ws.disconnect.report(session.Key); on {
		t.Fatal("policy still on")
	}
}

// The connection that started a turn is gone when it ends. Another
// connection that has the session open (the same app, reconnected) is told
// the turn is over, with busy false, so it can read the stored reply.
func TestTurnEndReachesAReconnectedClient(t *testing.T) {
	gw, store, _ := newTestGatewayWithRouter(t)
	sess, _ := store.GetOrCreateSession("user1", "ws_test")

	gone := newTestWSClient("gone")
	back := newTestWSClient("back")
	back.setSessionInfoCapable(true)
	back.SetSessionKey(sess.Key)
	stranger := newTestWSClient("stranger")
	stranger.setSessionInfoCapable(true)
	gw.ws.ClientMu.Lock()
	gw.ws.Clients[back.ID] = back
	gw.ws.Clients[stranger.ID] = stranger
	gw.ws.ClientMu.Unlock()

	sink := &wsTurnSink{g: gw, client: gone, sessionKey: sess.Key, requestID: "r1"}
	sink.Finish(context.Background(), &TurnResult{Content: "done", Raw: "done"})

	info := nextOfType(t, back, string(protocol.TypeSessionInfo))
	if info["session_key"] != sess.Key || info["busy"] != nil {
		t.Fatalf("session_info for the reconnected client = %v", info)
	}
	if len(stranger.Send) != 0 {
		t.Fatal("a connection without the session open was told")
	}

	// Reopening a session reports where it stands.
	gw.handleWebSocketSessionSwitch(back, &protocol.SessionSwitch{Action: "switch", SessionKey: sess.Key})
	if msg := nextOfType(t, back, string(protocol.TypeSessionInfo)); msg["session_key"] != sess.Key {
		t.Fatalf("no session_info after switch: %v", msg)
	}

	// "watch" opens a session on the connection without moving to it.
	other, _ := store.GetOrCreateSession("user1", "ws_other")
	gw.handleWebSocketSessionSwitch(back, &protocol.SessionSwitch{Action: "watch", SessionKey: other.Key, RequestID: "t1"})
	if msg := nextOfType(t, back, string(protocol.TypeSessionSwitch)); msg["action"] != "watched" || msg["request_id"] != "t1" {
		t.Fatalf("watch answer = %v", msg)
	}
	if msg := nextOfType(t, back, string(protocol.TypeSessionInfo)); msg["session_key"] != other.Key {
		t.Fatalf("no session_info after watch: %v", msg)
	}
	if !back.Watches(other.Key) || !back.Watches(sess.Key) || back.SessionKey() != sess.Key {
		t.Fatalf("watch moved the connection: active=%q", back.SessionKey())
	}
}

func TestStopOnDisconnectIsRefusedForOtherChannels(t *testing.T) {
	gw, store, _ := newTestGatewayWithRouter(t)
	chat, _ := store.GetOrCreateSession("user1", "telegram")
	client := newTestWSClient("rich")
	client.setSessionInfoCapable(true)
	on := true
	gw.handleWebSocketSessionSwitch(client, &protocol.SessionSwitch{Action: "policy", SessionKey: chat.Key, StopOnDisconnect: &on})
	if msg := drainClientMessage(t, client); msg["type"] != string(protocol.TypeErrorResponse) {
		t.Fatalf("policy on a Telegram session was not refused: %v", msg)
	}
	if _, set, _ := gw.ws.disconnect.report(chat.Key); set {
		t.Fatal("policy was recorded for a session of another channel")
	}
}

// A turn's frames follow the session: when the connection that started the
// turn has gone, a connection that has the session open gets them.
func TestTurnFramesReachTheConnectionThatCameBack(t *testing.T) {
	gw, store, _ := newTestGatewayWithRouter(t)
	sess, _ := store.GetOrCreateSession("user1", "tui_user1")

	gone := newTestWSClient("gone")
	gone.markDone()
	back := newTestWSClient("back")
	back.SetSessionKey(sess.Key)
	elsewhere := newTestWSClient("elsewhere")
	notMine := newTestWSClient("not-mine")
	notMine.Owner = false
	notMine.UserID = "someone-else"
	notMine.SetSessionKey(sess.Key)
	gw.ws.ClientMu.Lock()
	for _, c := range []*Client{back, elsewhere, notMine} {
		gw.ws.Clients[c.ID] = c
	}
	gw.ws.ClientMu.Unlock()

	sink := &wsTurnSink{g: gw, client: gone, sessionKey: sess.Key, requestID: "r1"}
	emit := sink.Begin(context.Background())
	emit("hello", false)
	if msg := nextOfType(t, back, string(protocol.TypeStreamStart)); msg["request_id"] != "r1" {
		t.Fatalf("stream_start = %v", msg)
	}
	if msg := nextOfType(t, back, string(protocol.TypeStreamDelta)); msg["delta"] != "hello" {
		t.Fatalf("stream_delta = %v", msg)
	}
	if len(gone.Send) != 0 || len(elsewhere.Send) != 0 || len(notMine.Send) != 0 {
		t.Fatalf("frames went elsewhere: gone=%d elsewhere=%d notMine=%d", len(gone.Send), len(elsewhere.Send), len(notMine.Send))
	}

	// While the starting connection lives, it alone gets the stream.
	alive := newTestWSClient("alive")
	(&wsTurnSink{g: gw, client: alive, sessionKey: sess.Key, requestID: "r2"}).Begin(context.Background())
	if len(alive.Send) != 1 || len(back.Send) != 0 {
		t.Fatalf("live stream: alive=%d back=%d", len(alive.Send), len(back.Send))
	}
}

// A client that stops reading loses streaming deltas quietly (stream_end
// carries the whole reply) and is disconnected by any other frame it has
// no room for.
func TestSlowClientIsDisconnectedNotLeftWithAHole(t *testing.T) {
	gw, _, _ := newTestGatewayWithRouter(t)
	client := newTestWSClient("slow")
	client.CloseFrame = make(chan []byte, 1)
	for len(client.Send) < cap(client.Send) {
		client.Send <- []byte("{}")
	}
	gw.sendToClient(client, &protocol.StreamDelta{Delta: "x"})
	if len(client.CloseFrame) != 0 {
		t.Fatal("a dropped delta closed the connection")
	}
	gw.sendToClient(client, &protocol.StreamEnd{Content: "done"})
	gw.sendToClient(client, &protocol.StreamEnd{Content: "again"})
	if len(client.CloseFrame) != 1 {
		t.Fatalf("the slow client was not closed (%d close frames)", len(client.CloseFrame))
	}
}
