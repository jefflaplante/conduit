package ha

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"conduit/internal/entities"
)

func ids(reg *entities.Registry) []string {
	var out []string
	for _, e := range reg.List(entities.Filter{}) {
		out = append(out, e.ID)
	}
	return out
}

func TestSelection(t *testing.T) {
	s, reg, _ := newSource(t, &Config{Exclude: []string{"sensor.*_linkquality"}})
	entries := []RegistryEntry{
		{EntityID: "light.kitchen_ceiling", UniqueID: "u-light", DeviceID: "d1"},
		{EntityID: "switch.disabled", DisabledBy: "user"},
		{EntityID: "switch.hidden", HiddenBy: "integration"},
		{EntityID: "switch.config", EntityCategory: "config"},
		{EntityID: "sensor.signal", EntityCategory: "diagnostic"},
		{EntityID: "sensor.bulb_linkquality"},
		{EntityID: "light.zigbee_bulb", Platform: "mqtt", DeviceID: "dz"},
		{EntityID: "sensor.zigbee_bridge_state", Platform: "mqtt", DeviceID: "dbridge"},
		{EntityID: "lock.front_door", DeviceID: "d2"},
		{EntityID: "cover.no_state"},
	}
	devices := []Device{
		{ID: "d1", Name: "Ceiling bulb"},
		{ID: "dz", Name: "Zigbee bulb", Identifiers: [][2]string{{"mqtt", "zigbee2mqtt_0x00158d0001aaaaaa"}}},
		{ID: "dbridge", Name: "Bridge", Identifiers: [][2]string{{"mqtt", "zigbee2mqtt_bridge_0x00124b0000000001"}}},
		{ID: "d2", Name: "Door", Identifiers: [][2]string{{"mqtt", "other_0x1"}, {"zwave_js", "1-2"}}},
	}
	must(t, setRegs(s, entries, devices, nil))
	var states []StateEvent
	for _, e := range entries {
		if e.EntityID != "cover.no_state" {
			states = append(states, st(e.EntityID, "on", nil))
		}
	}
	states[len(states)-1] = st("lock.front_door", "locked", nil)
	states = append(states,
		st("sensor.Bad_ID", "1", nil), st("automation.morning", "on", nil), st("media_player.tv", "playing", nil))
	must(t, s.SetStates(states))

	want := []string{"light.kitchen_ceiling", "lock.front_door"}
	if got := ids(reg); !reflect.DeepEqual(got, want) {
		t.Fatalf("taken %v, want %v", got, want)
	}
	wantStats := Stats{Taken: 2, Disabled: 1, Hidden: 1, Category: 2, Excluded: 1, InvalidID: 1, Zigbee: 2, NoState: 1, OtherDomain: 2}
	if got := s.Stats(); got != wantStats {
		t.Errorf("stats %+v\nwant  %+v", got, wantStats)
	}
	if got := s.ZigbeeIEEE(); !reflect.DeepEqual(got, []string{"0x00158d0001aaaaaa"}) {
		t.Errorf("ZigbeeIEEE = %v", got)
	}

	// include_diagnostic and zigbee: home_assistant.
	s2, reg2, _ := newSource(t, &Config{IncludeDiagnostic: true, Zigbee: ZigbeeViaHA})
	must(t, setRegs(s2, entries, devices, nil))
	must(t, s2.SetStates(states))
	for _, id := range []string{"sensor.signal", "light.zigbee_bulb", "sensor.zigbee_bridge_state"} {
		if _, ok := reg2.Get(id); !ok {
			t.Errorf("%s not taken", id)
		}
	}
	if _, ok := reg2.Get("switch.config"); ok {
		t.Error("config entity taken")
	}

	// domains narrows.
	s3, reg3, _ := newSource(t, &Config{Domains: []string{"lock"}})
	must(t, setRegs(s3, entries, devices, nil))
	must(t, s3.SetStates(states))
	if got := ids(reg3); !reflect.DeepEqual(got, []string{"lock.front_door"}) {
		t.Errorf("domains [lock] took %v", got)
	}
}

func TestNamesAreasDevice(t *testing.T) {
	s, reg, _ := newSource(t, nil)
	must(t, setRegs(s, []RegistryEntry{
		{EntityID: "lock.front_door", OriginalName: "Lock", DeviceID: "d1"},
		{EntityID: "sensor.front_door_battery", OriginalName: "Battery", DeviceID: "d1", AreaID: "porch"},
		{EntityID: "light.a", Name: "  Reading\u202e lamp ", OriginalName: "Orig", DeviceID: "d2"},
		{EntityID: "light.b", OriginalName: "Ceiling", DeviceID: "d2"},
		{EntityID: "light.c", DeviceID: "d3"},
		{EntityID: "light.d"},
	}, []Device{{ID: "d1", Name: "Front door", AreaID: "hall"}, {ID: "d2", Name: "Lamp   device\n", AreaID: "hall"}, {ID: "d3", Name: "Ceiling"}},
		[]Area{{ID: "porch", Name: "Porch"}, {ID: "hall", Name: "Hall"}}))
	must(t, s.SetStates([]StateEvent{
		st("lock.front_door", "locked", nil),
		st("sensor.front_door_battery", "90", map[string]any{"friendly_name": "Front door Battery"}),
		st("light.a", "on", nil),
		st("light.b", "on", map[string]any{"friendly_name": "Lamp device Ceiling (renamed)"}),
		st("light.c", "on", nil),
		st("light.d", "on", nil),
	}))
	for id, want := range map[string][3]string{
		"lock.front_door":           {"Front door Lock", "Hall", "Front door"},
		"sensor.front_door_battery": {"Front door Battery", "Porch", "Front door"},
		"light.a":                   {"Reading lamp", "Hall", "Lamp device"},
		"light.b":                   {"Lamp device Ceiling (renamed)", "Hall", "Lamp device"},
		"light.c":                   {"Ceiling", "", "Ceiling"},
		"light.d":                   {"light.d", "", ""},
	} {
		e := get(t, reg, id)
		if got := [3]string{e.Name, e.Area, e.Device}; got != want {
			t.Errorf("%s: %q, want %q", id, got, want)
		}
	}
}

func TestIdentity(t *testing.T) {
	s, reg, _ := newSource(t, nil)
	long := strings.Repeat("u", 200)
	must(t, setRegs(s, []RegistryEntry{
		{EntityID: "light.a", Platform: "template", UniqueID: "1"},
		{EntityID: "light.c", Platform: "hue", UniqueID: "1"},
		{EntityID: "light.long1", Platform: "x", UniqueID: long + "1"},
		{EntityID: "light.long2", Platform: "x", UniqueID: long + "2"},
	}, nil, nil))
	must(t, s.SetStates([]StateEvent{st("light.a", "on", nil), st("light.b", "on", nil), st("light.c", "on", nil),
		st("light.long1", "on", nil), st("light.long2", "on", nil)}))
	if a, c := get(t, reg, "light.a").Identity, get(t, reg, "light.c").Identity; a != "ha:template:1" || c != "ha:hue:1" {
		t.Errorf("same unique id on two platforms: %q %q", a, c)
	}
	if got := get(t, reg, "light.b").Identity; got != "ha:light.b" {
		t.Errorf("entity id identity = %q", got)
	}
	l1, l2 := get(t, reg, "light.long1").Identity, get(t, reg, "light.long2").Identity
	if l1 == l2 || len(l1) > maxIdentityLen || !strings.HasPrefix(l1, hashedIdentity) {
		t.Errorf("long identities %q %q", l1, l2)
	}
}

func TestFullDumpRemovesVanished(t *testing.T) {
	s, reg, _ := newSource(t, nil)
	must(t, s.SetStates([]StateEvent{st("light.a", "on", nil), st("switch.b", "off", nil), st("sensor.c", "1", nil)}))
	must(t, s.SetStates([]StateEvent{st("switch.b", "on", nil)}))
	if got := ids(reg); !reflect.DeepEqual(got, []string{"switch.b"}) {
		t.Fatalf("after dump: %v", got)
	}
	if get(t, reg, "switch.b").State != "on" {
		t.Error("state not updated by the dump")
	}
}

func TestHandleState(t *testing.T) {
	s, reg, _ := newSource(t, nil)
	must(t, s.SetStates([]StateEvent{st("light.a", "off", nil)}))
	must(t, s.HandleState(st("light.a", "on", map[string]any{"brightness": 128.0, "supported_color_modes": []any{"brightness"}})))
	if e := get(t, reg, "light.a"); e.State != "on" || e.Attributes["brightness"] != 50.0 {
		t.Errorf("update: %+v", e)
	}
	must(t, s.HandleState(st("switch.new", "on", nil)))
	get(t, reg, "switch.new")
	must(t, s.HandleState(StateEvent{EntityID: "switch.new", Removed: true}))
	if _, ok := reg.Get("switch.new"); ok {
		t.Error("removed entity still present")
	}
	must(t, s.HandleState(StateEvent{EntityID: "switch.never", Removed: true}))
	must(t, s.HandleState(st("automation.x", "on", nil)))
	// unavailable keeps the last good values.
	must(t, s.HandleState(st("light.a", "unavailable", map[string]any{"restored": true})))
	if e := get(t, reg, "light.a"); e.Available || e.State != "on" || e.Attributes["brightness"] != 50.0 {
		t.Errorf("unavailable: %+v", e)
	}
	if s.LastEvent().IsZero() {
		t.Error("LastEvent not recorded")
	}
}

func TestSetConnected(t *testing.T) {
	s, reg, fc := newSource(t, nil)
	must(t, s.SetStates([]StateEvent{st("switch.a", "on", nil)}))
	must(t, s.SetConnected(true))
	if !get(t, reg, "switch.a").Available {
		t.Fatal("not available after the dump")
	}
	must(t, s.SetConnected(false))
	e := get(t, reg, "switch.a")
	if e.Available || e.State != "on" {
		t.Fatalf("after disconnect: %+v", e)
	}
	if s.Connected() || s.Live() {
		t.Error("health getters")
	}
	if err := s.Execute(ctxBG(), e, entities.Command{Entity: "switch.a", Action: "turn_off"}); entities.CodeOf(err) != entities.CodeUnavailable {
		t.Errorf("Execute while down: %v", err)
	}
	must(t, s.SetConnected(true))
	must(t, s.HandleState(st("switch.a", "off", nil)))
	if get(t, reg, "switch.a").Available {
		t.Error("available again before a full dump")
	}
	must(t, s.SetStates([]StateEvent{st("switch.a", "off", nil)}))
	if e := get(t, reg, "switch.a"); !e.Available || e.State != "off" {
		t.Errorf("after resync: %+v", e)
	}
	if len(fc.recorded()) != 0 {
		t.Error("unexpected calls")
	}
}

func TestReadOnlyWithoutCaller(t *testing.T) {
	reg := newRegistry(t)
	s, err := New(Config{}, reg, nil)
	must(t, err)
	must(t, s.SetStates([]StateEvent{st("switch.a", "on", nil)}))
	e := get(t, reg, "switch.a")
	if e.Controllable {
		t.Error("controllable without a caller")
	}
	if err := s.Execute(ctxBG(), e, entities.Command{Entity: "switch.a", Action: "turn_off"}); entities.CodeOf(err) != entities.CodeNotControllable {
		t.Errorf("Execute: %v", err)
	}
	if _, err := New(Config{}, reg, nil); err == nil {
		t.Error("duplicate source name registered")
	}
	if _, err := New(Config{Name: "ha2", Domains: []string{"x"}}, reg, nil); err == nil {
		t.Error("invalid config accepted")
	}
}

func TestUnitSystem(t *testing.T) {
	s, reg, _ := newSource(t, nil)
	must(t, s.SetStates([]StateEvent{st("climate.hallway", "heat", map[string]any{"current_temperature": 20.0})}))
	if _, ok := get(t, reg, "climate.hallway").Attributes["unit"]; ok {
		t.Error("unit before get_config")
	}
	must(t, s.SetUnitSystem("°F"))
	if u := get(t, reg, "climate.hallway").Attributes["unit"]; u != "°F" {
		t.Errorf("unit = %v", u)
	}
	if err := s.SetUnitSystem("K"); err == nil {
		t.Error("bad unit accepted")
	}
}

// 5,000 entities: the cap holds, controllable domains go first, and the
// same input in another order takes the same entities.
func TestBounds(t *testing.T) {
	var states []StateEvent
	for i := 0; i < 4000; i++ {
		states = append(states, st(fmt.Sprintf("sensor.s%04d", i), "1", nil))
	}
	for i := 0; i < 1000; i++ {
		states = append(states, st(fmt.Sprintf("switch.w%04d", i), "on", nil))
	}
	s, reg, _ := newSource(t, &Config{MaxEntities: 1500})
	must(t, s.SetStates(states))
	got := ids(reg)
	if len(got) != 1500 {
		t.Fatalf("taken %d", len(got))
	}
	if st := s.Stats(); st.Taken != 1500 || st.OverLimit != 3500 {
		t.Errorf("stats %+v", st)
	}
	if _, ok := reg.Get("switch.w0999"); !ok {
		t.Error("a switch was cut before sensors")
	}
	if _, ok := reg.Get("sensor.s0499"); !ok {
		t.Error("sensor.s0499 not taken")
	}
	if _, ok := reg.Get("sensor.s0500"); ok {
		t.Error("sensor.s0500 taken")
	}
	rev := make([]StateEvent, len(states))
	for i := range states {
		rev[len(states)-1-i] = states[i]
	}
	s2, reg2, _ := newSource(t, &Config{MaxEntities: 1500})
	must(t, s2.SetStates(rev))
	if !reflect.DeepEqual(ids(reg2), got) {
		t.Error("selection depends on input order")
	}
	// Removing a taken switch lets the next sensor in.
	must(t, s.HandleState(StateEvent{EntityID: "switch.w0000", Removed: true}))
	if _, ok := reg.Get("sensor.s0500"); !ok {
		t.Error("freed place not filled")
	}
	// The tracking bound (4 x max) drops the rest of a huge dump.
	s3, _, _ := newSource(t, &Config{MaxEntities: 1000})
	must(t, s3.SetStates(states))
	if st := s3.Stats(); st.Untracked != 1000 || st.Taken != 1000 {
		t.Errorf("tracking bound stats %+v", st)
	}
	must(t, s3.HandleState(st("sensor.zzz", "1", nil)))
	if st := s3.Stats(); st.Untracked != 1001 {
		t.Errorf("untracked event not counted: %+v", st)
	}
}
