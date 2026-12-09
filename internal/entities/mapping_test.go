package entities

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestMappingValidation(t *testing.T) {
	bad := []struct {
		cfg MappingConfig
		msg string
	}{
		{MappingConfig{ID: "sensor.Flow", Topic: "a"}, "not a valid entity id"},
		{MappingConfig{ID: "switch.pump", Topic: "a"}, "read-only"},
		{MappingConfig{ID: "sensor.flow", Topic: "home/+/flow"}, "without wildcards"},
		{MappingConfig{ID: "sensor.flow", Topic: "home/#"}, "without wildcards"},
		{MappingConfig{ID: "sensor.flow", Topic: ""}, "exact topic"},
		{MappingConfig{ID: "sensor.flow", Topic: "a", Path: "a..b"}, "path segment"},
		{MappingConfig{ID: "sensor.flow", Topic: "a", Path: "a.b c"}, "path segment"},
		{MappingConfig{ID: "sensor.flow", Topic: "a", Path: "a.b.c.d.e.f.g.h.i"}, "segments"},
		{MappingConfig{ID: "sensor.flow", Topic: "a", Binary: &BinaryMapping{On: "1", Off: "0"}}, "only for binary_sensor"},
		{MappingConfig{ID: "binary_sensor.leak", Topic: "a"}, "binary.on"},
		{MappingConfig{ID: "binary_sensor.leak", Topic: "a", Binary: &BinaryMapping{On: "1", Off: "1"}}, "distinct"},
		{MappingConfig{ID: "sensor.flow", Topic: "a", StaleAfter: Duration(-time.Second)}, "negative"},
	}
	for _, c := range bad {
		_, err := NewMappings("", []MappingConfig{c.cfg}, newReg(t, RegistryOptions{}), 0, nil)
		if err == nil || !strings.Contains(err.Error(), c.msg) {
			t.Errorf("%+v: err %v want %q", c.cfg, err, c.msg)
		}
	}
	dup := []MappingConfig{{ID: "sensor.a", Topic: "x"}, {ID: "sensor.a", Topic: "y"}}
	if _, err := NewMappings("", dup, newReg(t, RegistryOptions{}), 0, nil); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("duplicate id: %v", err)
	}
	var cfg MappingConfig
	if err := json.Unmarshal([]byte(`{"id":"sensor.a","topic":"x","stale_after":"10m"}`), &cfg); err != nil || time.Duration(cfg.StaleAfter) != 10*time.Minute {
		t.Errorf("stale_after: %v %v", cfg.StaleAfter, err)
	}
	if b, _ := json.Marshal(cfg.StaleAfter); string(b) != `"10m0s"` {
		t.Errorf("marshal %s", b)
	}
	if err := json.Unmarshal([]byte(`{"stale_after":600}`), &cfg); err == nil {
		t.Error("numeric duration accepted")
	}
	if err := json.Unmarshal([]byte(`{"stale_after":"soon"}`), &cfg); err == nil {
		t.Error("bad duration accepted")
	}
}

func TestMappingSource(t *testing.T) {
	clock := newClock()
	reg := newReg(t, RegistryOptions{Now: clock.Now})
	cfgs := []MappingConfig{
		{ID: "sensor.water_flow", Name: "Water flow", Topic: "home/water", Path: "flow", Unit: "L/min", DeviceClass: "volume_flow_rate", StaleAfter: Duration(5 * time.Minute)},
		{ID: "sensor.water_temp", Name: "Water temperature", Topic: "home/water", Path: "probes.1.t", Unit: "°C"},
		{ID: "binary_sensor.water_leak", Name: "Leak", Topic: "home/leak", Binary: &BinaryMapping{On: "true", Off: "false"}, DeviceClass: "moisture"},
		{ID: "sensor.pump_mode", Name: "Pump mode", Topic: "home/pump"},
	}
	m, err := NewMappings("", cfgs, reg, 0, clock.Now)
	must(t, err)
	topics := m.Topics()
	sort.Strings(topics)
	if strings.Join(topics, ",") != "home/leak,home/pump,home/water" || m.Name() != "mqtt_mappings" {
		t.Errorf("topics %v name %s", topics, m.Name())
	}
	for _, e := range reg.List(Filter{}) {
		if e.Available || e.State != StateUnknown || e.Controllable {
			t.Errorf("before first message: %+v", e)
		}
	}
	must(t, m.HandleMessage("home/water", []byte(`{"flow":3.456,"probes":[{"t":1},{"t":12.5}]}`), false))
	must(t, m.HandleMessage("home/leak", []byte(`false`), false))
	must(t, m.HandleMessage("home/pump", []byte("  auto\n"), false))
	checks := map[string]string{"sensor.water_flow": "3.46", "sensor.water_temp": "12.5", "binary_sensor.water_leak": "off", "sensor.pump_mode": "auto"}
	for id, want := range checks {
		if e := mustGet(t, reg, id); e.State != want || !e.Available {
			t.Errorf("%s: %+v want %s", id, e, want)
		}
	}
	if e := mustGet(t, reg, "sensor.water_flow"); e.Attributes["unit"] != "L/min" || e.Attributes["device_class"] != "volume_flow_rate" || e.Name != "Water flow" {
		t.Errorf("attrs %+v", e)
	}
	must(t, m.HandleMessage("home/leak", []byte(`true`), false))
	if mustGet(t, reg, "binary_sensor.water_leak").State != "on" {
		t.Error("binary on")
	}
	// Unusable payloads leave state alone and say so.
	for _, c := range []struct{ topic, payload string }{
		{"home/leak", `"maybe"`}, {"home/water", `{"flow":{"x":1}}`}, {"home/water", `{"flow":1e13,"probes":[{},{"t":1e300}]}`}, {"home/water", `not json`}, {"home/water", `{"probes":[]}`},
	} {
		if err := m.HandleMessage(c.topic, []byte(c.payload), false); err == nil {
			t.Errorf("%s %s: no error", c.topic, c.payload)
		}
	}
	if err := m.HandleMessage("home/water", []byte(strings.Repeat("1", maxMappingPayload+1)), false); err == nil {
		t.Error("oversized payload accepted")
	}
	must(t, m.HandleMessage("home/other", []byte(`1`), false))
	if mustGet(t, reg, "sensor.water_flow").State != "3.46" || mustGet(t, reg, "binary_sensor.water_leak").State != "on" {
		t.Error("bad payload changed state")
	}
	// Staleness.
	clock.Add(4 * time.Minute)
	must(t, m.Sweep(clock.Now()))
	if !mustGet(t, reg, "sensor.water_flow").Available {
		t.Error("stale too early")
	}
	clock.Add(2 * time.Minute)
	must(t, m.Sweep(clock.Now()))
	if mustGet(t, reg, "sensor.water_flow").Available || !mustGet(t, reg, "sensor.water_temp").Available {
		t.Error("stale_after not applied, or applied without being set")
	}
	must(t, m.HandleMessage("home/water", []byte(`{"flow":1,"probes":[{},{"t":13}]}`), false))
	if e := mustGet(t, reg, "sensor.water_flow"); !e.Available || e.State != "1" {
		t.Errorf("fresh message did not restore: %+v", e)
	}
	if err := m.Execute(context.Background(), Entity{}, Command{}); CodeOf(err) != CodeNotControllable {
		t.Errorf("execute: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	m.Run(ctx) // returns at once on a cancelled context
}

func TestExtract(t *testing.T) {
	cases := []struct {
		payload string
		path    []string
		want    string
		ok      bool
	}{
		{`42`, nil, "42", true},
		{`"on"`, nil, "on", true},
		{`true`, nil, "true", true},
		{`{"a":1}`, nil, "", false},
		{`raw text`, nil, "raw text", true},
		{``, nil, "", false},
		{`{"a":{"b":[0,{"c":7}]}}`, []string{"a", "b", "1", "c"}, "7", true},
		{`{"a":[1]}`, []string{"a", "-1"}, "", false},
		{`{"a":[1]}`, []string{"a", "x"}, "", false},
		{`{"a":null}`, []string{"a"}, "", false},
		{`[1,2]`, []string{"1"}, "2", true},
		{`{"a":"x\u0000y"}`, []string{"a"}, "xy", true},
	}
	for _, c := range cases {
		got, ok := extract([]byte(c.payload), c.path)
		if got != c.want || ok != c.ok {
			t.Errorf("extract(%s, %v) = %q, %v", c.payload, c.path, got, ok)
		}
	}
}
