package members

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"conduit/internal/entities"
)

func TestGrantsDecide(t *testing.T) {
	g := &HomeGrants{Entities: []string{"light.guest_room", "cover.guest_garage", "switch.door_relay"},
		Areas: []string{"guest_room"}, Deny: []string{"switch.door_relay", "light.denied"}}
	type c struct {
		id, area, class string
		tier            entities.Tier
		want            Decision
	}
	direct, confirm, locked := entities.TierDirect, entities.TierConfirm, entities.TierLocked
	cases := []c{
		// Area grant: everything in the area but security devices.
		{"switch.heater", "guest_room", "", direct, DecisionArea},
		{"light.reading", "guest_room", "", direct, DecisionArea},
		{"fan.ceiling", "guest_room", "", direct, DecisionArea},
		{"media_player.tv", "guest_room", "", direct, DecisionArea},
		{"sensor.temp", "guest_room", "temperature", direct, DecisionArea},
		{"binary_sensor.leak", "guest_room", "moisture", direct, DecisionArea},
		{"binary_sensor.battery", "guest_room", "battery", direct, DecisionArea},
		// Confirm-tier devices need max_tier confirm.
		{"climate.guest", "guest_room", "", confirm, DecisionTier},
		{"valve.radiator", "guest_room", "", confirm, DecisionTier},
		{"cover.blind", "guest_room", "blind", confirm, DecisionTier},
		// Security devices are never covered by an area.
		{"cover.garage", "guest_room", "garage", direct, DecisionSecurity},
		{"cover.gate", "guest_room", "gate", direct, DecisionSecurity},
		{"cover.door", "guest_room", "door", direct, DecisionSecurity},
		{"cover.mystery", "guest_room", "", direct, DecisionSecurity},
		{"binary_sensor.door", "guest_room", "door", direct, DecisionSecurity},
		{"binary_sensor.motion", "guest_room", "motion", direct, DecisionSecurity},
		{"binary_sensor.presence", "guest_room", "presence", direct, DecisionSecurity},
		{"binary_sensor.window", "guest_room", "window", direct, DecisionSecurity},
		{"binary_sensor.unknown", "guest_room", "", direct, DecisionSecurity},
		{"camera.guest", "guest_room", "", direct, DecisionSecurity},
		{"siren.guest", "guest_room", "", direct, DecisionSecurity},
		{"device_tracker.phone", "guest_room", "", direct, DecisionSecurity},
		{"person.visitor", "guest_room", "", direct, DecisionSecurity},
		// Never grantable, whatever the grant.
		{"lock.guest_door", "guest_room", "", locked, DecisionNever},
		{"alarm_control_panel.house", "guest_room", "", locked, DecisionNever},
		{"scene.guest_evening", "guest_room", "", confirm, DecisionNever},
		{"script.guest_lights", "guest_room", "", confirm, DecisionNever},
		// Granted by id: a security device too (with its tier allowed).
		{"light.guest_room", "", "", direct, DecisionEntity},
		{"cover.guest_garage", "", "garage", confirm, DecisionTier},
		// The deny list wins over entity and area grants.
		{"switch.door_relay", "guest_room", "", direct, DecisionDenied},
		{"light.denied", "guest_room", "", direct, DecisionDenied},
		// Locked tier never; exact area ids only; nothing else granted.
		{"light.override", "guest_room", "", locked, DecisionTier},
		{"light.kitchen", "kitchen", "", direct, DecisionNone},
		{"light.kitchen", "Guest_Room", "", direct, DecisionNone},
		{"light.kitchen", "guest_room\u212a", "", direct, DecisionNone},
		{"light.kitchen", "", "", direct, DecisionNone},
		{"not an id", "guest_room", "", direct, DecisionNone},
	}
	for _, x := range cases {
		e := entities.Entity{ID: x.id, AreaID: x.area, DeviceClass: x.class, Tier: x.tier}
		if got := g.Decide(e); got != x.want {
			t.Errorf("Decide(%s in %q, class %q, %s) = %q, want %q", x.id, x.area, x.class, x.tier, got, x.want)
		}
	}
	// max_tier confirm: confirm-tier devices in the area are covered, and
	// a garage door granted by id is controllable (with confirmation).
	g.MaxTier = "confirm"
	for _, x := range []c{
		{"climate.guest", "guest_room", "", confirm, DecisionArea},
		{"valve.radiator", "guest_room", "", confirm, DecisionArea},
		{"cover.blind", "guest_room", "blind", confirm, DecisionArea},
		{"cover.garage", "guest_room", "garage", confirm, DecisionSecurity},
		{"cover.guest_garage", "", "garage", confirm, DecisionEntity},
	} {
		if got := g.Decide(entities.Entity{ID: x.id, AreaID: x.area, DeviceClass: x.class, Tier: x.tier}); got != x.want {
			t.Errorf("max_tier confirm: Decide(%s) = %q, want %q", x.id, got, x.want)
		}
	}
	if ok, byArea := g.Match(entities.Entity{ID: "switch.heater", AreaID: "guest_room", Tier: direct}); !ok || !byArea {
		t.Error("area match not reported")
	}
	var none *HomeGrants
	if none.Allows(entities.Entity{ID: "light.guest_room", Tier: direct}) {
		t.Error("nil grants allowed something")
	}
	if (&HomeGrants{Deny: []string{"light.x"}}).Allows(entities.Entity{ID: "light.x", Tier: direct}) {
		t.Error("a deny list alone granted something")
	}
}

func TestDenyEntities(t *testing.T) {
	f := &File{}
	if _, err := f.Add("m_ana", "Ana", KindMember, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if err := f.DenyEntities("m_ana", []string{"switch.door_relay"}, false); err != nil {
		t.Fatal(err)
	}
	if err := f.Grant("m_ana", nil, []string{"hall"}); err != nil {
		t.Fatal(err)
	}
	if err := f.DenyEntities("m_ana", []string{"not an id"}, false); err == nil {
		t.Fatal("invalid deny id accepted")
	}
	m, _ := f.Get("m_ana")
	if g := m.Grants(); g == nil || strings.Join(g.Deny, ",") != "switch.door_relay" ||
		g.Allows(entities.Entity{ID: "switch.door_relay", AreaID: "hall", Tier: entities.TierDirect}) {
		t.Fatalf("deny not applied: %+v", g)
	}
	// ungrant --all keeps the deny list.
	if err := f.Ungrant("m_ana", nil, nil, true); err != nil {
		t.Fatal(err)
	}
	if m, _ = f.Get("m_ana"); m.HomeGrants == nil || len(m.HomeGrants.Deny) != 1 || !m.HomeGrants.Empty() {
		t.Fatalf("after ungrant --all: %+v", m.HomeGrants)
	}
	if err := f.DenyEntities("m_ana", []string{"switch.door_relay"}, true); err != nil {
		t.Fatal(err)
	}
	if m, _ = f.Get("m_ana"); m.HomeGrants != nil {
		t.Fatalf("after undeny: %+v", m.HomeGrants)
	}
}

func TestNoteAreaCovered(t *testing.T) {
	root := t.TempDir()
	s := NewStore(root)
	if n, err := s.NoteAreaCovered("m_ana", "light.a"); err != nil || !n {
		t.Fatalf("first = %v %v", n, err)
	}
	if n, _ := s.NoteAreaCovered("m_ana", "light.a"); n {
		t.Fatal("second time reported new")
	}
	if n, _ := NewStore(root).NoteAreaCovered("m_ana", "light.a"); n {
		t.Fatal("restart reported it again")
	}
}

func TestGrantRefusesNeverGrantable(t *testing.T) {
	f := &File{}
	if _, err := f.Add("m_ana", "Ana", KindMember, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"lock.front_door", "alarm_control_panel.house", "scene.movie", "script.goodnight"} {
		if err := f.Grant("m_ana", []string{"light.ok", id}, nil); !errors.Is(err, ErrNotGrantable) {
			t.Errorf("grant %s = %v", id, err)
		}
	}
	if m, _ := f.Get("m_ana"); m.HomeGrants != nil {
		t.Fatalf("a refused grant changed the entry: %+v", m.HomeGrants)
	}
	if err := f.SetMaxTier("m_ana", "locked"); err == nil {
		t.Error("max_tier locked accepted")
	}
	if err := f.Grant("m_ana", nil, []string{"Guest room"}); err == nil {
		t.Fatal("an area display name was stored")
	}
	if err := f.Grant("m_ana", []string{"light.b", "light.a", "light.a"}, []string{"guest"}); err != nil {
		t.Fatal(err)
	}
	if err := f.SetMaxTier("m_ana", "confirm"); err != nil {
		t.Fatal(err)
	}
	m, _ := f.Get("m_ana")
	if g := m.Grants(); g == nil || strings.Join(g.Entities, ",") != "light.a,light.b" || g.MaxTier != "confirm" {
		t.Fatalf("grants = %+v", g)
	}
	if err := f.Ungrant("m_ana", []string{"light.a"}, []string{"guest"}, false); err != nil {
		t.Fatal(err)
	}
	m, _ = f.Get("m_ana")
	if strings.Join(m.HomeGrants.Entities, ",") != "light.b" || len(m.HomeGrants.Areas) != 0 {
		t.Fatalf("after ungrant: %+v", m.HomeGrants)
	}
	if err := f.Ungrant("m_ana", nil, nil, true); err != nil {
		t.Fatal(err)
	}
	if m, _ = f.Get("m_ana"); m.Grants() != nil || m.HomeGrants != nil {
		t.Fatal("ungrant --all left grants")
	}
	if err := f.Grant("m_nobody", []string{"light.a"}, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown member = %v", err)
	}
}

// A hand-edited registry granting a lock is refused as a whole, so every
// member is refused (fail closed) until it is fixed.
func TestRegistryWithLockGrantRefused(t *testing.T) {
	root := t.TempDir()
	raw := `{"version":1,"members":[{"id":"m_ana","display_name":"Ana","kind":"member","created_at":"2026-01-01T00:00:00Z",
	 "limits":{"home":true},"home_grants":{"entities":["light.a","lock.front_door"]}}]}`
	if err := os.MkdirAll(Dir(root), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(Path(root), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(Path(root)); err == nil || !strings.Contains(err.Error(), "never be granted") {
		t.Fatalf("Load = %v", err)
	}
	s := NewStore(root)
	if _, err := s.Check("m_ana"); !errors.Is(err, ErrUnreadable) {
		t.Fatalf("Check = %v", err)
	}
	for _, bad := range []string{`{"max_tier":"locked"}`, `{"areas":[" x"]}`, `{"areas":["Guest room"]}`, `{"entities":["scene.a"]}`} {
		raw := `{"members":[{"id":"m_ana","display_name":"Ana","kind":"member","created_at":"2026-01-01T00:00:00Z","home_grants":` + bad + `}]}`
		if _, err := parse([]byte(raw)); err == nil {
			t.Errorf("parse accepted %s", bad)
		}
	}
}

func TestGuestHasNoMemory(t *testing.T) {
	f := &File{}
	exp := time.Now().Add(time.Hour)
	if _, err := f.Add("m_visitor", "Visitor", KindGuest, time.Now(), &exp); err != nil {
		t.Fatal(err)
	}
	if err := f.SetMemory("m_visitor", true); !errors.Is(err, ErrGuestMemory) {
		t.Fatalf("SetMemory on guest = %v", err)
	}
	if err := f.SetMemory("m_visitor", false); err != nil {
		t.Fatal(err)
	}
	// A hand edit cannot give a guest memory either.
	m := Member{Kind: KindGuest, Limits: Limits{Memory: true}}
	if m.MemoryOn() {
		t.Fatal("guest MemoryOn")
	}
	if !(Member{Kind: KindMember, Limits: Limits{Memory: true}}).MemoryOn() {
		t.Fatal("member MemoryOn false")
	}
}

func TestAdmitEntityCommandPersisted(t *testing.T) {
	root := t.TempDir()
	now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	s := NewStore(root)
	s.SetClock(func() time.Time { return now })
	m := Member{ID: "m_ana", Limits: Limits{EntityCommandsPerHour: 2}}
	for i := 0; i < 2; i++ {
		if err := s.AdmitEntityCommand(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.AdmitEntityCommand(m); !errors.Is(err, ErrEntityRate) {
		t.Fatalf("third = %v", err)
	}
	// A restart keeps the count.
	s2 := NewStore(root)
	s2.SetClock(func() time.Time { return now.Add(time.Minute) })
	if err := s2.AdmitEntityCommand(m); !errors.Is(err, ErrEntityRate) {
		t.Fatalf("after restart = %v", err)
	}
	s2.SetClock(func() time.Time { return now.Add(61 * time.Minute) })
	if err := s2.AdmitEntityCommand(m); err != nil {
		t.Fatalf("after an hour = %v", err)
	}
	if (Limits{}).Effective().EntityCommandsPerHour != DefaultEntityCommandsPerHour {
		t.Fatal("default not applied")
	}
}

// Member device decisions other than "ok" count toward the refusal budget.
func TestAuditEntityRefusalsBudgeted(t *testing.T) {
	a := NewAuditor(t.TempDir())
	at := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
	for i := 0; i < refusalBurst+5; i++ {
		if err := a.Record(Event{Time: at, Event: EventEntity, Principal: "m_ana", Item: "light.x", Reason: "not_shown"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Record(Event{Time: at, Event: EventEntity, Principal: "m_ana", Item: "light.x", Reason: "ok"}); err != nil {
		t.Fatal(err)
	}
	evs, err := ReadAudit(a.Path(), "m_ana")
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != refusalBurst+1 {
		t.Fatalf("%d lines, want %d", len(evs), refusalBurst+1)
	}
}

func TestGenerationChangesWithTheFile(t *testing.T) {
	root := t.TempDir()
	s := NewStore(root)
	g0 := s.Generation()
	if g0 != s.Generation() {
		t.Fatal("generation moved without a change")
	}
	f := &File{}
	if _, err := f.Add("m_ana", "Ana", KindMember, time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	if err := Save(Path(root), f); err != nil {
		t.Fatal(err)
	}
	g1 := s.Generation()
	if g1 == g0 {
		t.Fatal("generation did not change with the file")
	}
	if err := f.Grant("m_ana", []string{"light.a"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := Save(Path(root), f); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(5 * time.Second)
	_ = os.Chtimes(Path(root), future, future)
	if s.Generation() == g1 {
		t.Fatal("generation did not change with a grant")
	}
	var none *Store
	if none.Generation() != 0 {
		t.Fatal("nil store")
	}
}
