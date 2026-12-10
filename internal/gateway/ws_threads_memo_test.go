package gateway

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/sessions"
	"conduit/internal/threads"
)

// Retention with memos (decision 8) through the gateway: memo first, then
// deletion; memo frames scoped to their principal.

// memoThread creates an archived thread of c's principal with n messages,
// archived 91 days (plus age minutes) ago, and returns its session key.
func memoThread(t *testing.T, gw *Gateway, store *sessions.Store, c *Client, id string, n, age int) string {
	t.Helper()
	ctx := context.Background()
	who := c.TurnPrincipal().ID
	update(gw, c, "c-"+id, "create", &protocol.ThreadSpec{ID: id, Title: "Talk " + id})
	th, err := gw.threadSvc().store.Get(ctx, who, id)
	if err != nil {
		t.Fatalf("create %s: %v", id, err)
	}
	for i := 0; i < n; i++ {
		if _, err := store.AddMessage(th.SessionKey, []string{"user", "assistant"}[i%2], fmt.Sprintf("Acme note %d", i), nil); err != nil {
			t.Fatal(err)
		}
	}
	update(gw, c, "a-"+id, "archive", &protocol.ThreadSpec{ID: id})
	at := time.Now().Add(-91*24*time.Hour - time.Duration(age)*time.Minute).UTC().Format(threads.StoredTimeLayout)
	if _, err := store.DB().Exec(`UPDATE threads SET archived_at = ? WHERE principal = ? AND id = ?`, at, who, id); err != nil {
		t.Fatal(err)
	}
	return th.SessionKey
}

func threadExists(gw *Gateway, who, id string) bool {
	_, err := gw.threadSvc().store.Get(context.Background(), who, id)
	return err == nil
}

func TestThreadMemos_RetentionAndFrames(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	enableTestMembers(t, gw, "m_ana")
	a := threadClient(t, gw, "a", "aegis-mac")
	plain := newTestWSClient("plain")
	registerClient(gw, plain)
	memoThread(t, gw, store, a, "t-short", 2, 2)
	longKey := memoThread(t, gw, store, a, "t-long", 4, 1)
	drainAll(t, a)

	// No AI router: the short thread's memo needs no model call and it is
	// deleted; the long one waits for its memo and is kept.
	rep := gw.threadRetentionRun(context.Background())
	if rep.Due != 2 || rep.Deleted != 1 || rep.ModelMemos != 0 {
		t.Fatalf("run = %+v", rep)
	}
	if threadExists(gw, principal.OwnerID, "t-short") || !threadExists(gw, principal.OwnerID, "t-long") {
		t.Fatal("wrong thread deleted")
	}
	ops := thFrames(t, a, string(protocol.TypeThreadOp))
	if len(ops) != 1 || ops[0]["op"] != protocol.ThreadOpRemove || ops[0]["id"] != "t-short" || ops[0]["reason"] != "expired" {
		t.Fatalf("ops = %v", ops)
	}
	if got := drainAll(t, plain); len(got) != 0 {
		t.Fatalf("a client without threads.v1 got %v", got)
	}

	gw.handleThreadArchived(a, &protocol.ThreadArchivedRequest{RequestID: "x"})
	got := thFrames(t, a, string(protocol.TypeThreadArchived))
	entries := got[0]["threads"].([]interface{})
	entry := entries[0].(map[string]interface{})
	if len(entries) != 1 || entry["id"] != "t-long" || entry["retention_state"] != threads.StateWaiting ||
		entry["memo_state"] != threads.MemoWaiting || entry["memo_reason"] != "no_model" ||
		entry["memo_id"] != threads.MemoID(principal.OwnerID, longKey) {
		t.Fatalf("archived entry = %v", entry)
	}

	gw.handleThreadMemos(a, &protocol.ThreadMemosRequest{RequestID: "l"})
	list := thFrames(t, a, string(protocol.TypeThreadMemos))
	memos := list[0]["memos"].([]interface{})
	if len(memos) != 2 {
		t.Fatalf("memo list = %v", list)
	}
	var deletedID string
	for _, m := range memos {
		mm := m.(map[string]interface{})
		if mm["state"] == threads.MemoDeleted {
			deletedID = mm["id"].(string)
			if mm["summary"] != nil || !strings.HasPrefix(mm["snippet"].(string), "Short conversation.") || mm["deleted_at"] == "" {
				t.Fatalf("listed memo = %v", mm)
			}
		}
	}
	gw.handleThreadMemos(a, &protocol.ThreadMemosRequest{RequestID: "q", Query: "t-short"})
	if hits := thFrames(t, a, string(protocol.TypeThreadMemos)); len(hits[0]["memos"].([]interface{})) != 1 || hits[0]["query"] != "t-short" {
		t.Fatalf("search = %v", hits)
	}
	gw.handleThreadMemoGet(a, &protocol.ThreadMemoGet{RequestID: "g", MemoID: deletedID})
	one := thFrames(t, a, string(protocol.TypeThreadMemoGet))
	if len(one) != 1 || !strings.Contains(one[0]["memo"].(map[string]interface{})["summary"].(string), "Acme note 0") {
		t.Fatalf("memo get = %v", one)
	}

	// Another principal: not found, and an empty list.
	ana := newMemberWSClient("ana", "m_ana")
	registerClient(gw, ana)
	gw.handleThreadsHello(ana, true)
	drainAll(t, ana)
	gw.handleThreadMemoGet(ana, &protocol.ThreadMemoGet{RequestID: "g", MemoID: deletedID})
	gw.handleThreadMemoDelete(ana, &protocol.ThreadMemoDelete{RequestID: "d", MemoID: deletedID})
	if errs := thFrames(t, ana, string(protocol.TypeErrorResponse)); len(errs) != 2 || errs[0]["code"] != "not_found" || errs[1]["code"] != "not_found" {
		t.Fatalf("member read the owner's memo: %v", errs)
	}
	gw.handleThreadMemos(ana, &protocol.ThreadMemosRequest{RequestID: "l"})
	if l := thFrames(t, ana, string(protocol.TypeThreadMemos)); len(l[0]["memos"].([]interface{})) != 0 {
		t.Fatalf("member memo list = %v", l)
	}

	gw.handleThreadMemoDelete(a, &protocol.ThreadMemoDelete{RequestID: "d", MemoID: deletedID})
	if d := thFrames(t, a, string(protocol.TypeThreadMemoDelete)); len(d) != 1 || d[0]["deleted"] != true {
		t.Fatalf("delete = %v", d)
	}
	gw.handleThreadMemoGet(a, &protocol.ThreadMemoGet{RequestID: "g2", MemoID: deletedID})
	if errs := thFrames(t, a, string(protocol.TypeErrorResponse)); len(errs) != 1 || errs[0]["code"] != "not_found" {
		t.Fatalf("deleted memo still readable: %v", errs)
	}
	gw.handleThreadMemoGet(a, &protocol.ThreadMemoGet{RequestID: "g3", MemoID: "../x"})
	if errs := thFrames(t, a, string(protocol.TypeErrorResponse)); len(errs) != 1 || errs[0]["code"] != "invalid_request" {
		t.Fatalf("bad id: %v", errs)
	}

	gw.handleThreadSettings(a, &protocol.ThreadSettingsRequest{RequestID: "s"})
	if s := thFrames(t, a, string(protocol.TypeThreadSettings)); s[0]["pruning"] != threads.PruningMemoFirst {
		t.Fatalf("settings = %v", s)
	}
}

// The owner's model memos stop at threads.memo_daily_usd (checked before
// every call); a member's are charged to the member's ledger and refused
// over budget, and a refused memo deletes nothing.
func TestThreadMemos_OwnerCapAndMemberLedger(t *testing.T) {
	gw, store, router := newTestGatewayWithRouter(t)
	mock := ai.NewMockProvider("testprov")
	var resps []ai.MockResponse
	for i := 0; i < 20; i++ {
		resps = append(resps, ai.MockResponse{Content: "Summary of the Acme notes.", Usage: ai.Usage{PromptTokens: tenCents}})
	}
	mock.SetResponses(resps)
	router.RegisterProvider("testprov", mock)
	root := enableTestMembers(t, gw, "m_ana")
	gw.logger = newTestLogger()
	capUSD := 0.15
	gw.config.Threads.MemoDailyUSD = &capUSD

	a := threadClient(t, gw, "a", "aegis-mac")
	ana := newMemberWSClient("ana", "m_ana")
	registerClient(gw, ana)
	gw.handleThreadsHello(ana, true)
	for i := 1; i <= 3; i++ {
		memoThread(t, gw, store, a, fmt.Sprintf("t-%d", i), 4, 10-i)
	}
	memoThread(t, gw, store, ana, "t-m", 4, 0)

	rep := gw.threadRetentionRun(context.Background())
	if rep.Deleted != 3 || rep.ModelMemos != 3 {
		t.Fatalf("run = %+v", rep)
	}
	// $0.10 a call: t-1 ($0.10) and t-2 ($0.20, admitted below the cap)
	// are summarised; t-3 meets the cap and is kept.
	if threadExists(gw, principal.OwnerID, "t-1") || threadExists(gw, principal.OwnerID, "t-2") || !threadExists(gw, principal.OwnerID, "t-3") {
		t.Fatal("owner cap not applied")
	}
	m3, _ := gw.threadSvc().store.MemoFor(context.Background(), principal.OwnerID, mustThread(t, gw, principal.OwnerID, "t-3").SessionKey)
	if m3.State != threads.MemoWaiting || m3.Reason != "daily_cap" {
		t.Fatalf("t-3 memo = %+v", m3)
	}
	spent, _ := gw.threadSvc().store.MemoSpend(context.Background(), principal.OwnerID, memoDay(time.Now()))
	if !near(spent, 0.20) {
		t.Fatalf("owner memo spend = %v", spent)
	}
	// The member's memo went to the member's ledger, not the owner's cap.
	if threadExists(gw, "m_ana", "t-m") || !near(memberDaySpend(t, gw, "m_ana"), 0.10) {
		t.Fatalf("member memo: exists=%v spend=%v", threadExists(gw, "m_ana", "t-m"), memberDaySpend(t, gw, "m_ana"))
	}

	// Over budget: refused, nothing deleted.
	setTestMemberLimits(t, root, "m_ana", members.Limits{DailyUSD: 0.10})
	memoThread(t, gw, store, ana, "t-m2", 4, 0)
	before := len(mock.GetCalls())
	gw.threadRetentionRun(context.Background())
	if !threadExists(gw, "m_ana", "t-m2") || len(mock.GetCalls()) != before {
		t.Fatalf("over-budget member memo: exists=%v calls %d -> %d", threadExists(gw, "m_ana", "t-m2"), before, len(mock.GetCalls()))
	}
	mm, _ := gw.threadSvc().store.MemoFor(context.Background(), "m_ana", mustThread(t, gw, "m_ana", "t-m2").SessionKey)
	if mm.State != threads.MemoWaiting || mm.Reason != "over_budget" {
		t.Fatalf("over-budget memo = %+v", mm)
	}
	// The summariser saw a neutral prompt: no system prompt, the
	// transcript fenced as data.
	call := mock.GetCalls()[0].Request
	if len(call.Messages) != 1 || call.Messages[0].Role != "user" || !strings.Contains(call.Messages[0].Content, "<<<") ||
		!strings.HasPrefix(call.Messages[0].Content, threads.MemoSystemPrompt) {
		t.Fatalf("summariser request = %+v", call.Messages)
	}
}

func mustThread(t *testing.T, gw *Gateway, who, id string) threads.Thread {
	t.Helper()
	th, err := gw.threadSvc().store.Get(context.Background(), who, id)
	if err != nil {
		t.Fatalf("thread %s/%s: %v", who, id, err)
	}
	return th
}
