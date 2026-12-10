package gateway

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/media"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/threads"
)

// Phase 2: paged history and catch-up over thread_history.

func thHistory(t *testing.T, gw *Gateway, c *Client, req *protocol.ThreadHistoryRequest) map[string]interface{} {
	t.Helper()
	gw.handleThreadHistory(c, req)
	got := thFrames(t, c, "")
	if len(got) != 1 {
		t.Fatalf("history answer = %v", got)
	}
	return got[0]
}

func msgIDs(h map[string]interface{}) []string {
	var out []string
	for _, m := range h["messages"].([]interface{}) {
		out = append(out, m.(map[string]interface{})["id"].(string))
	}
	return out
}

func TestThreadHistory_PagesResetAndArchived(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	c := threadClient(t, gw, "a", "aegis-mac")
	update(gw, c, "c", "create", &protocol.ThreadSpec{ID: "t-h", Title: "H"})
	drainAll(t, c)
	th, _ := gw.threadSvc().store.Get(context.Background(), principal.OwnerID, "t-h")
	var ids []string
	for i, text := range []string{"one", "two", "three", "four", "five"} {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		m, err := store.AddMessage(th.SessionKey, role, text, nil)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, m.ID)
	}
	if _, err := store.AddMessage(th.SessionKey, "system", "never sent", nil); err != nil {
		t.Fatal(err)
	}

	h := thHistory(t, gw, c, &protocol.ThreadHistoryRequest{RequestID: "h1", ThreadID: "t-h", Limit: 2})
	if strings.Join(msgIDs(h), ",") != strings.Join(ids[3:], ",") || h["has_more"] != true || h["reset"] != false {
		t.Fatalf("newest page = %v", h)
	}
	if h["request_id"] != "h1" || h["epoch"] != float64(0) || h["archived"] != false {
		t.Fatalf("envelope = %v", h)
	}
	epoch := int64(0)
	h = thHistory(t, gw, c, &protocol.ThreadHistoryRequest{RequestID: "h2", ThreadID: "t-h", Before: ids[3], Epoch: &epoch, Limit: 10})
	if strings.Join(msgIDs(h), ",") != strings.Join(ids[:3], ",") || h["has_more"] != false {
		t.Fatalf("older page = %v", msgIDs(h))
	}
	h = thHistory(t, gw, c, &protocol.ThreadHistoryRequest{RequestID: "h3", ThreadID: "t-h", After: ids[1], Epoch: &epoch})
	if strings.Join(msgIDs(h), ",") != strings.Join(ids[2:], ",") {
		t.Fatalf("catch-up = %v", msgIDs(h))
	}

	// /reset: the epoch moves; a cursor of the old epoch gets reset.
	if err := store.ClearSessionMessages(th.SessionKey); err != nil {
		t.Fatal(err)
	}
	drainAll(t, c)
	m, _ := store.AddMessage(th.SessionKey, "user", "fresh", nil)
	h = thHistory(t, gw, c, &protocol.ThreadHistoryRequest{RequestID: "h4", ThreadID: "t-h", After: ids[4], Epoch: &epoch})
	if h["reset"] != true || h["epoch"] != float64(1) || strings.Join(msgIDs(h), ",") != m.ID {
		t.Fatalf("after reset = %v", h)
	}
	// A cursor whose message is gone resets too, even without an epoch.
	h = thHistory(t, gw, c, &protocol.ThreadHistoryRequest{RequestID: "h5", ThreadID: "t-h", Before: ids[0]})
	if h["reset"] != true {
		t.Fatalf("gone anchor = %v", h)
	}
	if errs := func() []map[string]interface{} {
		gw.handleThreadHistory(c, &protocol.ThreadHistoryRequest{RequestID: "h6", ThreadID: "t-h", Before: "a", After: "b"})
		return thFrames(t, c, string(protocol.TypeErrorResponse))
	}(); len(errs) != 1 || errs[0]["code"] != "invalid_request" {
		t.Fatalf("both cursors = %v", errs)
	}

	// Archived threads stay readable (hydration and read-only open).
	update(gw, c, "ar", "archive", &protocol.ThreadSpec{ID: "t-h"})
	drainAll(t, c)
	h = thHistory(t, gw, c, &protocol.ThreadHistoryRequest{RequestID: "h7", ThreadID: "t-h"})
	if h["archived"] != true || len(msgIDs(h)) != 1 {
		t.Fatalf("archived history = %v", h)
	}
	gw.handleThreadMessageGet(c, &protocol.ThreadMessageGet{RequestID: "g", ThreadID: "t-h", MessageID: m.ID})
	got := thFrames(t, c, string(protocol.TypeThreadMessageGet))
	if len(got) != 1 || got[0]["message"].(map[string]interface{})["content"] != "fresh" {
		t.Fatalf("message get = %v", got)
	}
}

// Media ids come back only to readers who may fetch them.
func TestThreadHistory_MediaVisibility(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	enableTestMembers(t, gw, "m_ana")
	owner := threadClient(t, gw, "o", "aegis-mac")
	ana := newMemberWSClient("ana", "m_ana")
	registerClient(gw, ana)
	gw.handleThreadsHello(ana, true)
	update(gw, owner, "c", "create", &protocol.ThreadSpec{ID: "t-pic", Title: "P"})
	update(gw, ana, "c", "create", &protocol.ThreadSpec{ID: "t-pic", Title: "P"})
	drainAll(t, owner)
	drainAll(t, ana)
	id := media.IDOf([]byte("synthetic picture"))
	md := map[string]string{threads.MetadataMediaIDs: id}
	for _, p := range []string{principal.OwnerID, "m_ana"} {
		th, err := gw.threadSvc().store.Get(context.Background(), p, "t-pic")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.AddMessage(th.SessionKey, "user", "[Photo] look", md); err != nil {
			t.Fatal(err)
		}
	}
	h := thHistory(t, gw, owner, &protocol.ThreadHistoryRequest{RequestID: "o", ThreadID: "t-pic"})
	first := h["messages"].([]interface{})[0].(map[string]interface{})
	if pics, _ := first["media"].([]interface{}); len(pics) != 1 {
		t.Fatalf("owner media = %v", first)
	}
	h = thHistory(t, gw, ana, &protocol.ThreadHistoryRequest{RequestID: "a", ThreadID: "t-pic"})
	first = h["messages"].([]interface{})[0].(map[string]interface{})
	if _, has := first["media"]; has {
		t.Fatalf("member got a media id not recorded for them: %v", first)
	}
}

func TestThreadArchived_SearchScopedToPrincipal(t *testing.T) {
	gw, store := newTestGatewayWithSessions(t)
	enableTestMembers(t, gw, "m_ana")
	owner := threadClient(t, gw, "o", "aegis-mac")
	ana := newMemberWSClient("ana", "m_ana")
	registerClient(gw, ana)
	gw.handleThreadsHello(ana, true)
	for _, c := range []*Client{owner, ana} {
		update(gw, c, "c", "create", &protocol.ThreadSpec{ID: "t-s", Title: "Rollout"})
		th, _ := gw.threadSvc().store.Get(context.Background(), c.TurnPrincipal().ID, "t-s")
		if _, err := store.AddMessage(th.SessionKey, "user", "the canary job A for "+c.TurnPrincipal().ID, nil); err != nil {
			t.Fatal(err)
		}
		update(gw, c, "a", "archive", &protocol.ThreadSpec{ID: "t-s"})
		drainAll(t, c)
	}
	gw.handleThreadArchived(ana, &protocol.ThreadArchivedRequest{RequestID: "q", Query: "canary"})
	got := thFrames(t, ana, string(protocol.TypeThreadArchived))
	list := got[0]["threads"].([]interface{})
	if len(list) != 1 {
		t.Fatalf("member search = %v", got)
	}
	if snip := list[0].(map[string]interface{})["snippet"].(string); !strings.Contains(snip, "m_ana") || strings.Contains(snip, "owner") {
		t.Fatalf("member snippet = %q", snip)
	}
}
