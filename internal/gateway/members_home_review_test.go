package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"

	"conduit/internal/entities"
	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/surface"
)

// Phase 4 review fixes (M1 area grants, Low 1-3, 8-10, and the cross-
// member cases). Device names and area ids are synthetic.

// areaSource is a source whose entities carry Home Assistant style area
// ids; it accepts every command.
type areaSource struct{}

func (areaSource) Name() string { return "test_areas" }
func (areaSource) Execute(context.Context, entities.Entity, entities.Command) error {
	return nil
}

func applyAreaEntities(t *testing.T, eh *entityHarness, list ...entities.Entity) {
	t.Helper()
	for i := range list {
		list[i].Available, list[i].Controllable = true, true
		if list[i].Identity == "" {
			list[i].Identity = "test:" + list[i].ID
		}
	}
	if err := eh.h.reg.Apply("test_areas", list, nil); err != nil {
		t.Fatal(err)
	}
}

func guestRoom() []entities.Entity {
	return []entities.Entity{
		{ID: "light.guest_lamp", Name: "Guest lamp", AreaID: "guest_room", Area: "Guest room", Capabilities: []string{entities.CapOnOff}},
		{ID: "switch.guest_heater", Name: "Heater", AreaID: "guest_room", Area: "Guest room", Capabilities: []string{entities.CapOnOff}},
		{ID: "cover.guest_blind", Name: "Blind", AreaID: "guest_room", Area: "Guest room", Capabilities: []string{entities.CapPosition}},
		{ID: "binary_sensor.guest_motion", Name: "Motion", AreaID: "guest_room", Area: "Guest room"},
		{ID: "light.hall", Name: "Hall", AreaID: "hall", Area: "Hall", Capabilities: []string{entities.CapOnOff}},
		{ID: "light.look_alike", Name: "Look", AreaID: "Guest_Room", Area: "Guest Room", Capabilities: []string{entities.CapOnOff}},
	}
}

// An area grant covers everything in that area id (exactly) except
// security devices (here a blind and a motion sensor with no class, which
// fail closed); a rename keeps the grant; a device moved into the area is
// covered at once and reported to the owner once; the deny list wins.
func TestMemberEntities_AreaGrants(t *testing.T) {
	eh, root := memberEntityHarness(t, &members.HomeGrants{Areas: []string{"guest_room"}, MaxTier: "confirm"})
	if err := eh.h.reg.Register(areaSource{}, 0); err != nil {
		t.Fatal(err)
	}
	applyAreaEntities(t, eh, guestRoom()...)
	eh.setCanvas(t, memberSession, "light.guest_lamp", "switch.guest_heater", "cover.guest_blind",
		"binary_sensor.guest_motion", "light.hall", "light.look_alike")
	c := memberHomeClient(eh.gw, "ana", "m_ana", true)
	c.SetSessionKey(memberSession)
	eh.gw.helloEntities(c, true)
	if got := frameIDs(eh.entityFrame(t, c)); !reflect.DeepEqual(got, []string{"light.guest_lamp", "switch.guest_heater"}) {
		t.Fatalf("area grant covers %v, want the lamp and the heater", got)
	}
	areaLines := func() []string {
		var out []string
		for _, e := range auditEvents(t, root, "m_ana") {
			if e.Event == members.EventAreaGrant {
				out = append(out, e.Item+"@"+e.Action)
			}
		}
		return out
	}
	if got := areaLines(); !reflect.DeepEqual(sorted(got), []string{"light.guest_lamp@guest_room", "switch.guest_heater@guest_room"}) {
		t.Fatalf("area audit = %v", got)
	}
	// The area is renamed in HA: same id, still covered, no new line.
	renamed := guestRoom()
	for i := range renamed {
		if renamed[i].AreaID == "guest_room" {
			renamed[i].Area = "Kids room"
		}
	}
	applyAreaEntities(t, eh, renamed...)
	if got := frameIDs(eh.entityFrame(t, c)); !reflect.DeepEqual(got, []string{"light.guest_lamp", "switch.guest_heater"}) {
		t.Fatalf("after rename: %v", got)
	}
	// The hall light is moved into the guest room: covered at the next
	// tick (no wait for the once-a-second recheck), reported once, and
	// warned about.
	moved := renamed
	for i := range moved {
		if moved[i].ID == "light.hall" {
			moved[i].AreaID, moved[i].Area = "guest_room", "Kids room"
		}
	}
	applyAreaEntities(t, eh, moved...)
	eh.waitPendingFn(t, "light.hall", func(e entities.Entity) bool { return e.AreaID == "guest_room" })
	eh.h.push.tick()
	found := false
	for _, f := range frames(c) {
		var m map[string]interface{}
		_ = json.Unmarshal([]byte(f), &m)
		if m["type"] == "entity_state" && reflect.DeepEqual(frameIDs(m), []string{"light.guest_lamp", "light.hall", "switch.guest_heater"}) {
			found = true
		}
	}
	if !found {
		t.Fatal("a device moved into a granted area was not shown at the next tick")
	}
	if got := areaLines(); !reflect.DeepEqual(sorted(got), []string{"light.guest_lamp@guest_room", "light.hall@guest_room", "switch.guest_heater@guest_room"}) {
		t.Fatalf("area audit after the move = %v", got)
	}
	if !strings.Contains(eh.logs.String(), "an area grant now covers a device") {
		t.Fatal("no warning for the moved device")
	}
	// The look-alike area id (case variant) is never covered; security
	// devices in the area are not commandable.
	set := eh.gw.commandableEntities(c)
	if set.has("light.look_alike") || set.has("cover.guest_blind") || set.has("binary_sensor.guest_motion") {
		t.Fatalf("commandable = %v", set.ids)
	}
	// A deny entry wins over the area grant at once.
	setMemberHome(t, root, "m_ana", true, &members.HomeGrants{Areas: []string{"guest_room"}, MaxTier: "confirm", Deny: []string{"switch.guest_heater"}})
	if got := frameIDs(eh.entityFrame(t, c)); !reflect.DeepEqual(got, []string{"light.guest_lamp", "light.hall"}) {
		t.Fatalf("after deny: %v", got)
	}
	wantEntityResult(t, eh.command(t, c, entityCmd("d", "switch.guest_heater", "turn_on", "", "", "")), "d", "switch.guest_heater", entities.CodeNotShown)
}

func sorted(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// A garage door can be granted by its id with max_tier confirm (never by
// the area), and then asks the member to confirm.
func TestMemberEntities_GarageByIDWithConfirm(t *testing.T) {
	eh, root := memberEntityHarness(t, &members.HomeGrants{Areas: []string{"garage"}, MaxTier: "confirm"})
	if err := eh.h.reg.Register(areaSource{}, 0); err != nil {
		t.Fatal(err)
	}
	applyAreaEntities(t, eh, entities.Entity{ID: "cover.big_door", Name: "Door", AreaID: "garage", Area: "Garage",
		DeviceClass: "garage", Capabilities: []string{entities.CapPosition}})
	eh.setCanvas(t, memberSession, "cover.big_door")
	c := memberHomeClient(eh.gw, "ana", "m_ana", true)
	c.SetSessionKey(memberSession)
	eh.gw.helloEntities(c, true)
	if got := frameIDs(eh.entityFrame(t, c)); len(got) != 0 {
		t.Fatalf("an area grant covered a garage door: %v", got)
	}
	setMemberHome(t, root, "m_ana", true, &members.HomeGrants{Entities: []string{"cover.big_door"}, MaxTier: "confirm"})
	if got := frameIDs(eh.entityFrame(t, c)); !reflect.DeepEqual(got, []string{"cover.big_door"}) {
		t.Fatalf("by id: %v", got)
	}
	if r := eh.command(t, c, entityCmd("g", "cover.big_door", "open", "", "", "")); r["needs"] != entities.NeedsConfirm {
		t.Fatalf("garage door tap: %v", r)
	}
}

// Low 1: Admit checks the grant again right before execution: a device
// moved to a higher tier after the shown set was computed is refused as
// not shown.
func TestMemberAdmit_RechecksGrant(t *testing.T) {
	eh, _ := memberEntityHarness(t, &members.HomeGrants{Entities: []string{"light.kitchen_ceiling"}})
	ana, _ := principal.Member("m_ana")
	admit := eh.gw.memberAdmit(ana, "light.kitchen_ceiling")
	if err := admit(); err != nil {
		t.Fatalf("granted: %v", err)
	}
	pol, err := entities.NewPolicy(entities.ControlConfig{Allow: []string{"lock.front_door", "alarm_control_panel.house"},
		Entities: map[string]entities.EntityOverride{"light.kitchen_ceiling": {Tier: entities.TierConfirm}}})
	if err != nil {
		t.Fatal(err)
	}
	eh.h.reg.SetPolicy(pol)
	err = admit()
	var coded *entities.Error
	if !errors.As(err, &coded) || coded.Code != entities.CodeNotShown {
		t.Fatalf("after the tier change: %v", err)
	}
}

// Low 2: a member using up a device's command limits never makes the
// owner's taps rate_limited.
func TestMemberEntities_OwnerNotLimitedByMembers(t *testing.T) {
	eh, _ := memberEntityHarness(t, &members.HomeGrants{Entities: []string{"light.kitchen_ceiling"}})
	pol, err := entities.NewPolicy(entities.ControlConfig{Allow: []string{"lock.front_door", "alarm_control_panel.house"},
		Rate: entities.RateConfig{PerEntityBurst: 1, PerEntityPerMinute: 1, GlobalBurst: 1, GlobalPerMinute: 1}})
	if err != nil {
		t.Fatal(err)
	}
	eh.h.reg.SetPolicy(pol)
	c := memberEntityClient(t, eh, "ana")
	eh.entityFrame(t, c)
	wantEntityResult(t, eh.command(t, c, entityCmd("m1", "light.kitchen_ceiling", "turn_on", "", "", "")), "m1", "light.kitchen_ceiling", "ok")
	wantEntityResult(t, eh.command(t, c, entityCmd("m2", "light.kitchen_ceiling", "turn_off", "", "", "")), "m2", "light.kitchen_ceiling", entities.CodeRateLimited)
	owner := eh.client(t, "owner", eh.key)
	wantEntityResult(t, eh.command(t, owner, entityCmd("o1", "light.kitchen_ceiling", "turn_off", "", "", "")), "o1", "light.kitchen_ceiling", "ok")
}

// A confirm token issued on one member's connection is useless on
// another member's connection, even for the same device and command.
func TestMemberEntities_ConfirmTokenBoundToConnection(t *testing.T) {
	eh, root := memberEntityHarness(t, &members.HomeGrants{Entities: []string{"cover.garage_door"}, MaxTier: "confirm"})
	setMemberHome(t, root, "m_bo", true, &members.HomeGrants{Entities: []string{"cover.garage_door"}, MaxTier: "confirm"})
	ana := memberEntityClient(t, eh, "ana")
	eh.setCanvas(t, "ws_member_bo", "cover.garage_door")
	bo := memberHomeClient(eh.gw, "bo", "m_bo", true)
	bo.SetSessionKey("ws_member_bo")
	eh.gw.helloEntities(bo, true)
	r := eh.command(t, ana, entityCmd("a1", "cover.garage_door", "open", "", "", ""))
	tok, _ := r["confirm_token"].(string)
	if r["needs"] != entities.NeedsConfirm || tok == "" {
		t.Fatalf("ana's first tap: %v", r)
	}
	pubs := len(eh.mqtt.published())
	r = eh.command(t, bo, entityCmd("b1", "cover.garage_door", "open", "", tok, ""))
	if r["ok"] == true || r["needs"] != entities.NeedsConfirm || len(eh.mqtt.published()) != pubs {
		t.Fatalf("bo used ana's token: %v", r)
	}
}

// Low 9: a member's tap refused before the commander (no grant: denied)
// is in the member audit.
func TestMemberEntities_EarlyRefusalAudited(t *testing.T) {
	eh, root := memberEntityHarness(t, nil)
	c := memberEntityClient(t, eh, "ana")
	wantEntityResult(t, eh.command(t, c, entityCmd("r", "light.kitchen_ceiling", "turn_on", "", "", "")), "r", "light.kitchen_ceiling", entities.CodeDenied)
	for _, e := range auditEvents(t, root, "m_ana") {
		if e.Event == members.EventEntity && e.Reason == "denied" && e.Item == "light.kitchen_ceiling" {
			return
		}
	}
	t.Fatal("early refusal not audited")
}

// Low 10: each member's home has its own rev sequence.
func TestMemberHome_PerMemberRevs(t *testing.T) {
	ph := newPagesHarness(t)
	wireMemberHome(ph)
	root := enableTestMembers(t, ph.gw, "m_ana", "m_bo")
	setMemberHome(t, root, "m_ana", true, nil)
	setMemberHome(t, root, "m_bo", true, nil)
	ana := memberHomeClient(ph.gw, "ana", "m_ana", true)
	bo := memberHomeClient(ph.gw, "bo", "m_bo", true)
	revs := func(c *Client) []float64 {
		var out []float64
		for _, m := range homeFrames(t, frames(c)) {
			out = append(out, m["rev"].(float64))
		}
		return out
	}
	ph.gw.sendMemberHome(ana)
	ph.gw.sendMemberHome(bo)
	ph.gw.sendMemberHome(ana)
	if got := revs(ana); !reflect.DeepEqual(got, []float64{1, 2}) {
		t.Fatalf("ana revs = %v", got)
	}
	if got := revs(bo); !reflect.DeepEqual(got, []float64{1}) {
		t.Fatalf("bo revs = %v", got)
	}
}

// Low 8: a member's connection is checked every second whatever runs:
// a member whose home is switched off gets one empty home; a disabled
// member gets an empty home and is disconnected.
func TestMemberWatch(t *testing.T) {
	ph := newPagesHarness(t)
	wireMemberHome(ph)
	root := enableTestMembers(t, ph.gw, "m_ana")
	setMemberHome(t, root, "m_ana", true, nil)
	if _, err := ph.hub.ApplyMemberHome("m_ana", &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "mine",
		Root: surface.Node{"type": "divider"}}}); err != nil {
		t.Fatal(err)
	}
	c := memberHomeClient(ph.gw, "ana", "m_ana", true)
	_ = frames(c)
	ph.gw.checkMemberConnections()
	if fs := frames(c); len(fs) != 0 {
		t.Fatalf("nothing changed, yet sent %v", fs)
	}
	setMemberHome(t, root, "m_ana", false, nil)
	ph.gw.checkMemberConnections()
	ph.gw.checkMemberConnections()
	snaps := homeFrames(t, frames(c))
	if len(snaps) != 1 || snaps[0]["widgets"] != nil {
		t.Fatalf("home off: %v", snaps)
	}
	setMemberHome(t, root, "m_ana", true, nil)
	ph.gw.checkMemberConnections()
	setMemberDisabled(t, root, "m_ana")
	ph.gw.checkMemberConnections()
	snaps = homeFrames(t, frames(c))
	if len(snaps) != 1 || snaps[0]["widgets"] != nil {
		t.Fatalf("disabled: %v", snaps)
	}
	refused := false
	for _, e := range auditEvents(t, root, "m_ana") {
		if e.Event == members.EventIngressRefused {
			refused = true
		}
	}
	if !refused {
		t.Fatal("disabled member's connection was not closed (no ingress refusal)")
	}
}
