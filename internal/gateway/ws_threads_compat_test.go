package gateway

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"conduit/internal/protocol"
)

// Old clients are byte-identical: a connection that never declared
// threads.v1 gets exactly the frames it got before thread sync existed,
// whether or not other devices of the same principal use threads.

var volatileFields = regexp.MustCompile(`"(id|timestamp|created_at|last_message)":"[^"]*"`)

// normalizeFrame replaces values that differ between runs (ids, times,
// session keys) and keeps everything else, field order included.
func normalizeFrame(raw string, keys []string) string {
	raw = volatileFields.ReplaceAllString(raw, `"$1":"X"`)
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
