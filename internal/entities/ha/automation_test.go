package ha

import (
	"reflect"
	"testing"

	"conduit/internal/entities"
)

// Automations (home contract v1.9).

func TestNormalizeAutomation(t *testing.T) {
	v := normalize("automation", st("automation.x", "on",
		attrs(t, `{"last_triggered":"2026-01-01T09:59:58.5+00:00","current":2,"mode":"parallel","id":"17","battery_level":3}`)), nil)
	want := map[string]any{"last_triggered": "2026-01-01T09:59:58Z", "current": 2.0}
	if v.state != "on" || !v.ok || !reflect.DeepEqual(v.attrs, want) {
		t.Errorf("view %+v", v)
	}
	if !v.spec.settable || !reflect.DeepEqual(v.caps, []string{entities.CapOnOff, entities.CapRun}) {
		t.Errorf("caps %v", v.caps)
	}
	if v := normalize("automation", st("automation.x", "off", attrs(t, `{"last_triggered":null,"current":-1}`)), nil); v.state != "off" || len(v.attrs) != 0 {
		t.Errorf("never run %+v", v)
	}
	if v := normalize("automation", st("automation.x", "unavailable", nil), nil); v.ok {
		t.Error("unavailable is ok")
	}
}

func TestAutomationCommands(t *testing.T) {
	s, reg, fc := newSource(t, nil)
	must(t, setRegs(s, []RegistryEntry{{EntityID: "automation.porch", UniqueID: "1", Platform: "automation"}}, nil, nil))
	must(t, s.SetStates([]StateEvent{st("automation.porch", "on", attrs(t, `{"friendly_name":"Porch"}`))}))
	e := get(t, reg, "automation.porch")
	if e.Tier != entities.TierConfirm || !e.Controllable || !entities.NeverGrantable("automation") {
		t.Fatalf("entity %+v", e)
	}
	for action, service := range map[string]string{"turn_on": "turn_on", "turn_off": "turn_off", "run": "trigger"} {
		before := len(fc.recorded())
		must(t, s.Execute(ctxBG(), e, entities.Command{Entity: e.ID, Action: action}))
		if c := fc.recorded()[before:]; len(c) != 1 || c[0].Domain != "automation" || c[0].Service != service ||
			!reflect.DeepEqual(c[0].Data, map[string]any{"entity_id": "automation.porch"}) {
			t.Errorf("%s: %+v", action, c)
		}
	}
	if err := s.Execute(ctxBG(), e, entities.Command{Entity: e.ID, Action: "run", Value: map[string]any{"skip_condition": false}}); err == nil {
		t.Error("run took a value")
	}
}

const porchConfig = `{"id":"17","alias":"Porch",
 "triggers":[
  {"trigger":"state","entity_id":["binary_sensor.porch","{{ states }}"],"to":"on"},
  {"trigger":"device","device_id":"dev1","domain":"binary_sensor","entity_id":"reg-door","type":"opened"},
  {"trigger":"time","at":"22:00"}],
 "conditions":[{"condition":"state","entity_id":"sensor.not_shown"}],
 "actions":[
  {"condition":"state","entity_id":"sensor.not_shown"},
  {"action":"light.turn_on","target":{"entity_id":"light.porch"},"data":{"brightness_pct":40}},
  {"action":"switch.turn_off","target":{"area_id":"hall"}},
  {"if":[{"condition":"state","entity_id":"sensor.not_shown"}],"then":[{"service":"lock.lock","entity_id":"lock.front"}],
   "else":[{"action":"notify.phone","data":{"message":"private words"}}]},
  {"choose":[{"conditions":[],"sequence":[{"action":"script.goodnight"}]}],"default":[{"scene":"scene.evening"}]},
  {"device_id":"dev2","domain":"light","type":"turn_on"}]}`

func TestRelationsResolved(t *testing.T) {
	s, _, _ := newSource(t, nil)
	regs := []RegistryEntry{
		{EntityID: "automation.porch", UniqueID: "17", Platform: "automation"},
		{EntityID: "automation.odd", UniqueID: "18", Platform: "automation"},
		{EntityID: "binary_sensor.porch", UniqueID: "a", Platform: "x"},
		{EntityID: "binary_sensor.door", UniqueID: "b", Platform: "x", DeviceID: "dev1", RegistryID: "reg-door"},
		{EntityID: "light.porch", UniqueID: "c", Platform: "x"},
		{EntityID: "switch.hall", UniqueID: "d", Platform: "x", AreaID: "hall"},
		{EntityID: "light.hall", UniqueID: "e", Platform: "x", AreaID: "hall"},
		{EntityID: "lock.front", UniqueID: "f", Platform: "x"},
		{EntityID: "script.goodnight", UniqueID: "g", Platform: "x"},
		{EntityID: "scene.evening", UniqueID: "h", Platform: "x"},
		{EntityID: "light.stairs", UniqueID: "i", Platform: "x", DeviceID: "dev2"},
		{EntityID: "sensor.not_shown", UniqueID: "j", Platform: "x", DeviceID: "dev2"},
	}
	must(t, setRegs(s, regs, []Device{{ID: "dev1"}, {ID: "dev2"}}, []Area{{ID: "hall", Name: "Hall"}}))
	var evs []StateEvent
	for _, r := range regs {
		evs = append(evs, st(r.EntityID, "on", nil))
	}
	must(t, s.SetStates(evs))
	told := 0
	s.OnRelations(func() { told++ })
	s.SetRelations(map[string]AutomationRefs{"automation.porch": ParseAutomation([]byte(porchConfig)), "automation.odd": ParseAutomation([]byte(`[]`))})
	got := s.Relations()
	want := []Relation{
		{ID: "automation.odd", Name: "automation.odd", Triggers: []string{}, Targets: []string{}},
		{ID: "automation.porch", Name: "automation.porch", Triggers: []string{"binary_sensor.door", "binary_sensor.porch"},
			Targets: []string{"light.porch", "light.stairs", "lock.front", "scene.evening", "script.goodnight", "switch.hall"}},
	}
	for i := range got {
		got[i].Name = got[i].ID // names are the registry's business
	}
	if told != 1 || !reflect.DeepEqual(got, want) {
		t.Errorf("told %d\n got %+v\nwant %+v", told, got, want)
	}
}

func TestDomainsOrderKeepsSensorsLast(t *testing.T) {
	n := len(Domains)
	if Domains[n-1] != entities.DomainSensor || Domains[n-2] != entities.DomainAutomation || Domains[n-3] != entities.DomainScript {
		t.Errorf("take order %v", Domains)
	}
}
