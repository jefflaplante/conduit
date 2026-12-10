package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/threads"
)

// Review fixes for PR #67: ordering through the real read loop (H1), frame
// sizes (H2), Main on upgrade (M2), the hello race (M3), and the low items.

// dialThreadClient serves one owner connection (token name user) through
// the real read and write loops, declared threads.v1, and returns the
// client end.
func dialThreadClient(t *testing.T, gw *Gateway, user string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	gw.ws.Start(ctx)
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		c := &Client{ID: "real-" + user, Role: user, UserID: user, Owner: true, principal: principal.Owner,
			Conn: conn, Send: make(chan []byte, 512), CloseFrame: make(chan []byte, 1)}
		registerClient(gw, c)
		gw.ws.WSConnCount.Add(1)
		gw.handleThreadsHello(c, true)
		if !gw.ws.Track(2) {
			_ = conn.Close()
			return
		}
		go func() { defer gw.ws.Untrack(); gw.handleClientWrite(c) }()
		go func() { defer gw.ws.Untrack(); gw.handleClientRead(ctx, c) }()
	}))
	t.Cleanup(srv.Close)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// H1: thread_update frames of one connection apply in arrival order, even
// when they are sent back to back.
func TestThreads_UpdatesApplyInArrivalOrderThroughReadLoop(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	conn := dialThreadClient(t, gw, "aegis-mac")
	var frames []map[string]interface{}
	send := func(rid, action string, spec *protocol.ThreadSpec, order []string) {
		f := map[string]interface{}{"type": "thread_update", "request_id": rid, "action": action}
		if spec != nil {
			f["thread"] = spec
		}
		if order != nil {
			f["order"] = order
		}
		if err := conn.WriteJSON(f); err != nil {
			t.Fatal(err)
		}
	}
	var rids []string
	n := 0
	next := func() string { n++; r := fmt.Sprintf("r%02d", n); rids = append(rids, r); return r }
	for i := 1; i <= 5; i++ {
		send(next(), "create", &protocol.ThreadSpec{ID: fmt.Sprintf("t-%d", i), Title: "new"}, nil)
	}
	for i := 1; i <= 5; i++ {
		send(next(), "rename", &protocol.ThreadSpec{ID: "t-1", Title: fmt.Sprintf("R%d", i)}, nil)
	}
	send(next(), "archive", &protocol.ThreadSpec{ID: "t-2"}, nil)
	send(next(), "unarchive", &protocol.ThreadSpec{ID: "t-2"}, nil)
	send(next(), "archive", &protocol.ThreadSpec{ID: "t-3"}, nil)
	send(next(), "keep", &protocol.ThreadSpec{ID: "t-3"}, nil)
	send(next(), "reorder", nil, []string{"t-5", "t-4"})
	for i := 1; i <= 5; i++ {
		send(next(), "rename", &protocol.ThreadSpec{ID: "t-4", Title: fmt.Sprintf("S%d", i)}, nil)
	}
	if len(rids) != 20 {
		t.Fatalf("%d ops", len(rids))
	}
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	var acks []string
	for len(acks) < len(rids) {
		var m map[string]interface{}
		if err := conn.ReadJSON(&m); err != nil {
			t.Fatalf("read after %d acks: %v", len(acks), err)
		}
		frames = append(frames, m)
		if m["type"] == string(protocol.TypeThreadAck) || m["type"] == string(protocol.TypeErrorResponse) {
			if m["type"] == string(protocol.TypeErrorResponse) {
				t.Fatalf("op refused: %v", m)
			}
			acks = append(acks, m["request_id"].(string))
		}
	}
	if strings.Join(acks, ",") != strings.Join(rids, ",") {
		t.Fatalf("acks out of order:\n%v\n%v", acks, rids)
	}
	ctx := context.Background()
	st := gw.threadSvc().store
	open, _, _ := st.Open(ctx, principal.OwnerID)
	var order []string
	for _, th := range open {
		order = append(order, th.ID)
	}
	if strings.Join(order, ",") != "main,t-5,t-4,t-1,t-2" {
		t.Fatalf("final order = %v", order)
	}
	t1, _ := st.Get(ctx, principal.OwnerID, "t-1")
	t4, _ := st.Get(ctx, principal.OwnerID, "t-4")
	t3, _ := st.Get(ctx, principal.OwnerID, "t-3")
	if t1.Title != "R5" || t4.Title != "S5" || !t3.Archived() || !t3.Keep {
		t.Fatalf("final state: t-1 %q, t-4 %q, t-3 archived=%v keep=%v", t1.Title, t4.Title, t3.Archived(), t3.Keep)
	}
	// Revisions on the ops this connection saw only ever increase by one.
	var last float64
	for _, m := range frames {
		if m["type"] != string(protocol.TypeThreadOp) || m["op"] == protocol.ThreadOpBusy {
			continue
		}
		rev := m["rev"].(float64)
		if last != 0 && rev != last+1 {
			t.Fatalf("rev %v after %v", rev, last)
		}
		last = rev
	}
}

// H2: nothing over 2 MiB is ever written for a thread frame.
func TestThreads_FrameHardLimit(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	c := newTestWSClient("c")
	huge := &protocol.ThreadHistory{BaseMessage: threadBase(protocol.TypeThreadHistory), RequestID: "h",
		Messages: []protocol.ThreadMessage{{ID: "m", Content: strings.Repeat("x", threads.MaxFrameBytes)}}}
	gw.sendThreadFrame(c, huge, "h")
	got := drainAll(t, c)
	if len(got) != 1 || got[0]["type"] != string(protocol.TypeErrorResponse) || got[0]["request_id"] != "h" {
		t.Fatalf("frames = %v", got)
	}
}

// H2: pages of HTML-, quote- and multi-byte-heavy text stay inside the
// encoded budget, HTML is not escaped, and a huge message reads in ranges.
func TestThreads_HistoryEncodedBudget(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	c := threadClient(t, gw, "a", "aegis-mac")
	update(gw, c, "c", "create", &protocol.ThreadSpec{ID: "t-big", Title: "B"})
	drainAll(t, c)
	th, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-big")
	for _, body := range []string{
		strings.Repeat(`<div class="x">&amp;</div>`, 20000),
		strings.Repeat(`"quoted" \ `, 30000),
		strings.Repeat("日本語のテキスト🎉", 20000),
		strings.Repeat("\x01\x02", 50000),
	} {
		if _, err := store.AddMessage(th.SessionKey, "assistant", body, nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, budget := range []int{64 << 10, threads.MaxPageBytes} {
		gw.handleThreadHistory(c, &protocol.ThreadHistoryRequest{RequestID: "h", ThreadID: "t-big", MaxBytes: budget})
		raw := <-c.Send
		if len(raw) > budget {
			t.Fatalf("page of %d bytes over max_bytes %d", len(raw), budget)
		}
		if !strings.Contains(string(raw), `"thread_history"`) {
			t.Fatalf("not a history frame: %.200s", raw)
		}
		if budget == threads.MaxPageBytes && !strings.Contains(string(raw), "<div") {
			t.Fatalf("HTML escaped in a thread frame: %.300s", raw)
		}
	}
	// Ranged fetch of the first message.
	var first string
	gw.handleThreadHistory(c, &protocol.ThreadHistoryRequest{RequestID: "h", ThreadID: "t-big", Limit: 100, MaxBytes: threads.MaxPageBytes})
	for _, m := range thFrames(t, c, string(protocol.TypeThreadHistory)) {
		first = m["messages"].([]interface{})[0].(map[string]interface{})["id"].(string)
	}
	var whole strings.Builder
	for off := 0; ; {
		gw.handleThreadMessageGet(c, &protocol.ThreadMessageGet{RequestID: "g", ThreadID: "t-big", MessageID: first, Offset: off})
		raw := <-c.Send
		if len(raw) > threads.MaxGetBytes {
			t.Fatalf("message_get frame of %d bytes", len(raw))
		}
		var f protocol.ThreadMessageGet
		if err := json.Unmarshal(raw, &f); err != nil || f.Message == nil {
			t.Fatalf("message_get: %v %.200s", err, raw)
		}
		whole.WriteString(f.Message.Content)
		off = f.Message.Offset + len(f.Message.Content)
		if !f.Message.Truncated {
			break
		}
	}
	if whole.String() != strings.Repeat(`<div class="x">&amp;</div>`, 20000) {
		t.Fatalf("ranges joined to %d bytes", whole.Len())
	}
}

// M2: two tokens with different names, each with an existing home session
// with messages, connect in either order: the same Main (most recent
// activity), the other home is a thread, nothing duplicated, stable across
// reconnects.
func TestThreads_MainOnUpgradeIsDeterministic(t *testing.T) {
	for _, first := range []string{"aegis-mac", "aegis-ios"} {
		t.Run("first="+first, func(t *testing.T) {
			gw, store := newTestGatewayWithSessions(t)
			homes := map[string]string{}
			for _, user := range []string{"aegis-mac", "aegis-ios"} { // ios is the most recent
				s, _ := store.GetOrCreateSession(user, wsChatChannel(user))
				if _, err := store.StampSessionPrincipal(s.Key, principal.OwnerID); err != nil {
					t.Fatal(err)
				}
				if _, err := store.AddMessage(s.Key, "user", "old conversation of "+user, nil); err != nil {
					t.Fatal(err)
				}
				homes[user] = s.Key
				time.Sleep(5 * time.Millisecond)
			}
			second := map[string]string{"aegis-mac": "aegis-ios", "aegis-ios": "aegis-mac"}[first]
			threadClient(t, gw, "one", first)
			threadClient(t, gw, "two", second)
			threadClient(t, gw, "three", first) // a reconnect
			st := gw.threadSvc().store
			main, _ := st.Get(context.Background(), principal.OwnerID, threads.MainID)
			if main.SessionKey != homes["aegis-ios"] {
				t.Fatalf("Main = %s, want the most recent home %s", main.SessionKey, homes["aegis-ios"])
			}
			macThread, err := st.BySession(context.Background(), homes["aegis-mac"])
			if err != nil || macThread.Title != "Main (aegis-mac)" || macThread.TitleAuto || macThread.Archived() {
				t.Fatalf("old mac Main: %+v %v", macThread, err)
			}
			all, _ := st.All(context.Background(), principal.OwnerID)
			if len(all) != 2 {
				t.Fatalf("%d threads, want Main and one former home", len(all))
			}
			// The mac's local "main" adopted: mapped, not refused.
			c := threadClient(t, gw, "four", "aegis-mac")
			drainAll(t, c)
			gw.handleThreadUpdate(c, &protocol.ThreadUpdate{RequestID: "ad", Action: "adopt",
				Threads: []protocol.ThreadSpec{{ID: "main", SessionKey: homes["aegis-mac"]}, {ID: "main", SessionKey: homes["aegis-ios"]}}})
			ack := thFrames(t, c, string(protocol.TypeThreadAck))
			adopted, _ := ack[0]["adopted"].([]interface{})
			if len(adopted) != 2 || adopted[0].(map[string]interface{})["id"] != macThread.ID || adopted[1].(map[string]interface{})["id"] != "main" {
				t.Fatalf("adopt of local mains = %v", ack)
			}
		})
	}
}

// M3: no thread op or busy frame reaches a connection before its first
// snapshot, however busy the list is while it says hello.
func TestThreads_SnapshotIsFirstThreadFrame(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	a := threadClient(t, gw, "a", "aegis-mac")
	update(gw, a, "c", "create", &protocol.ThreadSpec{ID: "t-hot", Title: "H"})
	th, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-hot")
	// a keeps sending renames but no longer receives ops.
	gw.ws.ClientMu.Lock()
	delete(gw.ws.Clients, a.ID)
	gw.ws.ClientMu.Unlock()
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				gw.threadBusyChanged(th.SessionKey)
				time.Sleep(200 * time.Microsecond)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
				update(gw, a, "r", "rename", &protocol.ThreadSpec{ID: "t-hot", Title: fmt.Sprintf("H%d", i)})
				for len(a.Send) > 0 {
					<-a.Send
				}
			}
		}
	}()
	for i := 0; i < 20; i++ {
		c := newTestWSClient(fmt.Sprintf("b%d", i))
		c.UserID = "aegis-ios"
		c.Send = make(chan []byte, 4096)
		registerClient(gw, c)
		gw.handleThreadsHello(c, true)
		var m map[string]interface{}
		_ = json.Unmarshal(<-c.Send, &m)
		gw.ws.ClientMu.Lock()
		delete(gw.ws.Clients, c.ID)
		gw.ws.ClientMu.Unlock()
		if m["op"] != protocol.ThreadOpSnapshot {
			close(stop)
			wg.Wait()
			t.Fatalf("first frame = %v", m)
		}
	}
	close(stop)
	wg.Wait()
}

// M4: an older client's chat into an archived thread reopens it on every
// device instead of writing to it unseen; a threads.v1 client is refused.
func TestThreads_OldClientChatReopensArchivedThread(t *testing.T) {
	gw, _, _ := newTurnTestGateway(t)
	app := threadClient(t, gw, "app", "aegis-ios")
	update(gw, app, "c", "create", &protocol.ThreadSpec{ID: "t-arch", Title: "A"})
	update(gw, app, "a", "archive", &protocol.ThreadSpec{ID: "t-arch"})
	drainAll(t, app)
	th, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-arch")
	old := newTestWSClient("old")
	old.UserID = "aegis-ios"
	old.Send = make(chan []byte, 256)
	gw.handleWebSocketChat(context.Background(), old, &protocol.ChatMessage{SessionKey: th.SessionKey, Text: "hello", RequestID: "r1"})
	now, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-arch")
	if now.Archived() {
		t.Fatal("an old client wrote into an archived thread")
	}
	ops := thFrames(t, app, string(protocol.TypeThreadOp))
	reopened := false
	for _, op := range ops {
		if op["op"] == protocol.ThreadOpPut && op["thread"].(map[string]interface{})["id"] == "t-arch" {
			reopened = true
		}
	}
	if !reopened {
		t.Fatalf("devices not told: %v", ops)
	}
}

func TestThreads_LowItems(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	a := threadClient(t, gw, "a", "aegis-mac")
	b := threadClient(t, gw, "b", "aegis-ios")
	update(gw, a, "c", "create", &protocol.ThreadSpec{ID: "t-l", Title: "L"})
	update(gw, a, "x", "archive", &protocol.ThreadSpec{ID: "t-l"})
	drainAll(t, a)
	drainAll(t, b)
	// Create of an archived id: an explicit error, never a silent success.
	update(gw, a, "again", "create", &protocol.ThreadSpec{ID: "t-l", Title: "L"})
	if e := thFrames(t, a, string(protocol.TypeErrorResponse)); len(e) != 1 || e[0]["code"] != "archived" {
		t.Fatalf("create of an archived id = %v", e)
	}
	// Grace is stored normalized.
	update(gw, a, "c2", "create", &protocol.ThreadSpec{ID: "t-g", Title: "G"})
	update(gw, a, "p", "policy", &protocol.ThreadSpec{ID: "t-g", StopOnDisconnect: boolp(true)})
	g, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-g")
	if g.GraceSeconds != threads.DefaultGraceSeconds {
		t.Fatalf("grace = %d", g.GraceSeconds)
	}
	drainAll(t, a)
	drainAll(t, b)
	// An unchanged setting is answered, not pushed.
	days := 30
	gw.handleThreadSettings(a, &protocol.ThreadSettingsRequest{RequestID: "s1", RetentionDays: &days})
	drainAll(t, a)
	drainAll(t, b)
	gw.handleThreadSettings(a, &protocol.ThreadSettingsRequest{RequestID: "s2", RetentionDays: &days})
	if got := thFrames(t, a, string(protocol.TypeThreadSettings)); len(got) != 1 || got[0]["request_id"] != "s2" {
		t.Fatalf("unchanged set answer = %v", got)
	}
	if got := thFrames(t, b, ""); len(got) != 0 {
		t.Fatalf("unchanged set pushed: %v", got)
	}
	// An empty principal list still has rev and threads (Main is always
	// there, so the snapshot carries at least it).
	gw.handleThreadSync(a, &protocol.ThreadSync{})
	raw := thFrames(t, a, string(protocol.TypeThreadOp))
	if _, ok := raw[0]["rev"]; !ok || raw[0]["threads"] == nil {
		t.Fatalf("snapshot = %v", raw[0])
	}
}
