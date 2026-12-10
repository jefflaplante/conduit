package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/threads"
)

// Thread sync (threads.v1): list sync between devices of one principal,
// scoping, Main, archive, keep, policy and settings.

// threadClient registers an owner connection with its own token identity
// and declares threads.v1. It returns after draining the snapshot.
func threadClient(t *testing.T, gw *Gateway, id, user string) *Client {
	t.Helper()
	c := newTestWSClient(id)
	c.UserID = user
	c.Send = make(chan []byte, 256)
	gw.ws.ClientMu.Lock()
	gw.ws.Clients[c.ID] = c
	gw.ws.ClientMu.Unlock()
	gw.handleThreadsHello(c, true)
	return c
}

func registerClient(gw *Gateway, c *Client) {
	gw.ws.ClientMu.Lock()
	gw.ws.Clients[c.ID] = c
	gw.ws.ClientMu.Unlock()
}

// frames drains every queued frame of type typ (all types when typ is "").
func thFrames(t *testing.T, c *Client, typ string) []map[string]interface{} {
	t.Helper()
	var out []map[string]interface{}
	for _, m := range drainAll(t, c) {
		if typ == "" || m["type"] == typ {
			out = append(out, m)
		}
	}
	return out
}

func update(gw *Gateway, c *Client, rid, action string, spec *protocol.ThreadSpec) {
	gw.handleThreadUpdate(c, &protocol.ThreadUpdate{RequestID: rid, Action: action, Thread: spec})
}

func boolp(b bool) *bool { return &b }

func snapshotIDs(t *testing.T, snap map[string]interface{}) []string {
	t.Helper()
	list, _ := snap["threads"].([]interface{})
	var out []string
	for _, e := range list {
		out = append(out, e.(map[string]interface{})["id"].(string))
	}
	return out
}

func TestThreads_SnapshotOnHelloWithMain(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	c := threadClient(t, gw, "mac", "aegis-mac")
	ops := thFrames(t, c, string(protocol.TypeThreadOp))
	if len(ops) != 1 || ops[0]["op"] != protocol.ThreadOpSnapshot {
		t.Fatalf("hello frames = %v", ops)
	}
	if ids := snapshotIDs(t, ops[0]); len(ids) != 1 || ids[0] != threads.MainID {
		t.Fatalf("snapshot = %v", ids)
	}
	if ops[0]["max_open"] != float64(threads.MaxOpen) {
		t.Fatalf("max_open = %v", ops[0]["max_open"])
	}
	// Main is watched.
	m, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, threads.MainID)
	if !c.Watches(m.SessionKey) {
		t.Fatal("Main's session is not watched")
	}
	// A second sync is a snapshot of the same rev: Main is never duplicated.
	gw.handleThreadSync(c, &protocol.ThreadSync{})
	again := thFrames(t, c, string(protocol.TypeThreadOp))
	if len(again) != 1 || again[0]["rev"] != ops[0]["rev"] || len(snapshotIDs(t, again[0])) != 1 {
		t.Fatalf("second snapshot = %v", again)
	}
}

// Two devices with DIFFERENT tokens of the same principal share one list.
func TestThreads_TwoTokensSamePrincipalSync(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	mac := threadClient(t, gw, "mac", "aegis-mac")
	phone := threadClient(t, gw, "phone", "aegis-ios")
	drainAll(t, mac)
	drainAll(t, phone)

	update(gw, mac, "r1", "create", &protocol.ThreadSpec{ID: "t-beta", Title: "Thread 2", TitleAuto: boolp(true)})
	macFrames := thFrames(t, mac, "")
	if len(macFrames) != 2 || macFrames[0]["op"] != protocol.ThreadOpPut || macFrames[1]["type"] != string(protocol.TypeThreadAck) {
		t.Fatalf("sender frames = %v", macFrames)
	}
	if macFrames[1]["request_id"] != "r1" || macFrames[1]["changed"] != true {
		t.Fatalf("ack = %v", macFrames[1])
	}
	put := thFrames(t, phone, string(protocol.TypeThreadOp))
	if len(put) != 1 || put[0]["op"] != protocol.ThreadOpPut {
		t.Fatalf("other device = %v", put)
	}
	th := put[0]["thread"].(map[string]interface{})
	key := th["session_key"].(string)
	if th["id"] != "t-beta" || !phone.Watches(key) || !mac.Watches(key) {
		t.Fatalf("put %v; watched phone=%v mac=%v", th, phone.Watches(key), mac.Watches(key))
	}
	if put[0]["rev"] != macFrames[0]["rev"] {
		t.Fatal("devices saw different revisions")
	}

	// Resent create: ack, no op, no second session.
	update(gw, phone, "r2", "create", &protocol.ThreadSpec{ID: "t-beta", Title: "Thread 2"})
	again := thFrames(t, phone, "")
	if len(again) != 1 || again[0]["type"] != string(protocol.TypeThreadAck) || again[0]["changed"] != false {
		t.Fatalf("resent create = %v", again)
	}
	if n := len(thFrames(t, mac, "")); n != 0 {
		t.Fatalf("resent create reached the other device: %d frames", n)
	}

	// Auto title, then manual, then auto again (refused).
	update(gw, phone, "r3", "rename", &protocol.ThreadSpec{ID: "t-beta", Title: "From the first message", TitleAuto: boolp(true)})
	update(gw, mac, "r4", "rename", &protocol.ThreadSpec{ID: "t-beta", Title: "Rollout notes"})
	update(gw, phone, "r5", "rename", &protocol.ThreadSpec{ID: "t-beta", Title: "Auto again", TitleAuto: boolp(true)})
	st, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-beta")
	if st.Title != "Rollout notes" || st.TitleAuto {
		t.Fatalf("title = %q auto=%v", st.Title, st.TitleAuto)
	}
}

func TestThreads_ArchiveIsReadOnlyAndRemoved(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	a := threadClient(t, gw, "a", "aegis-mac")
	b := threadClient(t, gw, "b", "aegis-ios")
	update(gw, a, "c", "create", &protocol.ThreadSpec{ID: "t-x", Title: "X"})
	drainAll(t, a)
	drainAll(t, b)
	update(gw, a, "r", "archive", &protocol.ThreadSpec{ID: "t-x"})
	ops := thFrames(t, b, string(protocol.TypeThreadOp))
	if len(ops) != 1 || ops[0]["op"] != protocol.ThreadOpRemove || ops[0]["reason"] != "archived" || ops[0]["id"] != "t-x" {
		t.Fatalf("archive on the other device = %v", ops)
	}
	st, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-x")
	if b.Watches(st.SessionKey) {
		t.Fatal("an archived thread is still watched")
	}
	// Chat into it from a threads.v1 connection is refused.
	gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: st.SessionKey, Text: "hello"})
	errs := thFrames(t, b, string(protocol.TypeErrorResponse))
	if len(errs) != 1 || errs[0]["code"] != "archived" {
		t.Fatalf("chat into archived = %v", errs)
	}
	// Main cannot be archived.
	update(gw, a, "m", "archive", &protocol.ThreadSpec{ID: threads.MainID})
	if errs := thFrames(t, a, string(protocol.TypeErrorResponse)); len(errs) != 1 || errs[0]["code"] != "invalid_request" || errs[0]["request_id"] != "m" {
		t.Fatalf("archive main = %v", errs)
	}
	// Keep an archived thread: the rev moves, the list is unchanged.
	update(gw, a, "k", "keep", &protocol.ThreadSpec{ID: "t-x"})
	if acks := thFrames(t, a, string(protocol.TypeThreadAck)); len(acks) != 1 || acks[0]["changed"] != true {
		t.Fatalf("keep ack = %v", acks)
	}
	// Unarchive puts it back on every device.
	update(gw, a, "u", "unarchive", &protocol.ThreadSpec{ID: "t-x"})
	ops = thFrames(t, b, string(protocol.TypeThreadOp))
	if len(ops) == 0 || ops[len(ops)-1]["op"] != protocol.ThreadOpPut {
		t.Fatalf("unarchive = %v", ops)
	}
	if put := ops[len(ops)-1]["thread"].(map[string]interface{}); put["keep"] != true {
		t.Fatalf("keep lost: %v", put)
	}
}

// A member sees only the member's threads; an owner thread id is
// not_found for them (no oracle), and the owner's ops never reach them.
func TestThreads_MemberScoping(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	root := enableTestMembers(t, gw, "m_ana")
	owner := threadClient(t, gw, "owner", "aegis-mac")
	ana := newMemberWSClient("ana", "m_ana")
	registerClient(gw, ana)
	gw.handleThreadsHello(ana, true)
	if !ana.ThreadsCapable() {
		t.Fatal("an enabled member cannot keep threads")
	}
	drainAll(t, owner)
	drainAll(t, ana)

	update(gw, owner, "o1", "create", &protocol.ThreadSpec{ID: "t-secret", Title: "CANARY-OWNER-TITLE"})
	drainAll(t, owner)
	if got := thFrames(t, ana, ""); len(got) != 0 {
		t.Fatalf("member got owner frames: %v", got)
	}
	gw.handleThreadHistory(ana, &protocol.ThreadHistoryRequest{RequestID: "h", ThreadID: "t-secret"})
	errs := thFrames(t, ana, string(protocol.TypeErrorResponse))
	if len(errs) != 1 || errs[0]["code"] != "not_found" {
		t.Fatalf("member read of owner thread = %v", errs)
	}
	update(gw, ana, "a1", "rename", &protocol.ThreadSpec{ID: "t-secret", Title: "mine"})
	if errs := thFrames(t, ana, string(protocol.TypeErrorResponse)); len(errs) != 1 || errs[0]["code"] != "not_found" {
		t.Fatalf("member rename of owner thread = %v", errs)
	}
	// Adopting the owner's session is refused like any foreign session.
	st, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-secret")
	gw.handleThreadUpdate(ana, &protocol.ThreadUpdate{RequestID: "ad", Action: "adopt",
		Threads: []protocol.ThreadSpec{{ID: "t-steal", SessionKey: st.SessionKey}, {ID: "t-ghost", SessionKey: "tui_nobody_1_x"}}})
	ack := thFrames(t, ana, string(protocol.TypeThreadAck))
	raw, _ := json.Marshal(ack)
	if len(ack) != 1 || len(ack[0]["refused"].([]interface{})) != 2 {
		t.Fatalf("adopt ack = %s", raw)
	}
	for _, r := range ack[0]["refused"].([]interface{}) {
		if r.(map[string]interface{})["code"] != "forbidden" {
			t.Fatalf("refusal codes differ (oracle): %s", raw)
		}
	}
	// The member's own thread reaches only the member.
	update(gw, ana, "a2", "create", &protocol.ThreadSpec{ID: "t-ana", Title: "Ana"})
	if got := thFrames(t, owner, ""); len(got) != 0 {
		t.Fatalf("owner got member frames: %v", got)
	}
	// Disable the member: delivery stops at once.
	setMemberDisabled(t, root, "m_ana")
	drainAll(t, ana)
	if targets := gw.threadClients("m_ana"); len(targets) != 0 {
		t.Fatalf("disabled member still targeted: %d", len(targets))
	}
}

func TestThreads_AutomationTokenGetsNothing(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	c := newAutomationWSClient("bot")
	c.Send = make(chan []byte, 16)
	registerClient(gw, c)
	gw.handleThreadsHello(c, true)
	if c.ThreadsCapable() || len(c.Send) != 0 {
		t.Fatalf("automation token: capable=%v frames=%d", c.ThreadsCapable(), len(c.Send))
	}
	if n, _ := gw.threadSvc().store.Any(context.Background()); n {
		t.Fatal("rows written for an automation token")
	}
}

// No rows and no work until a threads.v1 client connects.
func TestThreads_InertWithoutThreadClients(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	plain := newTestWSClient("plain")
	plain.UserID = "u1"
	registerClient(gw, plain)
	gw.handleWebSocketSessionSwitch(plain, &protocol.SessionSwitch{Action: "create"})
	drainAll(t, plain)
	s, _ := store.GetOrCreateSession("u1", "tui_u1")
	gw.threadBusyChanged(s.Key)
	gw.threadTranscriptReset(s.Key)
	if gw.threadsActive() != nil {
		t.Fatal("threads active without a thread client")
	}
	if exists, _ := gw.threadSvc().store.Any(context.Background()); exists {
		t.Fatal("thread rows written without a thread client")
	}
	if len(plain.Send) != 0 {
		t.Fatalf("plain client got %d frames", len(plain.Send))
	}
}

func TestThreads_ResetBumpsEpochAndBusy(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	a := threadClient(t, gw, "a", "aegis-mac")
	update(gw, a, "c", "create", &protocol.ThreadSpec{ID: "t-r", Title: "R"})
	drainAll(t, a)
	st, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-r")
	if _, err := store.AddMessage(st.SessionKey, "user", "hello", nil); err != nil {
		t.Fatal(err)
	}
	if err := store.ClearSessionMessages(st.SessionKey); err != nil {
		t.Fatal(err)
	}
	ops := thFrames(t, a, string(protocol.TypeThreadOp))
	if len(ops) != 1 || ops[0]["op"] != protocol.ThreadOpPut || ops[0]["thread"].(map[string]interface{})["epoch"] != float64(1) {
		t.Fatalf("after /reset = %v", ops)
	}
	gw.threadBusyChanged(st.SessionKey)
	busy := thFrames(t, a, string(protocol.TypeThreadOp))
	if len(busy) != 1 || busy[0]["op"] != protocol.ThreadOpBusy || busy[0]["busy"] != false {
		t.Fatalf("busy = %v", busy)
	}
	if _, ok := busy[0]["rev"]; ok {
		t.Fatal("thread.busy carries a rev")
	}
}

// The thread watch set is separate from the 16 sessions a connection
// opens itself, and covers the whole open-thread cap.
func TestThreads_WatchCapCoversOpenThreads(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	c := threadClient(t, gw, "a", "aegis-mac")
	for i := 1; i < threads.MaxOpen; i++ {
		update(gw, c, fmt.Sprint(i), "create", &protocol.ThreadSpec{ID: fmt.Sprintf("t-%d", i), Title: "x"})
	}
	update(gw, c, "over", "create", &protocol.ThreadSpec{ID: "t-over", Title: "x"})
	drainAll(t, c)
	for i := 0; i < maxWatchedSessions+4; i++ {
		c.Watch(fmt.Sprintf("other_%d", i))
	}
	list, _, _ := gw.threadSvc().store.Open(context.Background(), principal.OwnerID)
	if len(list) != threads.MaxOpen {
		t.Fatalf("open = %d", len(list))
	}
	for _, th := range list {
		if !c.Watches(th.SessionKey) {
			t.Fatalf("thread %s not watched", th.ID)
		}
	}
}

func TestThreads_SettingsAndMemberBound(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	gw.config.Threads.MemberMaxRetentionDays = 30
	enableTestMembers(t, gw, "m_ana")
	a := threadClient(t, gw, "a", "aegis-mac")
	b := threadClient(t, gw, "b", "aegis-ios")
	drainAll(t, a)
	drainAll(t, b)
	gw.handleThreadSettings(a, &protocol.ThreadSettingsRequest{RequestID: "g"})
	got := thFrames(t, a, string(protocol.TypeThreadSettings))
	if len(got) != 1 || got[0]["retention_days"] != float64(90) || got[0]["chosen"] != false || got[0]["pruning"] != threads.StateWaiting {
		t.Fatalf("get = %v", got)
	}
	days := 7
	gw.handleThreadSettings(a, &protocol.ThreadSettingsRequest{RequestID: "s", RetentionDays: &days})
	if got := thFrames(t, b, string(protocol.TypeThreadSettings)); len(got) != 1 || got[0]["retention_days"] != float64(7) {
		t.Fatalf("other device = %v", got)
	}
	ana := newMemberWSClient("ana", "m_ana")
	registerClient(gw, ana)
	gw.handleThreadsHello(ana, true)
	drainAll(t, ana)
	forever := 0
	gw.handleThreadSettings(ana, &protocol.ThreadSettingsRequest{RequestID: "m", RetentionDays: &forever})
	if errs := thFrames(t, ana, string(protocol.TypeErrorResponse)); len(errs) != 1 || errs[0]["code"] != "not_allowed" {
		t.Fatalf("member above bound = %v", errs)
	}
	gw.handleThreadSettings(ana, &protocol.ThreadSettingsRequest{RequestID: "g2"})
	if got := thFrames(t, ana, string(protocol.TypeThreadSettings)); len(got) != 1 || got[0]["retention_days"] != float64(30) || got[0]["max_days"] != float64(30) {
		t.Fatalf("member settings = %v", got)
	}
}

// Retention never deletes anything until memos exist: a thread archived
// 91 days ago is reported as waiting for its summary and kept.
func TestThreads_RetentionRunDeletesNothing(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	a := threadClient(t, gw, "a", "aegis-mac")
	update(gw, a, "c", "create", &protocol.ThreadSpec{ID: "t-old", Title: "Old"})
	update(gw, a, "r", "archive", &protocol.ThreadSpec{ID: "t-old"})
	drainAll(t, a)
	old := time.Now().Add(-91 * 24 * time.Hour).UTC().Format(threads.StoredTimeLayout)
	if _, err := store.DB().Exec(`UPDATE threads SET archived_at = ? WHERE id = 't-old'`, old); err != nil {
		t.Fatal(err)
	}
	gw.threadRetentionRun(context.Background())
	st, err := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-old")
	if err != nil || st.SessionGone {
		t.Fatalf("retention deleted a thread: %v gone=%v", err, st.SessionGone)
	}
	gw.handleThreadArchived(a, &protocol.ThreadArchivedRequest{RequestID: "x"})
	got := thFrames(t, a, string(protocol.TypeThreadArchived))
	entry := got[0]["threads"].([]interface{})[0].(map[string]interface{})
	if entry["retention_state"] != threads.StateWaiting || entry["expires_at"] == "" {
		t.Fatalf("archived entry = %v", entry)
	}
}

func TestThreads_PolicyPersistsAndReorder(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	a := threadClient(t, gw, "a", "aegis-mac")
	update(gw, a, "1", "create", &protocol.ThreadSpec{ID: "t-1", Title: "1"})
	update(gw, a, "2", "create", &protocol.ThreadSpec{ID: "t-2", Title: "2"})
	update(gw, a, "p", "policy", &protocol.ThreadSpec{ID: "t-1", StopOnDisconnect: boolp(true), GraceSeconds: 30})
	st, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-1")
	if !st.StopOnDisconnect || st.GraceSeconds != 30 {
		t.Fatalf("policy row = %+v", st)
	}
	// A restart restores it from the row.
	gw.ws.disconnect.set(st.SessionKey, false, 0)
	gw.restoreThreadPolicies(context.Background())
	if _, on, _ := gw.ws.disconnect.report(st.SessionKey); !on {
		t.Fatal("policy not restored")
	}
	drainAll(t, a)
	gw.handleThreadUpdate(a, &protocol.ThreadUpdate{RequestID: "o", Action: "reorder", Order: []string{"t-2", "t-1"}})
	ops := thFrames(t, a, string(protocol.TypeThreadOp))
	if len(ops) != 1 || ops[0]["op"] != protocol.ThreadOpOrder {
		t.Fatalf("reorder = %v", ops)
	}
	order := ops[0]["order"].([]interface{})
	if fmt.Sprint(order) != "[main t-2 t-1]" {
		t.Fatalf("order = %v", order)
	}
}

// Main is shared: /topic and /home sent in Main from any device (even with
// another token's user name) move Main for every device.
func TestThreads_MainFollowsTopicFromAnyDevice(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	a := threadClient(t, gw, "a", "u1")
	b := threadClient(t, gw, "b", "aegis-ios")
	drainAll(t, a)
	drainAll(t, b)
	main0, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, threads.MainID)
	gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: main0.SessionKey, Text: "/topic alpha"})
	puts := thFrames(t, a, string(protocol.TypeThreadOp))
	if len(puts) != 1 || puts[0]["op"] != protocol.ThreadOpPut {
		t.Fatalf("after /topic on the other device = %v", puts)
	}
	moved := puts[0]["thread"].(map[string]interface{})["session_key"].(string)
	if moved == main0.SessionKey || !isTopicSessionKey(moved) {
		t.Fatalf("Main did not move to the topic: %s", moved)
	}
	drainAll(t, b)
	gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: moved, Text: "/home"})
	puts = thFrames(t, b, string(protocol.TypeThreadOp))
	if len(puts) != 1 || puts[0]["thread"].(map[string]interface{})["session_key"] != main0.SessionKey {
		t.Fatalf("after /home = %v", puts)
	}
}
