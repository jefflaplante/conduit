package ha

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"conduit/internal/entities"
)

// Scenes and scripts (home contract v1.5).

func TestNormalizeSceneAndScript(t *testing.T) {
	cases := []struct {
		name, domain, state, attrs string
		wantState                  string
		wantOK                     bool
		lastRun                    any // nil: absent
	}{
		{"scene activated", "scene", "2026-01-01T10:00:00.123456+00:00", `{"entity_id":["light.a"],"id":"1"}`, "idle", true, "2026-01-01T10:00:00Z"},
		{"scene offset", "scene", "2026-01-01T12:30:00+02:00", "", "idle", true, "2026-01-01T10:30:00Z"},
		{"scene never activated", "scene", "unknown", "", "idle", true, nil},
		{"scene garbage", "scene", "yesterday-ish", "", "idle", true, nil},
		{"scene long", "scene", "2026-01-01T10:00:00.123456789012345678+00:00", "", "idle", true, nil},
		{"scene before 1970", "scene", "1960-01-01T00:00:00Z", "", "idle", true, nil},
		{"scene unavailable", "scene", "unavailable", "", "unknown", false, nil},
		{"script running", "script", "on", `{"last_triggered":"2026-01-01T09:59:58.5+00:00","mode":"single","current":1}`, "running", true, "2026-01-01T09:59:58Z"},
		{"script idle", "script", "off", `{"last_triggered":null}`, "idle", true, nil},
		{"scene with a battery", "scene", "unknown", `{"battery_level":50,"link_quality":80}`, "idle", true, nil},
		{"script with a battery", "script", "off", `{"battery_level":50}`, "idle", true, nil},
		{"script bad last_triggered", "script", "off", "{\"last_triggered\":\"\u202e2026\"}", "idle", true, nil},
		{"script number last_triggered", "script", "off", `{"last_triggered":12}`, "idle", true, nil},
		{"script unknown", "script", "unknown", "", "unknown", false, nil},
		{"script unavailable", "script", "unavailable", "", "unknown", false, nil},
		{"script odd state", "script", "paused", "", "unknown", false, nil},
	}
	for _, c := range cases {
		var a map[string]any
		if c.attrs != "" {
			a = attrs(t, c.attrs)
		}
		v := normalize(c.domain, st(c.domain+".x", c.state, a), nil)
		if v.state != c.wantState || v.ok != c.wantOK {
			t.Errorf("%s: state %q ok %v", c.name, v.state, v.ok)
		}
		if got := v.attrs["last_run"]; got != c.lastRun {
			t.Errorf("%s: last_run %v, want %v", c.name, got, c.lastRun)
		}
		for k := range v.attrs {
			if k != "last_run" {
				t.Errorf("%s: attribute %s taken from home assistant", c.name, k)
			}
		}
		if !v.spec.settable || !reflect.DeepEqual(v.caps, []string{entities.CapRun}) {
			t.Errorf("%s: spec %+v caps %v", c.name, v.spec, v.caps)
		}
	}
	// unavailable after a good state keeps it and marks the view not ok.
	prev := normalize("script", st("script.x", "on", nil), nil)
	if v := normalize("script", st("script.x", "unavailable", nil), &prev); v.ok || v.state != "running" {
		t.Errorf("kept %+v", v)
	}
}

func TestSelectScenesAndScripts(t *testing.T) {
	states := func(t *testing.T) []StateEvent {
		return []StateEvent{
			st("scene.movie_night", "2026-01-01T10:00:00+00:00", attrs(t, `{"friendly_name":"Movie night"}`)),
			st("scene.hidden", "unknown", nil),
			st("script.goodnight", "off", attrs(t, `{"friendly_name":"Goodnight"}`)),
			st("script.private_thing", "off", nil),
			st("sensor.water_flow", "3", nil),
			st("binary_sensor.back_door", "off", nil),
			st("light.kitchen_ceiling", "on", nil),
		}
	}
	entries := []RegistryEntry{
		{EntityID: "scene.movie_night", Platform: "homeassistant", UniqueID: "s1"},
		{EntityID: "scene.hidden", HiddenBy: "user"},
		{EntityID: "script.goodnight", Platform: "script", UniqueID: "goodnight"},
		{EntityID: "script.private_thing"},
		{EntityID: "sensor.water_flow"}, {EntityID: "binary_sensor.back_door"}, {EntityID: "light.kitchen_ceiling"},
	}
	// Default domains take both; hidden and excluded ones are skipped.
	s, reg, _ := newSource(t, &Config{Exclude: []string{"script.private_*"}})
	must(t, setRegs(s, entries, nil, nil))
	must(t, s.SetStates(states(t)))
	want := []string{"binary_sensor.back_door", "light.kitchen_ceiling", "scene.movie_night", "script.goodnight", "sensor.water_flow"}
	if got := ids(reg); !reflect.DeepEqual(got, want) {
		t.Fatalf("taken %v", got)
	}
	sc := get(t, reg, "scene.movie_night")
	if sc.State != "idle" || !sc.Available || !sc.Controllable || sc.Tier != entities.TierConfirm || sc.Name != "Movie night" ||
		sc.Attributes["last_run"] != "2026-01-01T10:00:00Z" || sc.Identity != "ha:homeassistant:s1" {
		t.Errorf("scene %+v", sc)
	}
	if sp := get(t, reg, "script.goodnight"); sp.State != "idle" || sp.Tier != entities.TierConfirm || !sp.Controllable {
		t.Errorf("script %+v", sp)
	}

	// max_entities: scenes and scripts are taken after the binary sensors
	// and before the sensors.
	for max, want := range map[int][]string{
		2: {"binary_sensor.back_door", "light.kitchen_ceiling"},
		3: {"binary_sensor.back_door", "light.kitchen_ceiling", "scene.movie_night"},
		4: {"binary_sensor.back_door", "light.kitchen_ceiling", "scene.movie_night", "script.goodnight"},
	} {
		s2, reg2, _ := newSource(t, &Config{MaxEntities: max})
		must(t, setRegs(s2, entries, nil, nil))
		must(t, s2.SetStates(states(t)))
		if got := ids(reg2); !reflect.DeepEqual(got, want) {
			t.Errorf("max_entities %d took %v", max, got)
		}
	}

	// A narrowed domains list without them takes none.
	s3, reg3, _ := newSource(t, &Config{Domains: []string{"light"}})
	must(t, setRegs(s3, entries, nil, nil))
	must(t, s3.SetStates(states(t)))
	if got := ids(reg3); !reflect.DeepEqual(got, []string{"light.kitchen_ceiling"}) {
		t.Errorf("domains [light] took %v", got)
	}
	if err := (Config{Domains: []string{"scene", "script"}}).Validate(); err != nil {
		t.Errorf("domains scene, script: %v", err)
	}
}

func sceneFixture(t *testing.T) (*Source, *entities.Registry, *fakeCaller) {
	t.Helper()
	s, reg, fc := newSource(t, nil)
	must(t, setRegs(s, []RegistryEntry{
		{EntityID: "scene.movie_night", Platform: "homeassistant", UniqueID: "s1"},
		{EntityID: "script.goodnight", Platform: "script", UniqueID: "goodnight"},
	}, nil, nil))
	must(t, s.SetStates([]StateEvent{
		st("scene.movie_night", "unknown", nil),
		st("script.goodnight", "on", attrs(t, `{"mode":"single"}`)), // running: the call still goes out
	}))
	return s, reg, fc
}

// run is scene.turn_on / script.turn_on with entity_id alone.
func TestRunServiceCall(t *testing.T) {
	s, reg, fc := sceneFixture(t)
	for _, id := range []string{"scene.movie_night", "script.goodnight"} {
		e := get(t, reg, id)
		must(t, s.Execute(context.Background(), e, entities.Command{Entity: id, Action: entities.ActionRun}))
	}
	want := []recorded{
		{"scene", "turn_on", map[string]any{"entity_id": "scene.movie_night"}},
		{"script", "turn_on", map[string]any{"entity_id": "script.goodnight"}},
	}
	if got := fc.recorded(); !reflect.DeepEqual(got, want) {
		t.Fatalf("calls %+v", got)
	}
	// Execute itself refuses a value or another action (defence in depth:
	// the commander refuses them first).
	e := get(t, reg, "script.goodnight")
	for _, c := range []entities.Command{
		{Entity: e.ID, Action: entities.ActionRun, Value: map[string]any{"variables": map[string]any{"a": 1}}},
		{Entity: e.ID, Action: entities.ActionRun, Value: map[string]any{"transition": 2}},
		{Entity: e.ID, Action: entities.ActionTurnOn},
		{Entity: e.ID, Action: entities.ActionTurnOff},
	} {
		if err := s.Execute(context.Background(), e, c); entities.CodeOf(err) != entities.CodeInvalid {
			t.Errorf("%+v: %v", c, err)
		}
	}
	if n := len(fc.recorded()); n != 2 {
		t.Errorf("%d calls", n)
	}
}

// The gates every Home Assistant command passes apply to run unchanged.
func TestRunGates(t *testing.T) {
	run := func(s *Source, e entities.Entity) error {
		return s.Execute(context.Background(), e, entities.Command{Entity: e.ID, Action: entities.ActionRun})
	}
	// Socket down.
	s, reg, fc := sceneFixture(t)
	e := get(t, reg, "scene.movie_night")
	must(t, s.SetConnected(false))
	if err := run(s, e); entities.CodeOf(err) != entities.CodeUnavailable || !strings.Contains(err.Error(), "websocket") {
		t.Errorf("socket down: %v", err)
	}
	// Pending registry mark.
	s, reg, fc2 := sceneFixture(t)
	e = get(t, reg, "scene.movie_night")
	must(t, s.RegistryChanged("scene.movie_night"))
	if err := run(s, e); entities.CodeOf(err) != entities.CodeUnavailable || !strings.Contains(err.Error(), "pending") {
		t.Errorf("pending: %v", err)
	}
	if get(t, reg, "scene.movie_night").Controllable {
		t.Error("controllable while pending")
	}
	// Identity swap: the id now names another scene.
	s, reg, fc3 := sceneFixture(t)
	e = get(t, reg, "script.goodnight")
	must(t, setRegs(s, []RegistryEntry{{EntityID: "script.goodnight", Platform: "script", UniqueID: "other"}}, nil, nil))
	if err := run(s, e); entities.CodeOf(err) != entities.CodeUnavailable || !strings.Contains(err.Error(), "different device") {
		t.Errorf("swap: %v", err)
	}
	// Unavailable.
	must(t, s.HandleState(st("scene.movie_night", "unavailable", nil)))
	if e := get(t, reg, "scene.movie_night"); e.Available {
		t.Errorf("unavailable scene %+v", e)
	} else if err := run(s, e); entities.CodeOf(err) != entities.CodeUnavailable {
		t.Errorf("unavailable: %v", err)
	}
	for _, f := range []*fakeCaller{fc, fc2, fc3} {
		if n := len(f.recorded()); n != 0 {
			t.Errorf("%d calls through a closed gate", n)
		}
	}
	// read_only: no caller, nothing controllable.
	reg4 := newRegistry(t)
	s4, err := New(Config{ReadOnly: true}, reg4, nil)
	must(t, err)
	must(t, s4.SetConnected(true))
	must(t, setRegs(s4, []RegistryEntry{{EntityID: "scene.movie_night", Platform: "homeassistant", UniqueID: "s1"}}, nil, nil))
	must(t, s4.SetStates([]StateEvent{st("scene.movie_night", "unknown", nil)}))
	e = get(t, reg4, "scene.movie_night")
	if e.Controllable || e.Tier != entities.TierConfirm {
		t.Errorf("read-only scene %+v", e)
	}
	if err := run(s4, e); entities.CodeOf(err) != entities.CodeNotControllable {
		t.Errorf("read-only: %v", err)
	}
}
