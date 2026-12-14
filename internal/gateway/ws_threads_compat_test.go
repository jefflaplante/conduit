package gateway

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/threads"
	"conduit/internal/tui"
)

// Old clients are byte-identical: a connection that never declared
// threads.v1 gets exactly the frames it got before thread sync existed,
// whether or not other devices of the same principal use threads.

var volatileFields = regexp.MustCompile(`"(id|timestamp|created_at|last_message|message_id|user_message_id|trace_id)":"[^"]*"`)

// frameTime is t_ms on a stream frame: the gateway's clock, never the same
// twice.
var frameTime = regexp.MustCompile(`"t_ms":\d+`)

// normalizeFrame replaces values that differ between runs (ids, times,
// session keys) and keeps everything else, field order included.
func normalizeFrame(raw string, keys []string) string {
	raw = volatileFields.ReplaceAllString(raw, `"$1":"X"`)
	raw = frameTime.ReplaceAllString(raw, `"t_ms":"X"`)
	for i, k := range keys {
		raw = strings.ReplaceAll(raw, k, "KEY"+string(rune('A'+i)))
	}
	return raw
}

func rawFrames(c *Client) []string {
	var out []string
	for {
		select {
		case b := <-c.Send:
			out = append(out, string(b))
		default:
			return out
		}
	}
}

// legacyScript runs a plain owner client through every session_switch
// action, session_info and a slash command, and returns its frames
// normalized. withThreads adds a threads.v1 device of the same principal
// that changes its list in between.
func legacyScript(t *testing.T, withThreads bool) []string {
	t.Helper()
	gw, store, _ := newTestGatewayWithRouter(t)
	sess, err := store.GetOrCreateSession("u1", "tui_u1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddMessage(sess.Key, "user", "hello", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddMessage(sess.Key, "assistant", "hi there", nil); err != nil {
		t.Fatal(err)
	}
	var app *Client
	if withThreads {
		app = threadClient(t, gw, "app", "aegis-ios")
		update(gw, app, "c1", "create", &protocol.ThreadSpec{ID: "t-a", Title: "A"})
	}
	plain := newTestWSClient("plain")
	plain.UserID = "u1"
	plain.Send = make(chan []byte, 256)
	registerClient(gw, plain)

	gw.handleClientHello(plain, &protocol.ClientHello{Client: "old-app", Capabilities: []string{protocol.CapabilitySessionInfoV1}, SessionKey: sess.Key})
	gw.handleWebSocketSessionSwitch(plain, &protocol.SessionSwitch{Action: "switch", SessionKey: sess.Key})
	gw.handleWebSocketSessionSwitch(plain, &protocol.SessionSwitch{Action: "history", SessionKey: sess.Key, RequestID: "h1"})
	gw.handleWebSocketSessionSwitch(plain, &protocol.SessionSwitch{Action: "watch", SessionKey: sess.Key, RequestID: "w1"})
	on := true
	gw.handleWebSocketSessionSwitch(plain, &protocol.SessionSwitch{Action: "policy", SessionKey: sess.Key, StopOnDisconnect: &on, GraceSeconds: 30})
	if withThreads {
		update(gw, app, "c2", "create", &protocol.ThreadSpec{ID: "t-b", Title: "B"})
		update(gw, app, "r1", "archive", &protocol.ThreadSpec{ID: "t-a"})
		gw.threadBusyChanged(sess.Key)
	}
	gw.handleWebSocketSessionSwitch(plain, &protocol.SessionSwitch{Action: "list"})
	gw.handleWebSocketChat(context.Background(), plain, &protocol.ChatMessage{SessionKey: sess.Key, Text: "/context"})
	gw.handleWebSocketSessionSwitch(plain, &protocol.SessionSwitch{Action: "create", RequestID: "new"})

	frames := rawFrames(plain)
	keys := sessionKeysIn(frames)
	out := make([]string, 0, len(frames))
	for _, f := range frames {
		out = append(out, normalizeFrame(f, keys))
	}
	return out
}

// sessionKeysIn lists the session keys the frames mention, in order of
// first mention, so both runs number them alike.
func sessionKeysIn(frames []string) []string {
	re := regexp.MustCompile(`"(?:session_key|key)":"([^"]+)"`)
	var keys []string
	seen := map[string]bool{}
	for _, f := range frames {
		for _, m := range re.FindAllStringSubmatch(f, -1) {
			if !seen[m[1]] {
				seen[m[1]] = true
				keys = append(keys, m[1])
			}
		}
	}
	return keys
}

func TestThreads_OldClientFramesUnchanged(t *testing.T) {
	without := legacyScript(t, false)
	with := legacyScript(t, true)
	if len(without) != len(with) {
		t.Fatalf("frame count differs: %d without threads, %d with\nwithout: %v\nwith: %v", len(without), len(with), without, with)
	}
	for i := range without {
		if without[i] != with[i] {
			t.Errorf("frame %d differs:\nwithout: %s\nwith:    %s", i, without[i], with[i])
		}
		if strings.Contains(with[i], `"type":"thread_`) {
			t.Errorf("an old client got a thread frame: %s", with[i])
		}
	}
}

// The history answer's exact bytes, pinned.
func TestThreads_OldClientHistoryGolden(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	threadClient(t, gw, "app", "u1") // threads in use on this gateway
	sess, _ := store.GetOrCreateSession("u1", "tui_u1")
	_, _ = store.AddMessage(sess.Key, "user", "hello", nil)
	_, _ = store.AddMessage(sess.Key, "assistant", "hi there", nil)
	plain := newTestWSClient("plain")
	plain.UserID = "u1"
	gw.handleWebSocketSessionSwitch(plain, &protocol.SessionSwitch{Action: "history", SessionKey: sess.Key, RequestID: "h1"})
	got := normalizeFrame(rawFrames(plain)[0], []string{sess.Key})
	want := `{"type":"session_switch","id":"X","timestamp":"X","session_key":"KEYA","action":"history","request_id":"h1",` +
		`"created_at":"X","history":[{"role":"user","content":"hello","timestamp":"X"},{"role":"assistant","content":"hi there","timestamp":"X"}]}`
	if got != want {
		t.Fatalf("history frame:\n got %s\nwant %s", got, want)
	}
}

// turnScriptResult is what an older client and the TUI observe in a real
// model turn.
type turnScriptResult struct {
	frames  []string
	display string
	stopped bool
	tui     []string
}

// turnScript runs a real model turn (test provider) from a plain owner
// client in the TUI's home chat, a stop-on-disconnect with the plain client
// gone, and a TUI DirectClient turn in the same chat. withThreads connects
// a threads.v1 device of the same principal first, whose Main becomes that
// chat.
func turnScript(t *testing.T, withThreads bool) turnScriptResult {
	t.Helper()
	old := disconnectGraceUnit
	disconnectGraceUnit = 5 * time.Millisecond
	t.Cleanup(func() { disconnectGraceUnit = old })
	gw, store, _ := newTurnTestGateway(t)
	sess, _ := store.GetOrCreateSession("u1", "tui_u1")
	_, _ = store.StampSessionPrincipal(sess.Key, principal.OwnerID)
	_, _ = store.AddMessage(sess.Key, "user", "earlier", nil)
	if withThreads {
		app := threadClient(t, gw, "app", "aegis-ios")
		main, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, threads.MainID)
		if main.SessionKey != sess.Key || !app.ThreadsCapable() {
			t.Fatalf("Main = %s, want the chat with history", main.SessionKey)
		}
	}
	plain := newTestWSClient("plain")
	plain.UserID = "u1"
	plain.Send = make(chan []byte, 512)
	plain.setSessionInfoCapable(true)
	plain.setSurfaceCapable(true)
	registerClient(gw, plain)
	plain.SetSessionKey(sess.Key)

	var res turnScriptResult
	gw.handleWebSocketChat(context.Background(), plain, &protocol.ChatMessage{SessionKey: sess.Key, Text: "hello", RequestID: "r1"})
	res.display = gw.displayPromptFor(sess)
	on := true
	gw.handleWebSocketSessionSwitch(plain, &protocol.SessionSwitch{Action: "policy", SessionKey: sess.Key, StopOnDisconnect: &on, GraceSeconds: 1})
	for _, f := range rawFrames(plain) {
		res.frames = append(res.frames, normalizeFrame(f, []string{sess.Key}))
	}

	var stopped atomic.Bool
	gw.turns().RegisterSubAgent(SubAgentInfo{SessionKey: "sub_x", ParentSessionKey: sess.Key, StartedAt: time.Now()},
		func() { stopped.Store(true) })
	gw.ws.ClientMu.Lock()
	delete(gw.ws.Clients, plain.ID)
	gw.ws.ClientMu.Unlock()
	gw.armDisconnectStops(plain)
	deadline := time.Now().Add(2 * time.Second)
	for !stopped.Load() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	res.stopped = stopped.Load()

	tc := NewDirectClient(DirectClientConfig{ParentCtx: context.Background(), UserID: "u1", Sessions: store, AI: gw.ai, Turns: gw.turns()})
	defer tc.Close()
	if err := tc.SendChatWithID(sess.Key, "from the terminal", "t1"); err != nil {
		t.Fatal(err)
	}
	timeout := time.After(10 * time.Second)
	for done := false; !done; {
		select {
		case m := <-tc.inbox:
			line := fmt.Sprintf("%T", m)
			if end, ok := m.(tui.StreamEndMsg); ok {
				line += " " + end.Content
				done = true
			}
			res.tui = append(res.tui, line)
		case <-timeout:
			t.Fatal("no StreamEnd for the TUI turn")
		}
	}
	return res
}

// M1: with a threads.v1 device of the same principal connected, a real
// turn's frames for an older client, the Display note, stop-on-disconnect
// and a TUI turn in the Main chat are all unchanged.
func TestThreads_OldClientRealTurnUnchanged(t *testing.T) {
	without := turnScript(t, false)
	with := turnScript(t, true)
	if strings.Join(without.frames, "\n") != strings.Join(with.frames, "\n") {
		t.Errorf("WS frames differ:\nwithout:\n%s\nwith:\n%s", strings.Join(without.frames, "\n"), strings.Join(with.frames, "\n"))
	}
	if !strings.Contains(strings.Join(with.frames, "\n"), `"type":"stream_end"`) {
		t.Errorf("no stream_end in %v", with.frames)
	}
	if without.display != with.display {
		t.Errorf("Display note differs:\n%q\n%q", without.display, with.display)
	}
	if without.stopped != with.stopped || !with.stopped {
		t.Errorf("stop-on-disconnect: without=%v with=%v", without.stopped, with.stopped)
	}
	if strings.Join(without.tui, "|") != strings.Join(with.tui, "|") {
		t.Errorf("TUI messages differ:\n%v\n%v", without.tui, with.tui)
	}
}
