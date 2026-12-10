package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"conduit/internal/auth"
	"conduit/internal/config"
	"conduit/internal/database"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/shared"
	"conduit/internal/tools"
	"conduit/internal/tools/types"
)

// Members client wire additions: relay_mutes, sender handles, not_allowed
// refusals, gateway_info re-sends and read_only's widget_id.

// wireEdit loads the registry, applies edit, saves it and moves its mtime
// on, as a `conduit member ...` command in another process would.
func wireEdit(t *testing.T, root string, edit func(f *members.File)) {
	t.Helper()
	f, err := members.Load(members.Path(root))
	if err != nil {
		t.Fatal(err)
	}
	edit(f)
	if err := members.Save(members.Path(root), f); err != nil {
		t.Fatal(err)
	}
	bumpRegistry(t, root)
}

// wireTicks runs the member watcher's household step n times.
func wireTicks(gw *Gateway, n int) {
	for i := 0; i < n; i++ {
		gw.checkClientWire()
	}
}

// wireGateway is a gateway with members ids (sharing on for those in
// sharing) and a household.
func wireGateway(t *testing.T, sharing map[string]bool, ids ...string) (*Gateway, string) {
	t.Helper()
	gw, _ := newTestGatewayWithSessions(t)
	root := enableTestMembers(t, gw, ids...)
	wireEdit(t, root, func(f *members.File) {
		for id, on := range sharing {
			if err := f.SetSharing(id, on); err != nil {
				t.Fatal(err)
			}
		}
	})
	gw.household = gw.initHousehold(newTestLogger())
	t.Cleanup(gw.household.Close)
	return gw, root
}

// connect registers c, sends it its gateway_info as a connection does, and
// sends its hello with shared.v1 when declared.
func wireConnect(t *testing.T, gw *Gateway, c *Client, declared bool) {
	t.Helper()
	c.Send = make(chan []byte, 128)
	addClient(gw, c)
	gw.sendGatewayInfo(c)
	caps := []string{}
	if declared {
		caps = append(caps, protocol.CapabilitySharedV1)
	}
	gw.handleClientHello(c, &protocol.ClientHello{Client: "app", Capabilities: caps})
}

func frameTypes(frames []map[string]interface{}) []string {
	var out []string
	for _, f := range frames {
		out = append(out, f["type"].(string))
	}
	return out
}

// Handles: s_ and 16 hex digits, stable per (recipient, sender), different
// for another recipient or sender, and a different key gives different
// handles.
func TestSenderHandle(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	h := senderHandle(key, "m_ana", "m_bo")
	if !isSenderHandle(h) || len(h) != 2+handleHexLen || strings.Contains(h, "bo") {
		t.Fatalf("handle %q", h)
	}
	if h != senderHandle(key, "m_ana", "m_bo") {
		t.Fatal("not stable")
	}
	if h == senderHandle(key, "m_cy", "m_bo") || h == senderHandle(key, "m_ana", "m_cy") {
		t.Fatal("handle comparable across recipients or senders")
	}
	if h == senderHandle([]byte("another key"), "m_ana", "m_bo") {
		t.Fatal("handle does not depend on the key")
	}
	// recipient||sender boundaries cannot be shifted.
	if senderHandle(key, "m_a", "nam_bo") == senderHandle(key, "m_an", "am_bo") {
		t.Fatal("ambiguous input")
	}
	for _, bad := range []string{"member", "m_bo", "s_", "s_3f9a1c2b7d", "s_3F9A1C2B7D3F9A1C", "s_3f9a1c2b7d3f9a1cx", "x_3f9a1c2b7d3f9a1c"} {
		if isSenderHandle(bad) {
			t.Errorf("%q taken for a handle", bad)
		}
	}
}

// The handle key is derived from the token secret: the same secret gives
// the same handles after a restart; without auth the key is random.
func TestHandleKeyFromTokenSecret(t *testing.T) {
	gw, _ := wireGateway(t, map[string]bool{"m_ana": true}, "m_ana")
	ts := auth.NewTokenStorage(nil, "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff")
	gw.auth = &AuthService{AuthStorage: ts}
	h1 := gw.initHousehold(newTestLogger())
	h2 := gw.initHousehold(newTestLogger())
	t.Cleanup(h1.Close)
	t.Cleanup(h2.Close)
	if !bytes.Equal(h1.handleKey, ts.DeriveKey(handleKeyPurpose)) || !bytes.Equal(h1.handleKey, h2.handleKey) {
		t.Fatal("handle key is not the derived token-secret key")
	}
	if bytes.Equal(newHousehold(nil, nil, nil).handleKey, newHousehold(nil, nil, nil).handleKey) {
		t.Fatal("fallback key is not random")
	}
}

// Names hidden: relay_notice.from is the recipient's own handle for the
// sender, never "member" or the id; it differs between recipients; the
// recipient mutes by it from the client (relay_mutes to all of their
// connections, then shared_result), another recipient cannot use it; the
// Relay tool lists, unmutes and mutes by it (relay_mutes each time); the
// stored mute is by principal id and suppresses the sender's relays.
func TestRelayHandlesAndMutes(t *testing.T) {
	gw, root := wireGateway(t, map[string]bool{"m_ana": true, "m_bo": true, "m_cy": true}, "m_ana", "m_bo", "m_cy")
	wireEdit(t, root, func(f *members.File) { _ = f.SetHouseholdSwitch("member_names_visible", false) })
	a, a2, c := newMemberWSClient("a", "m_ana"), newMemberWSClient("a2", "m_ana"), newMemberWSClient("c", "m_cy")
	for _, cl := range []*Client{a, a2, c} {
		wireConnect(t, gw, cl, true)
		drainFrames(t, cl)
	}
	ana, bo, cy := mustMember(t, "m_ana"), mustMember(t, "m_bo"), mustMember(t, "m_cy")
	notice := func(to principal.Principal, cl *Client) map[string]interface{} {
		t.Helper()
		if _, err := gw.deliverRelay(context.Background(), to, relayNotice{From: "m_bo", FromName: "x", Agent: "Rex", Text: "hi", At: time.Now()}); err != nil {
			t.Fatal(err)
		}
		rn := framesOfType(drainFrames(t, cl), "relay_notice")
		if len(rn) != 1 {
			t.Fatalf("notices: %v", rn)
		}
		return rn[0]
	}
	nA, nC := notice(ana, a), notice(cy, c)
	drainFrames(t, a2)
	fromA, fromC := nA["from"].(string), nC["from"].(string)
	if !isSenderHandle(fromA) || !isSenderHandle(fromC) || fromA == fromC {
		t.Fatalf("from: %q %q", fromA, fromC)
	}
	if nA["from_name"] != "a household member" || strings.Contains(mustJSON(t, nA), "m_bo") {
		t.Fatalf("notice names Bo: %v", nA)
	}
	if again := notice(ana, a); again["from"] != fromA {
		t.Fatal("handle not stable")
	}
	drainFrames(t, a2)

	// Ana mutes by the handle from her client.
	gw.handleRelayMute(a, &protocol.RelayMute{RequestID: "m1", Sender: fromA, Muted: true})
	// mustJSON re-encodes a decoded frame, so keys come out sorted.
	want := `"mutes":[{"name":"a household member","sender":"` + fromA + `"}]`
	fa := drainFrames(t, a)
	if got := frameTypes(fa); len(got) != 2 || got[0] != "relay_mutes" || got[1] != "shared_result" {
		t.Fatalf("a's frames after mute: %v", got)
	}
	if !strings.Contains(mustJSON(t, fa[0]), want) || fa[1]["ok"] != true || fa[1]["request_id"] != "m1" {
		t.Fatalf("mute frames: %v", fa)
	}
	if fa2 := drainFrames(t, a2); len(fa2) != 1 || !strings.Contains(mustJSON(t, fa2[0]), want) {
		t.Fatalf("a's other device: %v", fa2)
	}
	if fc := drainFrames(t, c); len(fc) != 0 {
		t.Fatalf("cy got %v", fc)
	}
	if m, _ := gw.household.muted(context.Background(), ana, bo); !m {
		t.Fatal("mute not stored by principal id")
	}
	// Ana's handle means nothing to Cy.
	gw.handleRelayMute(c, &protocol.RelayMute{RequestID: "m2", Sender: fromA, Muted: true})
	if res := framesOfType(drainFrames(t, c), "shared_result"); len(res) != 1 || res[0]["code"] != "not_found" {
		t.Fatalf("cy muting by ana's handle: %v", res)
	}
	// A raw member id is no way round the hidden names.
	gw.handleRelayMute(c, &protocol.RelayMute{RequestID: "m3", Sender: "m_bo", Muted: true})
	if res := framesOfType(drainFrames(t, c), "shared_result"); len(res) != 1 || res[0]["code"] != "not_found" {
		t.Fatalf("cy muting by id: %v", res)
	}

	// The Relay tool shows and takes the same handle.
	r := tools.NewRegistry(config.ToolsConfig{EnabledTools: []string{"Relay"}})
	r.SetServices(&types.ToolServices{Household: gw.household})
	engine := tools.NewExecutionEngine(r, 3, 30*time.Second, 10)
	actx := turnCtx(ana, true)
	call := func(args map[string]interface{}) string {
		out, _ := engine.ExecuteForModel(actx, "Relay", args)
		return out
	}
	if out := call(map[string]interface{}{"action": "mutes"}); !strings.Contains(out, fromA) || strings.Contains(out, "m_bo") {
		t.Fatalf("tool mutes: %s", out)
	}
	if out := call(map[string]interface{}{"action": "unmute", "who": fromA}); !strings.Contains(out, "Unmuted") {
		t.Fatalf("tool unmute: %s", out)
	}
	for _, cl := range []*Client{a, a2} {
		if fr := drainFrames(t, cl); len(fr) != 1 || !strings.Contains(mustJSON(t, fr[0]), `"mutes":[]`) {
			t.Fatalf("%s after tool unmute: %v", cl.ID, fr)
		}
	}
	if out := call(map[string]interface{}{"action": "mute", "who": fromA}); !strings.Contains(out, "Muted") {
		t.Fatalf("tool mute: %s", out)
	}
	if fr := framesOfType(drainFrames(t, a), "relay_mutes"); len(fr) != 1 || !strings.Contains(mustJSON(t, fr[0]), want) {
		t.Fatalf("after tool mute: %v", fr)
	}
	drainFrames(t, a2)

	// With names shown again Bo may relay to Ana, but she muted him.
	wireEdit(t, root, func(f *members.File) { _ = f.SetHouseholdSwitch("member_names_visible", true) })
	gw.household.approvals = &fakeApprovals{}
	_, relay := gw.household.For(bo)
	if _, err := relay.Send(turnCtx(bo, true), "m_ana", "hello"); err != errRelayMuted {
		t.Fatalf("send to a muting recipient: %v", err)
	}
}

// relay_mutes follows shared_items in the hello answer and is never null;
// a connection that may not share is sent neither.
func TestRelayMutesAtHello(t *testing.T) {
	gw, _ := wireGateway(t, map[string]bool{"m_ana": true}, "m_ana", "m_bo")
	a, b := newMemberWSClient("a", "m_ana"), newMemberWSClient("b", "m_bo")
	wireConnect(t, gw, a, true)
	wireConnect(t, gw, b, true)
	fa := drainFrames(t, a)
	if got := frameTypes(fa); strings.Join(got, ",") != "gateway_info,shared_items,relay_mutes" {
		t.Fatalf("a's frames: %v", got)
	}
	raw, _ := json.Marshal(fa[2])
	if !strings.Contains(string(raw), `"mutes":[]`) {
		t.Fatalf("relay_mutes: %s", raw)
	}
	if got := frameTypes(drainFrames(t, b)); strings.Join(got, ",") != "gateway_info" {
		t.Fatalf("b (sharing off) got %v", got)
	}
}

// A connection that declared shared.v1 but may not share is answered
// not_allowed with its request_id; one that never declared it is answered
// nothing at all, as before.
func TestSharedNotAllowedVersusSilence(t *testing.T) {
	gw, _ := wireGateway(t, map[string]bool{"m_ana": true}, "m_ana", "m_bo")
	b := newMemberWSClient("b", "m_bo") // sharing off, declared
	legacy := newMemberWSClient("legacy", "m_ana")
	ownerLegacy := newTestWSClient("ol")
	wireConnect(t, gw, b, true)
	wireConnect(t, gw, legacy, false)
	wireConnect(t, gw, ownerLegacy, false)
	for _, c := range []*Client{b, legacy, ownerLegacy} {
		drainFrames(t, c)
	}
	send := func(c *Client) {
		gw.handleSharedList(c, &protocol.SharedList{RequestID: "r1"})
		gw.handleSharedGet(c, &protocol.SharedGet{RequestID: "r2", ItemID: "sh_x"})
		gw.handleSharedDelete(c, &protocol.SharedDelete{RequestID: "r3", ItemID: "sh_x"})
		gw.handleRelayMute(c, &protocol.RelayMute{RequestID: "r4", Sender: "owner", Muted: true})
	}
	send(b)
	res := drainFrames(t, b)
	if len(res) != 4 {
		t.Fatalf("refusals: %v", res)
	}
	for i, f := range res {
		if f["type"] != "shared_result" || f["ok"] != false || f["code"] != "not_allowed" || f["request_id"] != []string{"r1", "r2", "r3", "r4"}[i] {
			t.Fatalf("refusal %d: %v", i, f)
		}
	}
	for _, c := range []*Client{legacy, ownerLegacy} {
		send(c)
		if fr := drainFrames(t, c); len(fr) != 0 {
			t.Fatalf("%s (never declared shared.v1) got %v", c.ID, fr)
		}
	}
	if sharedErrorCode(errAmbiguous) != "invalid_request" {
		t.Fatal("an ambiguous name is the request's fault")
	}
}

// gateway_info is sent again exactly once per change of what a member may
// use (a burst of registry writes included), only to that member's
// connections, and never for changes that are not features (a rename, a
// guest's expiry coming closer). A declared connection whose sharing turns
// on is started after it, one whose sharing turns off stopped.
func TestGatewayInfoResend(t *testing.T) {
	gw, root := wireGateway(t, map[string]bool{"m_bo": true}, "m_ana", "m_bo")
	a, a2, b := newMemberWSClient("a", "m_ana"), newMemberWSClient("a2", "m_ana"), newMemberWSClient("b", "m_bo")
	owner, legacy := newTestWSClient("o"), newTestWSClient("ol")
	wireConnect(t, gw, a, true)
	wireConnect(t, gw, a2, false)
	wireConnect(t, gw, b, true)
	wireConnect(t, gw, owner, true)
	wireConnect(t, gw, legacy, false)
	all := []*Client{a, a2, b, owner, legacy}
	drainAll := func() map[string][]map[string]interface{} {
		out := map[string][]map[string]interface{}{}
		for _, c := range all {
			out[c.ID] = drainFrames(t, c)
		}
		return out
	}
	drainAll()
	wireTicks(gw, 3)
	for id, fr := range drainAll() {
		if len(fr) != 0 {
			t.Fatalf("%s got %v with nothing changed", id, frameTypes(fr))
		}
	}

	// A burst: sharing on for Ana, then her memory, across two ticks.
	wireEdit(t, root, func(f *members.File) { _ = f.SetSharing("m_ana", true) })
	wireTicks(gw, 1)
	wireEdit(t, root, func(f *members.File) { _ = f.SetMemory("m_ana", true) })
	wireTicks(gw, 1)
	if fr := drainAll(); len(fr["a"])+len(fr["a2"]) != 0 {
		t.Fatalf("sent before the registry settled: %v %v", frameTypes(fr["a"]), frameTypes(fr["a2"]))
	}
	wireTicks(gw, 3)
	fr := drainAll()
	if got := strings.Join(frameTypes(fr["a"]), ","); got != "gateway_info,shared_items,relay_mutes" {
		t.Fatalf("a after sharing on: %s", got)
	}
	if !strings.Contains(mustJSON(t, fr["a"][0]), `"shared_space":true`) || !a.SharedCapable() {
		t.Fatalf("a's gateway_info: %v", fr["a"][0])
	}
	if got := strings.Join(frameTypes(fr["a2"]), ","); got != "gateway_info" {
		t.Fatalf("a2 (no shared.v1) after sharing on: %s", got)
	}
	for _, id := range []string{"b", "o", "ol"} {
		if len(fr[id]) != 0 {
			t.Fatalf("unaffected %s got %v", id, frameTypes(fr[id]))
		}
	}

	// Not features: a rename, and time passing towards an expiry.
	wireEdit(t, root, func(f *members.File) {
		for i := range f.Members {
			if f.Members[i].ID == "m_ana" {
				f.Members[i].DisplayName = "Anna"
			}
		}
	})
	gw.members.SetClock(func() time.Time { return time.Now().Add(time.Hour) })
	wireTicks(gw, 3)
	for id, f := range drainAll() {
		if len(f) != 0 {
			t.Fatalf("%s got %v for a change that is not a feature", id, frameTypes(f))
		}
	}

	// Sharing off: one gateway_info, and the household frames stop.
	wireEdit(t, root, func(f *members.File) { _ = f.SetSharing("m_ana", false) })
	wireTicks(gw, 2)
	fr = drainAll()
	if got := strings.Join(frameTypes(fr["a"]), ","); got != "gateway_info" || a.SharedCapable() {
		t.Fatalf("a after sharing off: %s", got)
	}
	gw.handleSharedList(a, &protocol.SharedList{RequestID: "x"})
	if res := framesOfType(drainFrames(t, a), "shared_result"); len(res) != 1 || res[0]["code"] != "not_allowed" {
		t.Fatalf("a's request after sharing off: %v", res)
	}
}

// The owner's shared.v1 connection is sent gateway_info again when the
// household appears (then started: shared_items, relay_mutes) and when it
// goes; an owner connection that did not declare shared.v1 never is.
func TestGatewayInfoOwnerHousehold(t *testing.T) {
	gw, _ := newTestGatewayWithSessions(t)
	root := t.TempDir()
	gw.members = members.NewStore(root)
	gw.household = gw.initHousehold(newTestLogger())
	t.Cleanup(gw.household.Close)
	o, legacy := newTestWSClient("o"), newTestWSClient("ol")
	wireConnect(t, gw, o, true)
	wireConnect(t, gw, legacy, false)
	for _, c := range []*Client{o, legacy} {
		if fr := drainFrames(t, c); len(fr) != 1 || strings.Contains(mustJSON(t, fr[0]), "principal") {
			t.Fatalf("%s at connect without members: %v", c.ID, fr)
		}
	}
	wireTicks(gw, 3)
	wireEdit(t, root, func(f *members.File) {
		if _, err := f.Add("m_ana", "Ana", members.KindMember, time.Now(), nil); err != nil {
			t.Fatal(err)
		}
	})
	wireTicks(gw, 3)
	fo := drainFrames(t, o)
	if got := strings.Join(frameTypes(fo), ","); got != "gateway_info,shared_items,relay_mutes" {
		t.Fatalf("owner when the household appears: %s", got)
	}
	if !strings.Contains(mustJSON(t, fo[0]), `"principal":{"id":"owner","kind":"owner"}`) {
		t.Fatalf("owner gateway_info: %v", fo[0])
	}
	if fr := drainFrames(t, legacy); len(fr) != 0 {
		t.Fatalf("legacy owner got %v", frameTypes(fr))
	}
	wireEdit(t, root, func(f *members.File) { _ = f.Remove("m_ana", time.Now()) })
	wireTicks(gw, 3)
	if got := strings.Join(frameTypes(drainFrames(t, o)), ","); got != "gateway_info" || o.SharedCapable() {
		t.Fatalf("owner when the household goes: %s", got)
	}
	if fr := drainFrames(t, legacy); len(fr) != 0 {
		t.Fatalf("legacy owner got %v", frameTypes(fr))
	}
}

// `member remove --purge` deletes mutes from another process: the
// connection is sent its new relay_mutes once.
func TestRelayMutesAfterPurge(t *testing.T) {
	gw, _ := wireGateway(t, map[string]bool{"m_ana": true, "m_bo": true}, "m_ana", "m_bo")
	a := newMemberWSClient("a", "m_ana")
	wireConnect(t, gw, a, true)
	drainFrames(t, a)
	gw.handleRelayMute(a, &protocol.RelayMute{RequestID: "m", Sender: "m_bo", Muted: true})
	if fr := framesOfType(drainFrames(t, a), "relay_mutes"); len(fr) != 1 || !strings.Contains(mustJSON(t, fr[0]), `"sender":"m_bo"`) {
		t.Fatalf("after mute: %v", fr)
	}
	wireTicks(gw, 3)
	if fr := drainFrames(t, a); len(fr) != 0 {
		t.Fatalf("nothing changed, got %v", frameTypes(fr))
	}
	cli, err := shared.Open(gw.household.dir, database.BuildDSN)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cli.PurgePrincipal(context.Background(), "m_bo"); err != nil {
		t.Fatal(err)
	}
	_ = cli.Close()
	wireTicks(gw, 3)
	fr := drainFrames(t, a)
	if got := strings.Join(frameTypes(fr), ","); got != "relay_mutes" || !strings.Contains(mustJSON(t, fr[0]), `"mutes":[]`) {
		t.Fatalf("after purge: %v", fr)
	}
}

// read_only names the tile; every other error frame is byte-identical.
func TestReadOnlyCarriesWidgetID(t *testing.T) {
	ph := newPagesHarness(t)
	wireMemberHome(ph)
	root := enableTestMembers(t, ph.gw, "m_ana")
	setMemberHome(t, root, "m_ana", true, nil)
	m := memberHomeClient(ph.gw, "m", "m_ana", true)
	ph.gw.handleMemberDismiss(m, &protocol.SurfaceDismiss{WidgetID: "shared.trash"})
	ph.gw.handleMemberCheck(m, &protocol.SurfaceCheck{WidgetID: "shared.todo", ItemID: "milk", Done: true})
	fr := drainFrames(t, m)
	if len(fr) != 2 {
		t.Fatalf("frames: %v", fr)
	}
	for i, id := range []string{"shared.trash", "shared.todo"} {
		if fr[i]["type"] != "error_response" || fr[i]["code"] != "read_only" || fr[i]["widget_id"] != id {
			t.Fatalf("read_only %d: %v", i, fr[i])
		}
	}
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	raw, _ := json.Marshal(&protocol.ErrorResponse{BaseMessage: protocol.BaseMessage{Type: protocol.TypeErrorResponse, ID: "err_1", Timestamp: at},
		Code: "forbidden", Message: "no"})
	if string(raw) != `{"type":"error_response","id":"err_1","timestamp":"2026-01-01T00:00:00Z","code":"forbidden","message":"no"}` {
		t.Fatalf("legacy error frame changed: %s", raw)
	}
}
