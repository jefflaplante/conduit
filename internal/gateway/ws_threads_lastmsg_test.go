package gateway

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/sessions"
	"conduit/internal/threads"
)

// last_message_id on the thread list (snapshot, thread.put, thread.busy):
// the id of the session's last inserted user or assistant message, read
// with message_count and epoch.

// lastOps drains c and returns its thread_op frames.
func lastOps(t *testing.T, c *Client) []map[string]interface{} {
	t.Helper()
	return thFrames(t, c, string(protocol.TypeThreadOp))
}

// snapshotThread asks for a snapshot and returns the entry of thread id.
func snapshotThread(t *testing.T, gw *Gateway, c *Client, id string) map[string]interface{} {
	t.Helper()
	drainAll(t, c)
	gw.handleThreadSync(c, &protocol.ThreadSync{})
	for _, op := range lastOps(t, c) {
		if op["op"] != protocol.ThreadOpSnapshot {
			continue
		}
		list, _ := op["threads"].([]interface{})
		for _, e := range list {
			if th := e.(map[string]interface{}); th["id"] == id {
				return th
			}
		}
	}
	t.Fatalf("no snapshot entry for %s", id)
	return nil
}

// afterCursor reads the newest history page of thread id and returns its
// after_cursor ("" when the frame has none).
func afterCursor(t *testing.T, gw *Gateway, c *Client, id string) string {
	t.Helper()
	drainAll(t, c)
	gw.handleThreadHistory(c, &protocol.ThreadHistoryRequest{RequestID: "h", ThreadID: id})
	frames := thFrames(t, c, string(protocol.TypeThreadHistory))
	if len(frames) != 1 {
		t.Fatalf("history frames = %v", frames)
	}
	s, _ := frames[0]["after_cursor"].(string)
	return s
}

func absent(m map[string]interface{}, key string) bool {
	_, ok := m[key]
	return !ok
}

func TestThreadsLast_SnapshotPutBusyAndHistoryAgree(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	a := threadClient(t, gw, "a", "aegis-mac")
	drainAll(t, a)
	update(gw, a, "c", "create", &protocol.ThreadSpec{ID: "t-x", Title: "X"})
	ops := lastOps(t, a)
	if len(ops) != 1 || ops[0]["op"] != protocol.ThreadOpPut || !absent(ops[0]["thread"].(map[string]interface{}), "last_message_id") {
		t.Fatalf("put of an empty thread = %v", ops)
	}
	x, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-x")
	if th := snapshotThread(t, gw, a, "t-x"); !absent(th, "last_message_id") || th["message_count"] != float64(0) {
		t.Fatalf("snapshot of an empty thread = %v", th)
	}

	m1, err := gw.addOutOfTurnMessage(x.SessionKey, "user", "from elsewhere", nil)
	if err != nil {
		t.Fatal(err)
	}
	ops = lastOps(t, a)
	if len(ops) != 1 || ops[0]["op"] != protocol.ThreadOpBusy || ops[0]["last_message_id"] != m1.ID || ops[0]["message_count"] != float64(1) {
		t.Fatalf("busy after a message written outside a turn = %v, want last %s", ops, m1.ID)
	}
	m2, _ := gw.addOutOfTurnMessage(x.SessionKey, "assistant", "note", nil)
	if ops = lastOps(t, a); len(ops) != 1 || ops[0]["last_message_id"] != m2.ID || ops[0]["message_count"] != float64(2) {
		t.Fatalf("busy after the note = %v, want last %s", ops, m2.ID)
	}
	// The snapshot, a put and the history page name the same message.
	if th := snapshotThread(t, gw, a, "t-x"); th["last_message_id"] != m2.ID || th["message_count"] != float64(2) || th["epoch"] != float64(0) {
		t.Fatalf("snapshot = %v, want last %s", th, m2.ID)
	}
	update(gw, a, "r", "rename", &protocol.ThreadSpec{ID: "t-x", Title: "Renamed"})
	ops = lastOps(t, a)
	if len(ops) != 1 || ops[0]["op"] != protocol.ThreadOpPut || ops[0]["thread"].(map[string]interface{})["last_message_id"] != m2.ID {
		t.Fatalf("put after rename = %v", ops)
	}
	if got := afterCursor(t, gw, a, "t-x"); got != m2.ID {
		t.Fatalf("history after_cursor = %q, last_message_id = %q", got, m2.ID)
	}

	// Tool and system rows count, but are never the last message: history
	// does not send them either.
	if _, err := gw.addOutOfTurnMessage(x.SessionKey, "system", "internal", nil); err != nil {
		t.Fatal(err)
	}
	if ops = lastOps(t, a); len(ops) != 1 || ops[0]["last_message_id"] != m2.ID || ops[0]["message_count"] != float64(3) {
		t.Fatalf("busy after a system row = %v", ops)
	}
	if _, err := store.AddMessage(x.SessionKey, "tool", "{}", nil); err != nil {
		t.Fatal(err)
	}
	gw.threadBusyChanged(x.SessionKey)
	if ops = lastOps(t, a); len(ops) != 1 || ops[0]["last_message_id"] != m2.ID || ops[0]["message_count"] != float64(4) {
		t.Fatalf("busy after a tool row = %v", ops)
	}
	if got := afterCursor(t, gw, a, "t-x"); got != m2.ID {
		t.Fatalf("after tool rows: after_cursor = %q, want %q", got, m2.ID)
	}
}

// A reset leaves no last message and a compaction makes the summary the
// last message; the put that announces the new epoch carries both.
func TestThreadsLast_ResetAndCompaction(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	a := threadClient(t, gw, "a", "aegis-mac")
	update(gw, a, "c", "create", &protocol.ThreadSpec{ID: "t-r", Title: "R"})
	x, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-r")
	m1, _ := store.AddMessage(x.SessionKey, "user", "one", nil)
	m2, _ := store.AddMessage(x.SessionKey, "assistant", "two", nil)
	m3, _ := store.AddMessage(x.SessionKey, "user", "three", nil)
	drainAll(t, a)

	sum, err := store.ApplyCompaction(x.SessionKey, []string{m1.ID, m2.ID}, sessions.CompactionSummary{Content: "summary"})
	if err != nil {
		t.Fatal(err)
	}
	ops := lastOps(t, a)
	if len(ops) != 1 || ops[0]["op"] != protocol.ThreadOpPut {
		t.Fatalf("after compaction = %v", ops)
	}
	th := ops[0]["thread"].(map[string]interface{})
	if th["epoch"] != float64(1) || th["last_message_id"] != sum.ID || th["message_count"] != float64(2) {
		t.Fatalf("put after compaction = %v, want epoch 1, last %s (the summary; the kept message is %s)", th, sum.ID, m3.ID)
	}
	if got := afterCursor(t, gw, a, "t-r"); got != sum.ID {
		t.Fatalf("after compaction: after_cursor = %q, want %q", got, sum.ID)
	}

	if err := store.ClearSessionMessages(x.SessionKey); err != nil {
		t.Fatal(err)
	}
	ops = lastOps(t, a)
	if len(ops) != 1 || ops[0]["op"] != protocol.ThreadOpPut {
		t.Fatalf("after reset = %v", ops)
	}
	th = ops[0]["thread"].(map[string]interface{})
	if th["epoch"] != float64(2) || !absent(th, "last_message_id") || th["message_count"] != float64(0) {
		t.Fatalf("put after reset = %v", th)
	}
	gw.threadBusyChanged(x.SessionKey)
	if ops = lastOps(t, a); len(ops) != 1 || !absent(ops[0], "last_message_id") || ops[0]["message_count"] != float64(0) {
		t.Fatalf("busy after reset = %v", ops)
	}
	if th := snapshotThread(t, gw, a, "t-r"); !absent(th, "last_message_id") || th["epoch"] != float64(2) {
		t.Fatalf("snapshot after reset = %v", th)
	}
}

// A real turn: the thread.busy that follows its stream_end names the
// reply (stream_end's message_id) and counts the turn's two lines.
func TestThreadsLast_TurnEndNamesTheReply(t *testing.T) {
	gw, _, _ := newTurnTestGateway(t)
	a, ra := liveRec(t, gw, "a", "aegis-mac", "aegis-mac")
	update(gw, a, "c", "create", &protocol.ThreadSpec{ID: "t-turn", Title: "T"})
	x, err := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-turn")
	if err != nil {
		t.Fatal(err)
	}
	gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: x.SessionKey, RequestID: "r1", Text: "hello"})
	waitForCond(t, "stream_end", func() bool { return len(ra.withRequest("stream_end", "r1")) == 1 })
	reply, _ := ra.withRequest("stream_end", "r1")[0]["message_id"].(string)
	user, _ := ra.withRequest("stream_start", "r1")[0]["user_message_id"].(string)
	if reply == "" || user == "" || reply == user {
		t.Fatalf("turn ids: user %q reply %q", user, reply)
	}
	idle := func() map[string]interface{} {
		var last map[string]interface{}
		for _, op := range ra.find(string(protocol.TypeThreadOp), "") {
			if op["op"] == protocol.ThreadOpBusy && op["id"] == "t-turn" && op["busy"] == false {
				last = op
			}
		}
		return last
	}
	waitForCond(t, "the idle thread.busy", func() bool { return idle() != nil })
	if op := idle(); op["last_message_id"] != reply || op["message_count"] != float64(2) {
		t.Fatalf("thread.busy after the turn = %v, want last %s and 2 messages", op, reply)
	}
	// Every busy op of the turn names one of the turn's two lines, or
	// nothing yet: never anything else.
	for _, op := range ra.find(string(protocol.TypeThreadOp), "") {
		if op["op"] != protocol.ThreadOpBusy || op["id"] != "t-turn" {
			continue
		}
		if id, ok := op["last_message_id"]; ok && id != user && id != reply {
			t.Fatalf("busy op names %v, not a line of the turn (%s, %s)", id, user, reply)
		}
	}
	// The recorder reads a's frames, so the snapshot is found there.
	gw.handleThreadSync(a, &protocol.ThreadSync{})
	entry := func() map[string]interface{} {
		for _, op := range ra.find(string(protocol.TypeThreadOp), "") {
			if op["op"] != protocol.ThreadOpSnapshot {
				continue
			}
			list, _ := op["threads"].([]interface{})
			for _, e := range list {
				if th := e.(map[string]interface{}); th["id"] == "t-turn" {
					return th
				}
			}
		}
		return nil
	}
	waitForCond(t, "the snapshot", func() bool { return entry() != nil })
	if th := entry(); th["last_message_id"] != reply || th["message_count"] != float64(2) {
		t.Fatalf("snapshot after the turn = %v, want last %s", th, reply)
	}
}

// A message folded into a running turn is stored before the reply: the
// reply is still the last message, and the count shows the third line.
func TestThreadsLast_SteeredTurn(t *testing.T) {
	gw, _, p, reg := newSteerTestGateway(t)
	a, ra := liveRec(t, gw, "a", "u-a", "aegis-mac")
	b, rb := liveRec(t, gw, "b", "u-b", "aegis-iphone")
	update(gw, a, "c", "create", &protocol.ThreadSpec{ID: "t-steer", Title: "S"})
	x, err := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-steer")
	if err != nil {
		t.Fatal(err)
	}
	doneA := make(chan struct{})
	go func() {
		defer close(doneA)
		gw.handleWebSocketChat(context.Background(), a, &protocol.ChatMessage{SessionKey: x.SessionKey, RequestID: "r1", Text: "deploy"})
	}()
	waitEntered(t, p, 1)
	reg.waitEntered(t)
	doneB := make(chan struct{})
	go func() {
		defer close(doneB)
		gw.handleWebSocketChat(context.Background(), b, &protocol.ChatMessage{SessionKey: x.SessionKey, RequestID: "r2", Text: "use prod-2"})
	}()
	waitForCond(t, "B queued", func() bool { return len(rb.find("command_response", "queued")) == 1 })
	close(reg.gate)
	<-doneA
	<-doneB
	waitForCond(t, "B steered", func() bool { return len(rb.find("command_response", "steered")) == 1 })
	steered, _ := rb.find("command_response", "steered")[0]["message_id"].(string)
	waitForCond(t, "stream_end", func() bool { return len(ra.withRequest("stream_end", "r1")) == 1 })
	reply, _ := ra.withRequest("stream_end", "r1")[0]["message_id"].(string)
	if steered == "" || reply == "" || steered == reply {
		t.Fatalf("ids: steered %q reply %q", steered, reply)
	}
	final := func() map[string]interface{} {
		var last map[string]interface{}
		for _, op := range rb.find(string(protocol.TypeThreadOp), "") {
			if op["op"] == protocol.ThreadOpBusy && op["id"] == "t-steer" && op["busy"] == false {
				last = op
			}
		}
		return last
	}
	waitForCond(t, "the idle thread.busy", func() bool { return final() != nil })
	if op := final(); op["last_message_id"] != reply || op["message_count"] != float64(3) {
		t.Fatalf("thread.busy after a steered turn = %v, want last %s (the reply) and 3 messages", op, reply)
	}
}

// A member's thread names the member's messages to the member only; the
// owner's list never carries them.
func TestThreadsLast_MemberThreads(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	enableTestMembers(t, gw, "m_ana")
	owner := threadClient(t, gw, "owner", "aegis-mac")
	ana := newMemberWSClient("ana", "m_ana")
	registerClient(gw, ana)
	gw.handleThreadsHello(ana, true)
	update(gw, owner, "o1", "create", &protocol.ThreadSpec{ID: "t-shared-id", Title: "Owner's"})
	update(gw, ana, "a1", "create", &protocol.ThreadSpec{ID: "t-shared-id", Title: "Ana's"})
	ctx := context.Background()
	ot, _ := gw.threadSvc().store.Get(ctx, principal.OwnerID, "t-shared-id")
	at, err := gw.threadSvc().store.Get(ctx, "m_ana", "t-shared-id")
	if err != nil || at.SessionKey == ot.SessionKey {
		t.Fatalf("member thread: %+v %v", at, err)
	}
	drainAll(t, owner)
	drainAll(t, ana)

	am, err := gw.addOutOfTurnMessage(at.SessionKey, "assistant", "for ana", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := thFrames(t, owner, ""); len(got) != 0 {
		t.Fatalf("the owner got frames of a member's thread: %v", got)
	}
	ops := lastOps(t, ana)
	if len(ops) != 1 || ops[0]["op"] != protocol.ThreadOpBusy || ops[0]["last_message_id"] != am.ID {
		t.Fatalf("member's busy = %v, want last %s", ops, am.ID)
	}
	om, _ := gw.addOutOfTurnMessage(ot.SessionKey, "assistant", "for the owner", nil)
	if got := thFrames(t, ana, ""); len(got) != 0 {
		t.Fatalf("the member got frames of the owner's thread: %v", got)
	}
	if th := snapshotThread(t, gw, owner, "t-shared-id"); th["last_message_id"] != om.ID {
		t.Fatalf("owner's snapshot = %v, want last %s", th, om.ID)
	}
	if th := snapshotThread(t, gw, ana, "t-shared-id"); th["last_message_id"] != am.ID {
		t.Fatalf("member's snapshot = %v, want last %s", th, am.ID)
	}
}

// An archived thread keeps its last message: the archived list and the
// unarchive (ack and put) carry it.
func TestThreadsLast_ArchivedThreads(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	a := threadClient(t, gw, "a", "aegis-mac")
	update(gw, a, "c", "create", &protocol.ThreadSpec{ID: "t-arch", Title: "A"})
	x, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-arch")
	m, _ := gw.addOutOfTurnMessage(x.SessionKey, "assistant", "kept", nil)
	update(gw, a, "ar", "archive", &protocol.ThreadSpec{ID: "t-arch"})
	drainAll(t, a)

	gw.handleThreadArchived(a, &protocol.ThreadArchivedRequest{RequestID: "l"})
	list := thFrames(t, a, string(protocol.TypeThreadArchived))
	if len(list) != 1 {
		t.Fatalf("archived frames = %v", list)
	}
	entries, _ := list[0]["threads"].([]interface{})
	if len(entries) != 1 || entries[0].(map[string]interface{})["last_message_id"] != m.ID {
		t.Fatalf("archived list = %v, want last %s", entries, m.ID)
	}
	update(gw, a, "un", "unarchive", &protocol.ThreadSpec{ID: "t-arch"})
	var put, ack map[string]interface{}
	for _, f := range thFrames(t, a, "") {
		switch {
		case f["type"] == string(protocol.TypeThreadOp) && f["op"] == protocol.ThreadOpPut:
			put, _ = f["thread"].(map[string]interface{})
		case f["type"] == string(protocol.TypeThreadAck):
			ack, _ = f["thread"].(map[string]interface{})
		}
	}
	if put["last_message_id"] != m.ID || ack["last_message_id"] != m.ID {
		t.Fatalf("unarchive put %v ack %v, want last %s", put, ack, m.ID)
	}
}

// Writers outside a turn race each other and list changes: whatever the
// interleaving, the frames a connection gets never go back to an older
// count, and the last one describes the session as it is.
func TestThreadsLast_FramesNeverGoBack(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	a := threadClient(t, gw, "a", "aegis-mac")
	update(gw, a, "c", "create", &protocol.ThreadSpec{ID: "t-race", Title: "R"})
	x, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-race")
	drainAll(t, a)
	ra := recordWS(t, a)

	const writers, perWriter, renames = 8, 6, 12
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				role := []string{"user", "assistant"}[(w+i)%2]
				if _, err := gw.addOutOfTurnMessage(x.SessionKey, role, fmt.Sprintf("w%d-%d", w, i), nil); err != nil {
					t.Errorf("write: %v", err)
				}
			}
		}(w)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < renames; i++ {
			update(gw, a, fmt.Sprintf("r%d", i), "rename", &protocol.ThreadSpec{ID: "t-race", Title: fmt.Sprintf("Title %d", i)})
		}
	}()
	wg.Wait()

	total := writers * perWriter
	// What the session holds, as a thread.busy or thread.put said it.
	states := func() (counts []int, lasts []string) {
		for _, op := range ra.find(string(protocol.TypeThreadOp), "") {
			src := op
			if op["op"] == protocol.ThreadOpPut {
				src, _ = op["thread"].(map[string]interface{})
			} else if op["op"] != protocol.ThreadOpBusy {
				continue
			}
			n, _ := src["message_count"].(float64)
			id, _ := src["last_message_id"].(string)
			counts, lasts = append(counts, int(n)), append(lasts, id)
		}
		return counts, lasts
	}
	waitForCond(t, "every frame", func() bool { c, _ := states(); return len(c) == total+renames })
	counts, lasts := states()
	for i := 1; i < len(counts); i++ {
		if counts[i] < counts[i-1] {
			t.Fatalf("frame %d says %d messages after frame %d said %d: %v", i, counts[i], i-1, counts[i-1], counts)
		}
	}
	cur, err := gw.threadSvc().store.BySession(context.Background(), x.SessionKey)
	if err != nil || cur.MessageCount != total || cur.LastMessageID == "" {
		t.Fatalf("stored: %+v %v", cur, err)
	}
	if n, id := counts[len(counts)-1], lasts[len(lasts)-1]; n != total || id != cur.LastMessageID {
		t.Fatalf("the last frame says %d messages, last %q; the session holds %d, last %q", n, id, total, cur.LastMessageID)
	}
	if page, err := gw.threadSvc().store.Page(context.Background(), x.SessionKey, threads.PageRequest{}); err != nil || page.AfterCursor != cur.LastMessageID {
		t.Fatalf("after cursor %q != last %q (%v)", page.AfterCursor, cur.LastMessageID, err)
	}
}
