package gateway

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/shared"
)

// drainFrames returns every frame queued for c.
func drainFrames(t *testing.T, c *Client) []map[string]interface{} {
	t.Helper()
	var out []map[string]interface{}
	for {
		select {
		case raw := <-c.Send:
			var m map[string]interface{}
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			out = append(out, m)
		default:
			return out
		}
	}
}

func framesOfType(frames []map[string]interface{}, typ string) []map[string]interface{} {
	var out []map[string]interface{}
	for _, f := range frames {
		if f["type"] == typ {
			out = append(out, f)
		}
	}
	return out
}

var householdFrameTypes = []string{"shared_items", "shared_item", "shared_result", "shared_changed", "relay_notice", "relay_mutes"}

func noHouseholdFrames(t *testing.T, who string, frames []map[string]interface{}) {
	t.Helper()
	for _, typ := range householdFrameTypes {
		if n := len(framesOfType(frames, typ)); n > 0 {
			t.Fatalf("%s got %d %s frames", who, n, typ)
		}
	}
}

func addClient(gw *Gateway, c *Client) {
	gw.ws.ClientMu.Lock()
	gw.ws.Clients[c.ID] = c
	gw.ws.ClientMu.Unlock()
}

// shared.v1 without members: not accepted, nothing sent but a not_allowed
// answer to a request, nothing created.
func TestSharedV1WithoutMembers(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	root := t.TempDir()
	gw.members = members.NewStore(root)
	gw.household = gw.initHousehold(newTestLogger())
	o := newTestWSClient("o")
	addClient(gw, o)
	gw.handleClientHello(o, &protocol.ClientHello{Client: "app", Capabilities: []string{protocol.CapabilitySharedV1}})
	gw.handleSharedList(o, &protocol.SharedList{RequestID: "r"})
	if o.SharedCapable() {
		t.Fatal("shared.v1 accepted without members")
	}
	frames := drainFrames(t, o)
	if len(frames) != 1 || frames[0]["type"] != "shared_result" || frames[0]["code"] != "not_allowed" || frames[0]["request_id"] != "r" {
		t.Fatalf("request without members: %v", frames)
	}
	if _, err := os.Stat(members.Dir(root)); !os.IsNotExist(err) {
		t.Fatal("members directory created")
	}
}

// The frames: accepted only for principals who may share, the first list
// after the hello, scoped change notices, delete rules, relay notices; a
// client that did not declare shared.v1 gets none of them.
func TestSharedV1Frames(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	root := enableTestMembers(t, gw, "m_ana", "m_bo")
	f, _ := members.Load(members.Path(root))
	_ = f.SetSharing("m_ana", true)
	writeRegistry(t, root, f)
	gw.household = gw.initHousehold(newTestLogger())
	t.Cleanup(gw.household.Close)

	a := newMemberWSClient("a", "m_ana")
	b := newMemberWSClient("b", "m_bo") // sharing off
	o := newTestWSClient("o")
	legacy := newTestWSClient("legacy")
	for _, c := range []*Client{a, b, o, legacy} {
		addClient(gw, c)
	}
	for _, c := range []*Client{a, b, o} {
		gw.handleClientHello(c, &protocol.ClientHello{Client: "app", Capabilities: []string{protocol.CapabilitySharedV1}})
	}
	gw.handleClientHello(legacy, &protocol.ClientHello{Client: "app"})
	if !a.SharedCapable() || b.SharedCapable() || !o.SharedCapable() || legacy.SharedCapable() {
		t.Fatalf("capable: a=%v b=%v o=%v legacy=%v", a.SharedCapable(), b.SharedCapable(), o.SharedCapable(), legacy.SharedCapable())
	}
	if items := framesOfType(drainFrames(t, a), "shared_items"); len(items) != 1 || items[0]["request_id"] != "" {
		t.Fatalf("a's first frames: %v", items)
	}
	noHouseholdFrames(t, "member with sharing off", drainFrames(t, b))
	drainFrames(t, o)
	noHouseholdFrames(t, "legacy client", drainFrames(t, legacy))

	// The owner shares a note with Ana: Ana and the owner hear of it, Bo
	// and the legacy client do not.
	osv, _ := gw.household.For(principal.Owner)
	v, err := osv.Create(turnCtx(principal.Owner, true), shared.NewItem{Kind: shared.KindNote, Title: "for ana", Audience: []string{"m_ana"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []*Client{a, o} {
		ch := framesOfType(drainFrames(t, c), "shared_changed")
		if len(ch) != 1 || ch[0]["item_id"] != v.ID || ch[0]["change"] != "created" {
			t.Fatalf("%s: shared_changed %v", c.ID, ch)
		}
	}
	noHouseholdFrames(t, "bo", drainFrames(t, b))
	noHouseholdFrames(t, "legacy", drainFrames(t, legacy))

	// Ana lists and gets it; she may not delete the owner's item.
	gw.handleSharedList(a, &protocol.SharedList{RequestID: "l1"})
	gw.handleSharedGet(a, &protocol.SharedGet{RequestID: "g1", ItemID: v.ID})
	gw.handleSharedDelete(a, &protocol.SharedDelete{RequestID: "d1", ItemID: v.ID})
	frames := drainFrames(t, a)
	if items := framesOfType(frames, "shared_items"); len(items) != 1 || len(items[0]["items"].([]interface{})) != 1 {
		t.Fatalf("list: %v", items)
	}
	if it := framesOfType(frames, "shared_item"); len(it) != 1 || !strings.Contains(mustJSON(t, it[0]), `"author_name":"the owner"`) {
		t.Fatalf("get: %v", it)
	}
	if res := framesOfType(frames, "shared_result"); len(res) != 1 || res[0]["ok"] != false || res[0]["code"] != "not_allowed" {
		t.Fatalf("member delete of the owner's item: %v", res)
	}
	// Bo's requests are refused (he declared shared.v1, sharing is off).
	gw.handleSharedGet(b, &protocol.SharedGet{RequestID: "g2", ItemID: v.ID})
	if res := drainFrames(t, b); len(res) != 1 || res[0]["type"] != "shared_result" || res[0]["code"] != "not_allowed" {
		t.Fatalf("bo's request: %v", res)
	}
	// The owner deletes it.
	gw.handleSharedDelete(o, &protocol.SharedDelete{RequestID: "d2", ItemID: v.ID})
	if res := framesOfType(drainFrames(t, o), "shared_result"); len(res) != 1 || res[0]["ok"] != true {
		t.Fatalf("owner delete: %v", res)
	}
	if ch := framesOfType(drainFrames(t, a), "shared_changed"); len(ch) != 1 || ch[0]["change"] != "deleted" {
		t.Fatalf("delete notice: %v", ch)
	}

	// A relay notice reaches Ana's shared.v1 connection only.
	if !gw.relayReachable(principal.Owner) || gw.relayReachable(mustMember(t, "m_bo")) {
		t.Fatal("reachability")
	}
	n, err := gw.deliverRelay(context.Background(), mustMember(t, "m_ana"), relayNotice{From: "owner", FromName: "the owner", Agent: "Rex", Text: "dinner at 7", At: time.Now()})
	if err != nil || n != 1 {
		t.Fatalf("deliver: %d %v", n, err)
	}
	rn := framesOfType(drainFrames(t, a), "relay_notice")
	if len(rn) != 1 || rn[0]["text"] != "dinner at 7" || rn[0]["from_name"] != "the owner" || rn[0]["from"] != "owner" {
		t.Fatalf("relay_notice: %v", rn)
	}
	noHouseholdFrames(t, "legacy", drainFrames(t, legacy))

	// Sharing turned off: Ana's connection stops receiving at once.
	f, _ = members.Load(members.Path(root))
	_ = f.SetSharing("m_ana", false)
	writeRegistry(t, root, f)
	if _, err := osv.Create(turnCtx(principal.Owner, true), shared.NewItem{Kind: shared.KindNote, Title: "x"}); err != nil {
		t.Fatal(err)
	}
	gw.handleSharedList(a, &protocol.SharedList{RequestID: "l2"})
	frames = drainFrames(t, a)
	if len(frames) != 1 || frames[0]["type"] != "shared_result" || frames[0]["code"] != "not_allowed" {
		t.Fatalf("ana after sharing off: %v", frames)
	}
}

func mustJSON(t *testing.T, v interface{}) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
