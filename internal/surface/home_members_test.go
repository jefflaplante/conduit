package surface

import (
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
)

func memberHub(t *testing.T) (*Hub, *memPersister, *memSurfaceDisk, map[string]int) {
	t.Helper()
	hub := NewHub(NewStore(DefaultLimits(), 0))
	owner := &memPersister{}
	hub.SetHomePersister(owner)
	disk := &memSurfaceDisk{saved: map[string][]byte{}}
	hub.SetMemberHomePersister(disk)
	sent := map[string]int{}
	hub.SetMemberHomeDeliverer(func(pid string) int { sent[pid]++; return 1 })
	return hub, owner, disk, sent
}

func ownerJSON(t *testing.T, h *Hub) string {
	t.Helper()
	snap, err := h.HomeSnapshotFor(false)
	if err != nil {
		t.Fatal(err)
	}
	paged, _ := h.HomeSnapshotFor(true)
	a, _ := json.Marshal(snap)
	b, _ := json.Marshal(paged)
	return string(a) + string(b)
}

func TestMemberHomeIsSeparate(t *testing.T) {
	hub, _, disk, sent := memberHub(t)
	if _, err := hub.ApplyHome(homePut("weather", nil)); err != nil {
		t.Fatal(err)
	}
	before := ownerJSON(t, hub)
	res, err := hub.ApplyMemberHome("m_ana", &Op{Op: OpWidgetPut, Widget: &Widget{ID: "todo", Title: "Mine",
		Root: Node{"type": "checklist", "items": []interface{}{map[string]interface{}{"id": "milk", "label": "Milk"}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Delivered != 1 || sent["m_ana"] != 1 {
		t.Fatalf("not delivered: %+v %v", res, sent)
	}
	if ownerJSON(t, hub) != before {
		t.Fatal("a member's put changed the owner's home")
	}
	if _, ok := hub.HomeWidget("todo"); ok {
		t.Fatal("member tile on the owner's home")
	}
	if _, ok := hub.MemberHomeWidget("m_bo", "todo"); ok {
		t.Fatal("member tile on another member's home")
	}
	// The owner and the system have no member home.
	for _, pid := range []string{"owner", "system", "", "m_", "../x"} {
		if _, err := hub.ApplyMemberHome(pid, homePut("x", nil)); err == nil {
			t.Errorf("member home for %q", pid)
		}
		if _, err := hub.MemberHomeView(pid, nil); err == nil {
			t.Errorf("member view for %q", pid)
		}
	}
	// Refused puts.
	bad := []*Widget{
		{ID: "r", Refresh: &Refresh{Every: "1m", Instructions: "x"}, Root: Node{"type": "divider"}},
		{ID: "r", Refresh: &Refresh{Every: "1h"}, Root: Node{"type": "divider"}},
		{ID: "p", Page: "2", Root: Node{"type": "divider"}},
		{ID: "f", Fields: []Field{{ID: "a"}}, Root: Node{"type": "divider"}},
		{ID: SharedTilePrefix + "weather", Root: Node{"type": "divider"}},
		{ID: "s", Span: 9, Root: Node{"type": "divider"}},
	}
	for _, w := range bad {
		if _, err := hub.ApplyMemberHome("m_ana", &Op{Op: OpWidgetPut, Widget: w}); err == nil {
			t.Errorf("accepted %+v", w)
		}
	}
	if _, err := hub.ApplyMemberHome("m_ana", &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: Node{"type": "divider"}}}); err == nil {
		t.Error("canvas op on a home")
	}
	// Built-in node types only.
	if acc, _, _ := DeclareClientNodes("acme-client", []ClientNode{{Type: "acme_gauge", Summary: "a gauge"}}); len(acc) != 1 {
		t.Fatalf("declare: %v", acc)
	}
	t.Cleanup(func() { DeclareClientNodes("acme-client", nil) })
	if _, err := hub.ApplyMemberHome("m_ana", &Op{Op: OpWidgetPut, Widget: &Widget{ID: "c", Root: Node{"type": "acme_gauge"}}}); err == nil {
		t.Error("client-declared node accepted on a member home")
	}
	// Tick a checklist item, dismiss.
	if _, changed, err := hub.CheckMemberHome("m_ana", "todo", "milk", true); err != nil || !changed {
		t.Fatalf("check: %v %v", changed, err)
	}
	// Saved under the member's key and read back after a restart.
	if _, ok := disk.saved["m_ana"]; !ok {
		t.Fatal("member home not saved")
	}
	hub2 := NewHub(NewStore(DefaultLimits(), 0))
	hub2.SetMemberHomePersister(disk)
	w, ok := hub2.MemberHomeWidget("m_ana", "todo")
	if !ok || !strings.Contains(string(mustJSON(t, w.Root)), `"done":true`) {
		t.Fatalf("restart lost the member home: %+v", w)
	}
	if _, err := hub.DismissMemberHome("m_ana", "todo"); err != nil {
		t.Fatal(err)
	}
	// The gate is asked before every write: a member whose home is off
	// (or who was disabled) changes nothing.
	hub.SetMemberHomeGate(func(pid string) error { return errors.New("home off") })
	if _, err := hub.ApplyMemberHome("m_ana", homePut("late", nil)); err == nil {
		t.Fatal("gate ignored")
	}
	if _, ok := hub.MemberHomeWidget("m_ana", "late"); ok {
		t.Fatal("refused write stored")
	}
	if _, ok := hub.MemberHomeWidget("m_ana", "todo"); ok {
		t.Fatal("dismissed tile kept")
	}
}

func mustJSON(t *testing.T, v interface{}) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// sharedRoot names a granted light, an ungranted lock, an ungranted
// sensor through a source, and an action with an MQTT publish.
func sharedRoot() Node {
	return Node{"type": "stack", "children": []interface{}{
		map[string]interface{}{"type": "entity", "id": "guest", "entity": "light.guest_room", "label": "Guest light"},
		map[string]interface{}{"type": "entity", "id": "bedroom_lock_node", "entity": "lock.owner_bedroom", "label": "CANARY-LOCK-LABEL"},
		map[string]interface{}{"type": "metric", "id": "pw", "label": "CANARY-POWER", "value": "CANARY-STATE",
			"source": map[string]interface{}{"entity": "sensor.owner_power"}},
		map[string]interface{}{"type": "metric", "label": "Guest temp", "value": "21",
			"source": map[string]interface{}{"entity": "sensor.guest_temp"}},
		map[string]interface{}{"type": "action", "action_id": "lamp", "label": "Lamp",
			"mqtt": map[string]interface{}{"topic": "acme/CANARY-TOPIC/set", "payload": "TOGGLE"}},
	}}
}

func grantsGuest(id string) bool { return id == "light.guest_room" || id == "sensor.guest_temp" }

func TestSharedTilesFilteredForMembers(t *testing.T) {
	hub, owner, _, _ := memberHub(t)
	var notified atomic.Int32
	hub.SetSharedNotifier(func() { notified.Add(1) })
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "house", Title: "House", Root: sharedRoot(),
		Refresh: &Refresh{Every: "1h", Instructions: "CANARY-INSTRUCTIONS"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.ApplyHome(homePut("private", nil)); err != nil {
		t.Fatal(err)
	}
	if notified.Load() != 0 {
		t.Fatal("notified before anything was shared")
	}
	before := ownerJSON(t, hub)
	info, err := hub.ShareHome("house", true)
	if err != nil {
		t.Fatal(err)
	}
	if !info.Changed || !info.Refreshes || strings.Join(info.Entities, ",") != "light.guest_room,lock.owner_bedroom,sensor.guest_temp,sensor.owner_power" {
		t.Fatalf("info = %+v", info)
	}
	if notified.Load() != 1 {
		t.Fatalf("notified %d", notified.Load())
	}
	// The owner's frames do not change, but the flag is saved.
	if ownerJSON(t, hub) != before {
		t.Fatal("sharing changed the owner's frames")
	}
	saved := false
	for _, w := range owner.saved {
		if w.ID == "house" && w.Shared {
			saved = true
		}
	}
	if !saved {
		t.Fatal("shared flag not saved")
	}
	// A refresh's put keeps the flag and notifies.
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "house", Title: "House", Root: sharedRoot()}}); err != nil {
		t.Fatal(err)
	}
	if w, _ := hub.HomeWidget("house"); !w.Shared || notified.Load() != 2 {
		t.Fatalf("put lost the flag (%v) or did not notify (%d)", w.Shared, notified.Load())
	}
	// A change to an unshared tile does not notify.
	if _, err := hub.ApplyHome(homePut("private", nil)); err != nil || notified.Load() != 2 {
		t.Fatalf("unshared change notified: %d", notified.Load())
	}

	view, err := hub.MemberHomeView("m_ana", grantsGuest)
	if err != nil {
		t.Fatal(err)
	}
	if len(view.Widgets) != 1 {
		t.Fatalf("view = %d tiles", len(view.Widgets))
	}
	got := view.Widgets[0]
	raw := string(mustJSON(t, view))
	for _, leak := range []string{"CANARY", "lock.owner_bedroom", "sensor.owner_power", "bedroom_lock_node", "mqtt", "refresh", "private"} {
		if strings.Contains(raw, leak) {
			t.Errorf("member view leaks %q: %s", leak, raw)
		}
	}
	if got.ID != SharedTilePrefix+"house" || !got.SharedCopy || !strings.Contains(raw, `"shared":true`) {
		t.Fatalf("shared copy = %s", raw)
	}
	if !strings.Contains(raw, "light.guest_room") || !strings.Contains(raw, "sensor.guest_temp") {
		t.Fatalf("granted entities missing: %s", raw)
	}
	if _, err := Validate(got.Root, DefaultLimits()); err != nil {
		t.Fatalf("filtered scene does not validate: %v", err)
	}
	ents, refs := hub.MemberHomeRefs("m_ana", grantsGuest)
	if strings.Join(ents, ",") != "light.guest_room" || strings.Join(refs.IDs, ",") != "sensor.guest_temp" {
		t.Fatalf("refs = %v %+v", ents, refs)
	}
	// Nothing granted: every device is unavailable.
	none, _ := hub.MemberHomeView("m_bo", nil)
	if s := string(mustJSON(t, none)); strings.Contains(s, "light.") || strings.Contains(s, "sensor.") {
		t.Fatalf("ungranted view shows devices: %s", s)
	}
	// Shared tiles are read-only for members.
	if hub.MemberHomeHasAction("m_ana", "lamp") {
		t.Error("action on a shared tile counts for a member")
	}
	if _, err := hub.DismissMemberHome("m_ana", SharedTilePrefix+"house"); err == nil {
		t.Error("member dismissed a shared tile")
	}
	for _, op := range []*Op{{Op: OpWidgetRemove, WidgetID: SharedTilePrefix + "house"}, {Op: OpWidgetPatch, WidgetID: SharedTilePrefix + "house", NodeID: "x", Node: Node{"type": "divider"}}} {
		if _, err := hub.ApplyMemberHome("m_ana", op); err == nil {
			t.Errorf("member changed a shared tile: %s", op.Op)
		}
	}
	if w, _ := hub.HomeWidget("house"); w == nil {
		t.Fatal("owner tile gone")
	}
	// Hidden or dismissed shared tiles are not shown.
	if _, _, err := hub.DismissHome("house"); err != nil {
		t.Fatal(err)
	}
	if v, _ := hub.MemberHomeView("m_ana", grantsGuest); len(v.Widgets) != 0 {
		t.Fatal("dismissed shared tile shown to members")
	}
	// Unsharing.
	if _, err := hub.ShareHome("house", false); err != nil {
		t.Fatal(err)
	}
	if ids := hub.SharedHomeTiles(); len(ids) != 0 {
		t.Fatalf("still shared: %v", ids)
	}
	if _, err := hub.ShareHome("nope", true); err == nil {
		t.Error("shared a missing tile")
	}
}

func TestSharedTileMediaIDs(t *testing.T) {
	hub, _, _, _ := memberHub(t)
	img := Node{"type": "image", "media": "0123456789abcdef0123456789abcdef", "media_type": "image/png"}
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "pic", Root: img}}); err != nil {
		t.Fatal(err)
	}
	if ids := hub.SharedHomeMediaIDs(nil); len(ids) != 0 {
		t.Fatalf("unshared media listed: %v", ids)
	}
	if _, err := hub.ShareHome("pic", true); err != nil {
		t.Fatal(err)
	}
	if ids := hub.SharedHomeMediaIDs(nil); len(ids) != 1 {
		t.Fatalf("shared media = %v", ids)
	}
}

func TestViewForMemberDropsClientNodesAndSlots(t *testing.T) {
	root := Node{"type": "stack", "children": []interface{}{
		map[string]interface{}{"type": "acme_owner_widget", "secret": "CANARY"},
		map[string]interface{}{"type": "entity", "entity": "light.x", "slot": "main"},
		map[string]interface{}{"type": "panel", "children": []interface{}{
			map[string]interface{}{"type": "entity", "entity": "light.deep"},
		}},
	}}
	out := ViewForMember(root, func(string) bool { return false })
	s := string(mustJSON(t, out))
	if strings.Contains(s, "CANARY") || strings.Contains(s, "acme_owner_widget") || strings.Contains(s, "light.") {
		t.Fatalf("leak: %s", s)
	}
	if strings.Contains(s, `"slot"`) || strings.Contains(s, "main") {
		t.Fatalf("a replaced node kept its slot: %s", s)
	}
	if strings.Contains(string(mustJSON(t, root)), UnavailableText) {
		t.Fatal("input changed")
	}
}
