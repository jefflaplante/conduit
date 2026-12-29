package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/threads"
	"conduit/internal/tools/types"
)

// Wire addendum A: gateway_info supports, archived chat refusal, the
// unavailable op, request_id/by on ops, full objects in acks and
// thread.busy on writes outside a turn.

// namedThreadClient is threadClient with a hello client name.
func namedThreadClient(t *testing.T, gw *Gateway, id, user, name string) *Client {
	t.Helper()
	c := newTestWSClient(id)
	c.UserID = user
	c.Send = make(chan []byte, 256)
	c.setClientName(name)
	registerClient(gw, c)
	gw.handleThreadsHello(c, true)
	return c
}

func TestThreadsWire_GatewayInfoSupports(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	enableTestMembers(t, gw, "m_ana")

	owner := newTestWSClient("o")
	member := newMemberWSClient("m", "m_ana")
	bot := newAutomationWSClient("bot")
	for _, tc := range []struct {
		name string
		c    *Client
		want bool
	}{{"owner", owner, true}, {"member", member, true}, {"automation", bot, false}} {
		info := gw.gatewayInfo(tc.c)
		got := len(info.Supports) == 4 && info.Supports[0] == protocol.CapabilityThreadsV1 && info.Supports[1] == protocol.CapabilityThreadMemosV1 &&
			info.Supports[2] == protocol.CapabilityThreadsLiveV1 && info.Supports[3] == protocol.CapabilityTurnWaitV1
		if got != tc.want || (!tc.want && info.Supports != nil) {
			t.Errorf("%s: supports = %v, want threads.v1 %v", tc.name, info.Supports, tc.want)
		}
		// supports and the hello agree.
		c := tc.c
		c.Send = make(chan []byte, 64)
		registerClient(gw, c)
		gw.handleThreadsHello(c, true)
		if c.ThreadsCapable() != tc.want {
			t.Errorf("%s: hello honoured = %v, supports said %v", tc.name, c.ThreadsCapable(), tc.want)
		}
	}

	// A member who may no longer act is not offered threads.
	gw2, _ := newTestGatewayWithSessions(t)
	if info := gw2.gatewayInfo(newMemberWSClient("x", "m_gone")); info.Supports != nil {
		t.Errorf("unknown member: supports = %v", info.Supports)
	}
	// Without a session store nothing is offered.
	bare := &Gateway{config: gw.config, logger: gw.logger}
	if info := bare.gatewayInfo(newTestWSClient("o2")); info.Supports != nil {
		t.Errorf("no session store: supports = %v", info.Supports)
	}
}

// The deliberate change to gateway_info: exactly one field at the end;
// every other byte is what the frame was before.
func TestThreadsWire_GatewayInfoGolden(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	info := gw.gatewayInfo(newTestWSClient("o"))
	with, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	info.Supports = nil
	without, _ := json.Marshal(info)
	const tail = `,"supports":["threads.v1","threads.memos.v1","threads.live.v1","turn.wait.v1"]}`
	if !strings.HasSuffix(string(with), tail) {
		t.Fatalf("gateway_info = %s", with)
	}
	if strings.TrimSuffix(string(with), tail)+"}" != string(without) {
		t.Fatalf("gateway_info changed beyond supports:\n%s\n%s", with, without)
	}
	if strings.Contains(string(without), "supports") {
		t.Fatalf("supports not omitted when empty: %s", without)
	}
	got := normalizeFrame(string(with), nil)
	if !strings.HasPrefix(got, `{"type":"gateway_info","id":"X","timestamp":"X","assistant_name":`) {
		t.Fatalf("gateway_info prefix = %s", got)
	}
}

func TestThreadsWire_ArchivedChatEchoesRequestAndThread(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	a := namedThreadClient(t, gw, "a", "aegis-mac", "aegis-macos")
	update(gw, a, "c", "create", &protocol.ThreadSpec{ID: "t-x", Title: "X"})
	update(gw, a, "r", "archive", &protocol.ThreadSpec{ID: "t-x"})
	drainAll(t, a)
	st, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-x")
	gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: st.SessionKey, Text: "hello", RequestID: "c9"})
	raw := rawFrames(a)
	if len(raw) != 1 {
		t.Fatalf("frames = %v", raw)
	}
	got := normalizeFrame(raw[0], []string{st.SessionKey})
	want := `{"type":"error_response","id":"X","timestamp":"X","session_key":"KEYA","code":"archived",` +
		`"message":"This thread is archived; unarchive it to continue","request_id":"c9","thread_id":"t-x"}`
	if got != want {
		t.Fatalf("archived refusal:\n got %s\nwant %s", got, want)
	}
}

func TestThreadsWire_SnapshotUnavailableThenRetry(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	t.Cleanup(func() { threadSnapshotFault = nil })

	// One failed build is retried inside the gateway: the client sees
	// only the good snapshot, with Main.
	calls := 0
	threadSnapshotFault = func(attempt int) error {
		calls++
		if attempt == 1 {
			return errors.New("injected")
		}
		return nil
	}
	a := namedThreadClient(t, gw, "a", "aegis-mac", "aegis-macos")
	ops := thFrames(t, a, string(protocol.TypeThreadOp))
	if calls != 2 || len(ops) != 1 || ops[0]["op"] != protocol.ThreadOpSnapshot || !a.ThreadsCapable() {
		t.Fatalf("after one failure: calls=%d ops=%v", calls, ops)
	}
	if ids := snapshotIDs(t, ops[0]); len(ids) == 0 || ids[0] != threads.MainID {
		t.Fatalf("snapshot without Main first: %v", ids)
	}

	// Every build fails: the unavailable op (no rev), the connection stays
	// unsynced and gets no other thread op.
	threadSnapshotFault = func(int) error { return errors.New("injected") }
	b := namedThreadClient(t, gw, "b", "aegis-ios", "aegis-ios")
	raw := rawFrames(b)
	if len(raw) != 1 {
		t.Fatalf("frames = %v", raw)
	}
	// No envelope id: ThreadOp's own id field (empty here) shadows it, as
	// for every thread_op.
	if got := normalizeFrame(raw[0], nil); got != `{"type":"thread_op","timestamp":"X","op":"unavailable","retry_after_ms":2000}` {
		t.Fatalf("unavailable op = %s", got)
	}
	if b.ThreadsCapable() || !b.threadsPermitted() {
		t.Fatalf("after unavailable: synced=%v permitted=%v", b.ThreadsCapable(), b.threadsPermitted())
	}
	threadSnapshotFault = nil
	update(gw, a, "c", "create", &protocol.ThreadSpec{ID: "t-y"})
	if n := len(b.Send); n != 0 {
		t.Fatalf("unsynced connection got %d frames", n)
	}

	// The client's retry gets a good snapshot with Main and syncs it.
	gw.handleThreadSync(b, &protocol.ThreadSync{})
	ops = thFrames(t, b, string(protocol.TypeThreadOp))
	if len(ops) != 1 || ops[0]["op"] != protocol.ThreadOpSnapshot || !b.ThreadsCapable() {
		t.Fatalf("retry = %v", ops)
	}
	if ids := snapshotIDs(t, ops[0]); len(ids) != 2 || ids[0] != threads.MainID || ids[1] != "t-y" {
		t.Fatalf("retry snapshot = %v", ids)
	}
}

func TestThreadsWire_OpsCarryRequestIDAndBy(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	mac := namedThreadClient(t, gw, "mac", "u1", "aegis-macos")
	phone := namedThreadClient(t, gw, "phone", "aegis-ios", "aegis-ios")
	drainAll(t, mac)
	drainAll(t, phone)

	update(gw, mac, "r1", "create", &protocol.ThreadSpec{ID: "t-a", Title: "A"})
	update(gw, mac, "r2", "create", &protocol.ThreadSpec{ID: "t-b", Title: "B"})
	gw.handleThreadUpdate(mac, &protocol.ThreadUpdate{RequestID: "r3", Action: "reorder", Order: []string{"t-b", "t-a"}})
	update(gw, mac, "r4", "archive", &protocol.ThreadSpec{ID: "t-a"})
	for _, c := range []*Client{mac, phone} {
		ops := thFrames(t, c, string(protocol.TypeThreadOp))
		want := []struct{ op, rid string }{{protocol.ThreadOpPut, "r1"}, {protocol.ThreadOpPut, "r2"}, {protocol.ThreadOpOrder, "r3"}, {protocol.ThreadOpRemove, "r4"}}
		if len(ops) != len(want) {
			t.Fatalf("%s ops = %v", c.ID, ops)
		}
		for i, w := range want {
			if ops[i]["op"] != w.op || ops[i]["request_id"] != w.rid || ops[i]["by"] != "aegis-macos" {
				t.Errorf("%s op %d = %v, want %s %s by aegis-macos", c.ID, i, ops[i], w.op, w.rid)
			}
		}
	}

	// A Main move from /topic reaches every device, the sender included,
	// with by and no request_id.
	main0, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, threads.MainID)
	gw.handleWebSocketChat(context.Background(), phone, &protocol.ChatMessage{SessionKey: main0.SessionKey, Text: "/topic alpha"})
	for _, c := range []*Client{mac, phone} {
		ops := thFrames(t, c, string(protocol.TypeThreadOp))
		if len(ops) != 1 || ops[0]["op"] != protocol.ThreadOpPut || ops[0]["by"] != "aegis-ios" || ops[0]["request_id"] != nil {
			t.Fatalf("%s after /topic = %v", c.ID, ops)
		}
		if th := ops[0]["thread"].(map[string]interface{}); th["id"] != threads.MainID {
			t.Fatalf("%s moved %v", c.ID, th)
		}
	}

	// A connection without a usable client name causes ops without by.
	odd := namedThreadClient(t, gw, "odd", "u3", "not a name!")
	drainAll(t, mac)
	update(gw, odd, "r5", "create", &protocol.ThreadSpec{ID: "t-c"})
	ops := thFrames(t, mac, string(protocol.TypeThreadOp))
	if len(ops) != 1 || ops[0]["request_id"] != "r5" {
		t.Fatalf("ops = %v", ops)
	}
	if _, ok := ops[0]["by"]; ok {
		t.Fatalf("by from an unsanitized name: %v", ops[0])
	}
}

// The first snapshot's Main repair goes to every synced device with by.
func TestThreadsWire_MainRepairPutHasBy(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	a := namedThreadClient(t, gw, "a", "u1", "aegis-macos")
	drainAll(t, a)
	main0, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, threads.MainID)
	// Main's chat moves without the gateway hearing of it (a topic pointer
	// written elsewhere): the next device's hello repairs Main.
	sess, _ := store.GetSession(main0.SessionKey)
	if _, err := gw.topicSwitch(withTopicOwnerAccess(context.Background()), commandTopicScope(withTopicOwnerAccess(context.Background()), sess.ChannelID, sess.UserID), "beta"); err != nil {
		t.Fatal(err)
	}
	drainAll(t, a)
	if _, err := gw.topicStore().ClearPointersTo("beta"); err != nil {
		t.Fatal(err)
	}
	b := namedThreadClient(t, gw, "b", "aegis-ios", "aegis-ios")
	ops := thFrames(t, a, string(protocol.TypeThreadOp))
	if len(ops) != 1 || ops[0]["op"] != protocol.ThreadOpPut || ops[0]["by"] != "aegis-ios" {
		t.Fatalf("repair put = %v", ops)
	}
	if snap := thFrames(t, b, string(protocol.TypeThreadOp)); len(snap) != 1 || snap[0]["op"] != protocol.ThreadOpSnapshot {
		t.Fatalf("new device = %v", snap)
	}
}

func TestThreadsWire_AdoptAndUnarchiveAcksCarryThreads(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	mac := namedThreadClient(t, gw, "mac", "aegis-mac", "aegis-macos")
	phone := namedThreadClient(t, gw, "phone", "aegis-ios", "aegis-ios")
	ctx := context.Background()
	main0, _ := gw.threadSvc().store.Get(ctx, principal.OwnerID, threads.MainID)
	local, err := store.GetOrCreateSession("aegis-ios", "tui_aegis-ios_1767000000000000000")
	if err != nil {
		t.Fatal(err)
	}
	update(gw, mac, "c", "create", &protocol.ThreadSpec{ID: "t-z", Title: "Z"})
	update(gw, mac, "a", "archive", &protocol.ThreadSpec{ID: "t-z"})
	z, _ := gw.threadSvc().store.Get(ctx, principal.OwnerID, "t-z")
	drainAll(t, mac)
	drainAll(t, phone)

	adopt := func(rid string, specs ...protocol.ThreadSpec) map[string]interface{} {
		gw.handleThreadUpdate(phone, &protocol.ThreadUpdate{RequestID: rid, Action: "adopt", Threads: specs})
		acks := thFrames(t, phone, string(protocol.TypeThreadAck))
		if len(acks) != 1 {
			t.Fatalf("%s acks = %v", rid, acks)
		}
		return acks[0]
	}
	entries := func(ack map[string]interface{}, key string) []map[string]interface{} {
		var out []map[string]interface{}
		list, _ := ack[key].([]interface{})
		for _, e := range list {
			out = append(out, e.(map[string]interface{}))
		}
		return out
	}

	// New: a put to every device, the full thread in the ack, no mapped_to.
	ack := adopt("r1", protocol.ThreadSpec{ID: "t-old", Title: "Old", SessionKey: local.Key})
	ad := entries(ack, "adopted")
	if len(ad) != 1 || ad[0]["id"] != "t-old" || ad[0]["mapped_to"] != nil || ack["changed"] != true {
		t.Fatalf("new adopt = %v", ack)
	}
	if th := ad[0]["thread"].(map[string]interface{}); th["session_key"] != local.Key || th["title"] != "Old" {
		t.Fatalf("adopted thread = %v", th)
	}
	if ops := thFrames(t, mac, string(protocol.TypeThreadOp)); len(ops) != 1 || ops[0]["request_id"] != "r1" || ops[0]["by"] != "aegis-ios" {
		t.Fatalf("adopt op = %v", ops)
	}

	// Already known (another local id, Main's session): mapped_to, the
	// thread, and no op anywhere.
	ack = adopt("r2",
		protocol.ThreadSpec{ID: "t-dup", SessionKey: local.Key},
		protocol.ThreadSpec{ID: threads.MainID, SessionKey: main0.SessionKey})
	ad = entries(ack, "adopted")
	if len(ad) != 2 || ad[0]["mapped_to"] != "t-old" || ad[0]["id"] != "t-old" || ad[1]["mapped_to"] != threads.MainID || ack["changed"] != false {
		t.Fatalf("mapped adopt = %v", ack)
	}
	if th := ad[1]["thread"].(map[string]interface{}); th["main"] != true {
		t.Fatalf("Main entry thread = %v", th)
	}
	if n := len(mac.Send) + len(phone.Send); n != 0 {
		t.Fatalf("mapped adopt sent %d frames", n)
	}

	// The local Main on a session that is an archived thread: refused,
	// saying which thread it is.
	ack = adopt("r3", protocol.ThreadSpec{ID: threads.MainID, SessionKey: z.SessionKey})
	ref := entries(ack, "refused")
	if len(ref) != 1 || ref[0]["code"] != "archived" || ref[0]["reason"] != "registered_archived" || ref[0]["registered_as"] != "t-z" {
		t.Fatalf("archived Main refusal = %v", ack)
	}
	// Another entry gets the code only; an unknown session nothing more.
	ack = adopt("r4", protocol.ThreadSpec{ID: "t-q", SessionKey: z.SessionKey}, protocol.ThreadSpec{ID: threads.MainID, SessionKey: "tui_nobody"})
	ref = entries(ack, "refused")
	if len(ref) != 2 || ref[0]["reason"] != nil || ref[0]["registered_as"] != nil || ref[1]["code"] != "forbidden" || ref[1]["reason"] != nil {
		t.Fatalf("refusals = %v", ack)
	}

	// Unarchive: the ack carries the thread; already open, still the thread.
	for i, rid := range []string{"u1", "u2"} {
		update(gw, phone, rid, "unarchive", &protocol.ThreadSpec{ID: "t-z"})
		acks := thFrames(t, phone, string(protocol.TypeThreadAck))
		if len(acks) != 1 || acks[0]["changed"] != (i == 0) {
			t.Fatalf("%s acks = %v", rid, acks)
		}
		th, _ := acks[0]["thread"].(map[string]interface{})
		if th == nil || th["id"] != "t-z" || th["archived_at"] != nil || th["session_key"] != z.SessionKey {
			t.Fatalf("%s thread = %v", rid, acks[0])
		}
	}
}

func TestThreadsWire_BusyOnOutOfTurnWrites(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	a := namedThreadClient(t, gw, "a", "aegis-mac", "aegis-macos")
	update(gw, a, "c", "create", &protocol.ThreadSpec{ID: "t-x"})
	x, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-x")
	drainAll(t, a)

	// An inter-session message into the thread.
	sess, _ := store.GetSession(x.SessionKey)
	ctx := types.WithRequestContext(context.Background(), sess.ChannelID, sess.UserID, "")
	if err := gw.SendToSession(ctx, x.SessionKey, "", "from elsewhere"); err != nil {
		t.Fatal(err)
	}
	ops := thFrames(t, a, string(protocol.TypeThreadOp))
	if len(ops) != 1 || ops[0]["op"] != protocol.ThreadOpBusy || ops[0]["id"] != "t-x" || ops[0]["busy"] != false ||
		ops[0]["message_count"] != float64(1) || ops[0]["last_activity_at"] == nil {
		t.Fatalf("busy after inter-session message = %v", ops)
	}
	if _, ok := ops[0]["rev"]; ok {
		t.Fatalf("busy carries a rev: %v", ops[0])
	}
	// A restart-style note through the same writer.
	if _, err := gw.addOutOfTurnMessage(x.SessionKey, "assistant", "note", nil); err != nil {
		t.Fatal(err)
	}
	if ops := thFrames(t, a, string(protocol.TypeThreadOp)); len(ops) != 1 || ops[0]["message_count"] != float64(2) {
		t.Fatalf("busy after note = %v", ops)
	}

	// A session that is not a thread: nothing.
	plain, _ := store.GetOrCreateSession("u9", "tui_u9")
	if _, err := gw.addOutOfTurnMessage(plain.Key, "assistant", "note", nil); err != nil {
		t.Fatal(err)
	}
	if n := len(a.Send); n != 0 {
		t.Fatalf("non-thread write sent %d frames", n)
	}
}
