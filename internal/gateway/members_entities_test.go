package gateway

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"conduit/internal/entities"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/surface"
)

// Multi-user phase 4: home devices for members. Visibility = grants on
// every path; locks, alarms, scenes and scripts never; no existence
// oracle. The harness's devices are synthetic.

const memberSession = "ws_member_ana"

// memberEntityClient connects member m_ana's surface client with the
// entities capability (and home), watching a session whose canvas shows
// every device of the harness.
func memberEntityClient(t *testing.T, eh *entityHarness, id string) *Client {
	t.Helper()
	eh.setCanvas(t, memberSession, "light.kitchen_ceiling", "cover.garage_door", "lock.front_door",
		"alarm_control_panel.house", "sensor.water_flow", "switch.desk_lamp")
	c := memberHomeClient(eh.gw, id, "m_ana", true)
	c.SetSessionKey(memberSession)
	eh.gw.helloEntities(c, true)
	return c
}

func memberEntityHarness(t *testing.T, grants *members.HomeGrants) (*entityHarness, string) {
	t.Helper()
	eh := newEntityHarness(t, true)
	root := enableTestMembers(t, eh.gw, "m_ana", "m_bo")
	setMemberHome(t, root, "m_ana", true, grants)
	return eh, root
}

func TestMemberEntities_StateIsGrantsOnly(t *testing.T) {
	eh, _ := memberEntityHarness(t, &members.HomeGrants{Entities: []string{
		"light.kitchen_ceiling", "sensor.water_flow", "cover.garage_door"}, Areas: []string{"Anywhere"}})
	c := memberEntityClient(t, eh, "ana")
	if !c.EntitiesCapable() {
		t.Fatal("granted member not entities capable")
	}
	// The cover is confirm-tier and max_tier is direct; the canvas's lock,
	// alarm and lamp are not granted (locks and alarms never can be).
	got := frameIDs(eh.entityFrame(t, c))
	if want := []string{"light.kitchen_ceiling", "sensor.water_flow"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("member snapshot = %v, want %v", got, want)
	}
}

func TestMemberEntities_Commands(t *testing.T) {
	eh, root := memberEntityHarness(t, &members.HomeGrants{Entities: []string{"light.kitchen_ceiling", "cover.garage_door"}})
	c := memberEntityClient(t, eh, "ana")
	eh.entityFrame(t, c)

	// Granted, direct: runs.
	wantEntityResult(t, eh.command(t, c, entityCmd("r1", "light.kitchen_ceiling", "turn_on", "", "", "")), "r1", "light.kitchen_ceiling", "ok")
	// Ungranted (confirm tier above max_tier, locked, alarm, not granted,
	// unknown): the same answer, nothing published.
	pubs := len(eh.mqtt.published())
	var answers []string
	for i, id := range []string{"cover.garage_door", "lock.front_door", "switch.desk_lamp", "light.nowhere_at_all"} {
		r := eh.command(t, c, entityCmd("x", id, "toggle", "", "", ""))
		if r["ok"] != false || r["code"] != entities.CodeNotShown {
			t.Fatalf("%d %s: %v", i, id, r)
		}
		answers = append(answers, r["error"].(string))
	}
	for _, a := range answers[1:] {
		if a != answers[0] {
			t.Fatalf("answers differ (existence oracle): %q", answers)
		}
	}
	// The alarm with its code: refused before the commander's lockout.
	for i := 0; i < 6; i++ {
		r := eh.command(t, c, entityCmd("d", "alarm_control_panel.house", "disarm", "", "", "0000"))
		if r["code"] != entities.CodeNotShown {
			t.Fatalf("disarm: %v", r)
		}
	}
	if eh.alarm.count() != 0 || len(eh.mqtt.published()) != pubs {
		t.Fatal("an ungranted command reached a device")
	}
	// The owner's correct code still works: the member could not trip the
	// lockout.
	owner := eh.client(t, "owner", eh.key)
	r := eh.command(t, owner, entityCmd("o1", "alarm_control_panel.house", "disarm", "", "", ""))
	tok, _ := r["confirm_token"].(string)
	r = eh.command(t, owner, entityCmd("o2", "alarm_control_panel.house", "disarm", "", tok, alarmCode))
	if r["ok"] != true || eh.alarm.count() != 1 {
		t.Fatalf("owner disarm after member attempts: %v", r)
	}

	// max_tier confirm: the cover is granted, and asks for confirmation.
	setMemberHome(t, root, "m_ana", true, &members.HomeGrants{Entities: []string{"light.kitchen_ceiling", "cover.garage_door"}, MaxTier: "confirm"})
	if got := frameIDs(eh.entityFrame(t, c)); !reflect.DeepEqual(got, []string{"cover.garage_door", "light.kitchen_ceiling"}) {
		t.Fatalf("after max_tier confirm: %v", got)
	}
	r = eh.command(t, c, entityCmd("c1", "cover.garage_door", "open", "", "", ""))
	if r["needs"] != entities.NeedsConfirm {
		t.Fatalf("confirm tier: %v", r)
	}

	// Taken back: the state stops within a tick.
	setMemberHome(t, root, "m_ana", true, &members.HomeGrants{Entities: []string{"cover.garage_door"}, MaxTier: "confirm"})
	if got := frameIDs(eh.entityFrame(t, c)); !reflect.DeepEqual(got, []string{"cover.garage_door"}) {
		t.Fatalf("after ungrant: %v", got)
	}
	wantEntityResult(t, eh.command(t, c, entityCmd("r2", "light.kitchen_ceiling", "turn_on", "", "", "")), "r2", "light.kitchen_ceiling", entities.CodeNotShown)

	// Audit: every decision with the member's principal, no values.
	evs := auditEvents(t, root, "m_ana")
	n := 0
	for _, e := range evs {
		if e.Event == members.EventEntity {
			n++
			if e.Channel != "tap" {
				t.Errorf("entity event channel %q", e.Channel)
			}
		}
	}
	if n == 0 {
		t.Fatal("no member entity audit lines")
	}
	raw, _ := json.Marshal(evs)
	if strings.Contains(string(raw), "0000") || strings.Contains(string(raw), alarmCode) {
		t.Fatal("an alarm code reached the member audit")
	}
}

// Disabled, expired or home switched off: everything stops at once.
func TestMemberEntities_RevokedLosesEverything(t *testing.T) {
	eh, root := memberEntityHarness(t, &members.HomeGrants{Entities: []string{"light.kitchen_ceiling"}})
	c := memberEntityClient(t, eh, "ana")
	if got := frameIDs(eh.entityFrame(t, c)); len(got) != 1 {
		t.Fatalf("before: %v", got)
	}
	setMemberHome(t, root, "m_ana", false, &members.HomeGrants{Entities: []string{"light.kitchen_ceiling"}})
	if got := frameIDs(eh.entityFrame(t, c)); len(got) != 0 {
		t.Fatalf("home off still shows %v", got)
	}
	wantEntityResult(t, eh.command(t, c, entityCmd("r", "light.kitchen_ceiling", "turn_on", "", "", "")), "r", "light.kitchen_ceiling", entities.CodeDenied)
	setMemberHome(t, root, "m_ana", true, &members.HomeGrants{Entities: []string{"light.kitchen_ceiling"}})
	eh.entityFrame(t, c)
	setMemberDisabled(t, root, "m_ana")
	if got := frameIDs(eh.entityFrame(t, c)); len(got) != 0 {
		t.Fatalf("disabled member still shown %v", got)
	}
	if eh.gw.HomeFor(principal.Principal{ID: "m_ana", Kind: principal.KindMember}).HomeList(entities.Filter{}) != nil {
		t.Fatal("disabled member lists devices")
	}
}

// A member with home on and no grants has no device effect at all.
func TestMemberEntities_NoGrantsNoEffect(t *testing.T) {
	eh, _ := memberEntityHarness(t, nil)
	c := memberEntityClient(t, eh, "ana")
	if c.EntitiesCapable() {
		t.Fatal("a member with no grants is entities capable")
	}
	eh.noEntityFrame(t, c)
	wantEntityResult(t, eh.command(t, c, entityCmd("r", "light.kitchen_ceiling", "turn_on", "", "", "")), "r", "light.kitchen_ceiling", entities.CodeDenied)
}

// The member's hourly command limit comes on top of the commander's.
func TestMemberEntities_PrincipalRateLimit(t *testing.T) {
	eh, root := memberEntityHarness(t, &members.HomeGrants{Entities: []string{"light.kitchen_ceiling"}})
	f, err := members.Load(members.Path(root))
	if err != nil {
		t.Fatal(err)
	}
	for i := range f.Members {
		if f.Members[i].ID == "m_ana" {
			f.Members[i].Limits.EntityCommandsPerHour = 1
		}
	}
	if err := members.Save(members.Path(root), f); err != nil {
		t.Fatal(err)
	}
	bumpRegistry(t, root)
	c := memberEntityClient(t, eh, "ana")
	eh.entityFrame(t, c)
	wantEntityResult(t, eh.command(t, c, entityCmd("r1", "light.kitchen_ceiling", "turn_on", "", "", "")), "r1", "light.kitchen_ceiling", "ok")
	wantEntityResult(t, eh.command(t, c, entityCmd("r2", "light.kitchen_ceiling", "turn_off", "", "", "")), "r2", "light.kitchen_ceiling", entities.CodeRateLimited)
	l, err := eh.gw.members.Ledger("m_ana")
	if err != nil || len(l.EntityCmds) != 1 {
		t.Fatalf("ledger = %+v %v", l, err)
	}
}

// A shared owner tile's devices are commandable by a member only when
// granted; the tile's other devices are not even shown.
func TestMemberEntities_SharedTileFiltered(t *testing.T) {
	eh, root := memberEntityHarness(t, &members.HomeGrants{Entities: []string{"light.kitchen_ceiling"}})
	if _, err := eh.gw.surface.ApplyHome(&surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "both",
		Root: entityRoot("light.kitchen_ceiling", "switch.desk_lamp")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := eh.gw.surface.ShareHome("both", true); err != nil {
		t.Fatal(err)
	}
	c := memberHomeClient(eh.gw, "ana", "m_ana", true)
	eh.gw.helloEntities(c, true)
	if got := frameIDs(eh.entityFrame(t, c)); !reflect.DeepEqual(got, []string{"light.kitchen_ceiling"}) {
		t.Fatalf("shared tile state = %v", got)
	}
	set := eh.gw.commandableEntities(c)
	if !set.has("light.kitchen_ceiling") || set.has("switch.desk_lamp") {
		t.Fatalf("commandable = %v", set.ids)
	}
	// Another member with nothing granted sees nothing on it.
	setMemberHome(t, root, "m_bo", true, nil)
	bo := memberHomeClient(eh.gw, "bo", "m_bo", true)
	eh.gw.helloEntities(bo, true)
	if bo.EntitiesCapable() || len(eh.gw.commandableEntities(bo).ids) != 0 {
		t.Fatal("ungranted member can command a shared tile")
	}
}

// The Home tool's member view: list, get and prepare see only grants; an
// ungranted id is answered like an unknown one; no approval exemption.
func TestMemberHomeService(t *testing.T) {
	eh, _ := memberEntityHarness(t, &members.HomeGrants{Entities: []string{"light.kitchen_ceiling"}})
	ana, _ := principal.Member("m_ana")
	svc := eh.gw.HomeFor(ana)
	if !svc.HomeEnabled() {
		t.Fatal("member home off")
	}
	var ids []string
	for _, e := range svc.HomeList(entities.Filter{}) {
		ids = append(ids, e.ID)
	}
	if !reflect.DeepEqual(ids, []string{"light.kitchen_ceiling"}) {
		t.Fatalf("list = %v", ids)
	}
	if _, ok := svc.HomeGet("switch.desk_lamp"); ok {
		t.Fatal("get of an ungranted device")
	}
	_, errUngranted := svc.HomePrepare(entities.Command{Entity: "switch.desk_lamp", Action: "turn_on"})
	_, errUnknown := eh.gw.HomePrepare(entities.Command{Entity: "switch.nothing_here", Action: "turn_on"})
	if errUngranted == nil || errUnknown == nil ||
		strings.ReplaceAll(errUngranted.Error(), "switch.desk_lamp", "X") != strings.ReplaceAll(errUnknown.Error(), "switch.nothing_here", "X") ||
		entities.CodeOf(errUngranted) != entities.CodeOf(errUnknown) {
		t.Fatalf("ungranted %v vs unknown %v", errUngranted, errUnknown)
	}
	p, err := svc.HomePrepare(entities.Command{Entity: "light.kitchen_ceiling", Action: "turn_on"})
	if err != nil || p.Exempt {
		t.Fatalf("prepare = %+v %v", p, err)
	}
	if st := svc.HomeStatus(); st.Entities != 1 {
		t.Fatalf("status counts the owner's devices: %+v", st)
	}
	bo, _ := principal.Member("m_bo")
	if eh.gw.HomeFor(bo).HomeEnabled() {
		t.Fatal("member without home has devices")
	}
}

// Guest expiry changes nothing on disk, yet the guest loses tiles and
// devices at the next recheck: an empty home snapshot and an empty entity
// snapshot.
func TestMemberEntities_GuestExpiry(t *testing.T) {
	eh, root := memberEntityHarness(t, &members.HomeGrants{Entities: []string{"light.kitchen_ceiling"}})
	f, err := members.Load(members.Path(root))
	if err != nil {
		t.Fatal(err)
	}
	soon := time.Now().Add(300 * time.Millisecond)
	for i := range f.Members {
		if f.Members[i].ID == "m_ana" {
			f.Members[i].Kind, f.Members[i].ExpiresAt = members.KindGuest, &soon
		}
	}
	if err := members.Save(members.Path(root), f); err != nil {
		t.Fatal(err)
	}
	bumpRegistry(t, root)
	c := memberEntityClient(t, eh, "ana")
	if got := frameIDs(eh.entityFrame(t, c)); len(got) != 1 {
		t.Fatalf("before expiry: %v", got)
	}
	_ = frames(c)
	time.Sleep(400 * time.Millisecond)
	eh.h.push.mu.Lock()
	for _, ec := range eh.h.push.clients {
		ec.memberAt = time.Time{} // due for its recheck now
	}
	eh.h.push.mu.Unlock()
	eh.h.push.tick()
	fs := frames(c)
	emptyHome, emptyState := false, false
	for _, m := range homeFrames(t, fs) {
		if m["op"] == "snapshot" && m["widgets"] == nil {
			emptyHome = true
		}
	}
	for _, f := range fs {
		var m map[string]interface{}
		_ = json.Unmarshal([]byte(f), &m)
		if m["type"] == "entity_state" && m["snapshot"] == true && len(frameIDs(m)) == 0 {
			emptyState = true
		}
	}
	if !emptyHome || !emptyState {
		t.Fatalf("expired guest: empty home %v, empty state %v: %v", emptyHome, emptyState, fs)
	}
	wantEntityResult(t, eh.command(t, c, entityCmd("r", "light.kitchen_ceiling", "turn_on", "", "", "")), "r", "light.kitchen_ceiling", entities.CodeDenied)
}
