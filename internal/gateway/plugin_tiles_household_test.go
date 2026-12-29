package gateway

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"conduit/internal/config"
	"conduit/internal/members"
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// memberTiles is the ids of the tiles in the last home frame sent to c,
// and that frame; ok is false when none was sent.
func memberTiles(t *testing.T, c *Client) (ids, raw string, ok bool) {
	t.Helper()
	fs := homeFrames(t, frames(c))
	if len(fs) == 0 {
		return "", "", false
	}
	last := fs[len(fs)-1]
	b, _ := json.Marshal(last)
	op, _ := last["op"].(map[string]interface{})
	if op == nil {
		op = last
	}
	var out []string
	ws, _ := op["widgets"].([]interface{})
	for _, w := range ws {
		out = append(out, w.(map[string]interface{})["id"].(string))
	}
	return strings.Join(out, ","), string(b), true
}

// waitTiles waits until c is sent a home screen with exactly the tiles
// want.
func waitTiles(t *testing.T, c *Client, want string) string {
	t.Helper()
	got := "<nothing sent>"
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		ids, raw, ok := memberTiles(t, c)
		if ok {
			if got = ids; ids == want {
				return raw
			}
		}
	}
	t.Fatalf("member tiles = %s, want %s", got, want)
	return ""
}

// The owner's household_views reach members, read-only and without what
// the rows do, and never a guest; a reload without them takes the tile
// away at once.
func TestPluginHouseholdViews(t *testing.T) {
	h := newReloadHarness(t)
	gw := h.gw
	h.hub.SetMemberHomeDeliverer(gw.deliverMemberHome)
	h.hub.SetSharedNotifier(gw.noteSharedHomeChanged)
	h.hub.SetMemberHomeGate(gw.memberHomeGate)
	root := enableTestMembers(t, gw, "m_alice", "m_bob", "m_guest")
	for _, id := range []string{"m_alice", "m_guest"} {
		setMemberHome(t, root, id, true, nil)
	}
	f, err := members.Load(members.Path(root))
	if err != nil {
		t.Fatal(err)
	}
	for i := range f.Members {
		if f.Members[i].ID == "m_guest" {
			f.Members[i].Kind = members.KindGuest
			at := time.Now().Add(time.Hour)
			f.Members[i].ExpiresAt = &at
		}
	}
	if err := members.Save(members.Path(root), f); err != nil {
		t.Fatal(err)
	}
	bumpRegistry(t, root)

	alice := memberHomeClient(gw, "alice", "m_alice", true)
	bob := memberHomeClient(gw, "bob", "m_bob", true) // home is off
	guest := memberHomeClient(gw, "guest", "m_guest", true)
	if !guest.MemberHomeCapable() {
		t.Fatal("the guest has no home: the test would prove nothing")
	}

	// Not in the config: not shared, and the agent's share cannot do it.
	gw.sendMemberHome(alice)
	waitTiles(t, alice, "")
	if _, err := h.hub.ShareHome(acmeToday, true); err == nil || !strings.Contains(err.Error(), "household_views") {
		t.Fatalf("ShareHome of a plugin tile: %v", err)
	}

	reload := func(e config.PluginEntry) {
		t.Helper()
		h.writeConfig(e)
		h.approve()
		if _, err := gw.ReloadPlugins(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	on := h.acme
	on.HouseholdViews = []string{"today"}
	reload(on)
	raw := waitTiles(t, alice, "shared."+acmeToday)
	for _, want := range []string{"Acme today", "Water plants", "Call Rex"} {
		if !strings.Contains(raw, want) {
			t.Errorf("the member's copy lacks %q: %s", want, raw)
		}
	}
	for _, bad := range []string{`"actions"`, `"action"`, `"plugin":`, `"ref"`, `"args"`, `"trailing"`, `"tool"`, "complete", "item.ref", `"t1"`, `"t2"`, "Done", "Hide"} {
		if strings.Contains(raw, bad) {
			t.Errorf("the member's copy holds %s: %s", bad, raw)
		}
	}
	// The owner's own tile keeps its actions.
	if w, _ := h.hub.HomeWidget(acmeToday); w == nil || len(w.Root["actions"].([]interface{})) != 2 {
		t.Error("the owner's tile lost its actions")
	}
	if ids, _, _ := memberTiles(t, guest); ids != "" {
		t.Errorf("a guest was sent %s", ids)
	}
	gw.sendMemberHome(guest)
	waitTiles(t, guest, "")
	if _, _, sent := memberTiles(t, bob); sent {
		t.Error("a member with home off was sent a home screen")
	}

	// A change in the plugin reaches the member.
	h.writeTasks("t3 Feed the cat\n")
	h.draw()
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, raw, ok := memberTiles(t, alice); ok && strings.Contains(raw, "Feed the cat") {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the member was not sent the redrawn tile")
		}
	}

	// A member's swipe on it does nothing: it is not theirs.
	h.gw.handleSurfaceItemAction(alice, swipeOn("shared."+acmeToday, h.opID()))
	time.Sleep(20 * time.Millisecond)
	if h.titles() != "Feed the cat" {
		t.Error("a member's swipe changed the owner's plugin")
	}

	// Taken out of the config: gone, though the owner keeps the tile.
	frames(alice)
	reload(h.acme)
	waitTiles(t, alice, "")
	if _, ok := h.hub.HomeWidget(acmeToday); !ok {
		t.Error("the owner's tile went too")
	}
	// Disabled with the key still there: gone as well.
	reload(on)
	waitTiles(t, alice, "shared."+acmeToday)
	off := on
	off.Disabled = true
	reload(off)
	waitTiles(t, alice, "")

	// A view its plugin calls personal is not shared, whatever is listed.
	reload(on)
	waitTiles(t, alice, "shared."+acmeToday)
	script, err := os.ReadFile(h.acme.Path)
	if err != nil {
		t.Fatal(err)
	}
	mine := strings.Replace(string(script), `"name":"today","title"`, `"name":"today","personal":true,"title"`, 1)
	if mine == string(script) {
		t.Fatal("the view was not found in the manifest")
	}
	if err := os.WriteFile(h.acme.Path, []byte(mine), 0o700); err != nil {
		t.Fatal(err)
	}
	reload(on)
	waitTiles(t, alice, "")
}

// A picture on a shared plugin tile may be fetched by a member, not by a
// guest, and only while the tile is shared.
func TestPluginHouseholdTileMedia(t *testing.T) {
	ph := newPagesHarness(t)
	wireMemberHome(ph)
	gw := ph.gw
	root := enableTestMembers(t, gw, "m_alice")
	setMemberHome(t, root, "m_alice", true, nil)
	shown, behind := strings.Repeat("a", 64)+".png", strings.Repeat("b", 64)+".png"
	scene := surface.Node{"type": "stack", "children": []interface{}{
		map[string]interface{}{"type": "image", "url": "https://example.com/a.png", "media": shown, "media_type": "image/png"},
		map[string]interface{}{"type": "action", "action_id": "go", "label": "Go",
			"image": map[string]interface{}{"url": "https://example.com/b.png", "media": behind}},
	}}
	if _, err := ph.hub.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, PluginDraw: "acme",
		Widget: &surface.Widget{ID: "plugin.acme.now", Title: "Now", Root: scene}}); err != nil {
		t.Fatal(err)
	}
	allowed := gw.memberViewAllowed(newMemberWSClient("c", "m_alice").TurnPrincipal())
	ids := func(allowed func(string) bool) string { return strings.Join(ph.hub.SharedHomeMediaIDs(allowed), ",") }
	if got := ids(allowed); got != "" {
		t.Fatalf("before sharing: %s", got)
	}
	ph.hub.SetOwnerHouseholdTiles([]string{"plugin.acme.now", "weather"})
	if got := ids(allowed); got != shown {
		t.Fatalf("a member may fetch %q, want the drawn picture alone", got)
	}
	if got := ids(nil); got != "" {
		t.Fatalf("without the grant: %s", got)
	}
	if ts := strings.Join(ph.hub.SharedHomeTiles(), ","); ts != "plugin.acme.now" {
		t.Fatalf("shared tiles = %s", ts)
	}
	ph.hub.SetOwnerHouseholdTiles(nil)
	if got := ids(allowed); got != "" {
		t.Fatalf("after unsharing: %s", got)
	}
}

func swipeOn(widget, op string) *protocol.SurfaceItemAction {
	return &protocol.SurfaceItemAction{Scope: "home", WidgetID: widget, NodeID: "today", ItemID: "r1", Action: "done", OpID: op}
}
