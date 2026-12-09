package ha

import (
	"math"
	"reflect"
	"strings"
	"testing"

	"conduit/internal/entities"
)

func TestNormalizeDomains(t *testing.T) {
	cases := []struct {
		name, id, state, attrs string
		wantState              string
		wantOK                 bool
		wantAttrs              map[string]any
		wantCaps               []string
	}{
		{"light on", "light.kitchen_ceiling", "on",
			`{"brightness":158,"color_temp_kelvin":3003.4,"supported_color_modes":["color_temp","hs"],"min_color_temp_kelvin":2000,"max_color_temp_kelvin":6500,"friendly_name":"Kitchen ceiling"}`,
			"on", true, map[string]any{"brightness": 62.0, "color_temp_k": 3003.0},
			[]string{entities.CapOnOff, entities.CapBrightness, entities.CapColorTemp}},
		{"light brightness 1 stays 1", "light.a", "on", `{"brightness":1,"supported_color_modes":["brightness"]}`,
			"on", true, map[string]any{"brightness": 1.0}, []string{entities.CapOnOff, entities.CapBrightness}},
		{"light brightness 255", "light.a", "on", `{"brightness":255,"supported_color_modes":["brightness"]}`,
			"on", true, map[string]any{"brightness": 100.0}, []string{entities.CapOnOff, entities.CapBrightness}},
		{"light off drops values", "light.a", "off", `{"brightness":null,"supported_color_modes":["onoff"]}`,
			"off", true, map[string]any{}, []string{entities.CapOnOff}},
		{"light bad values", "light.a", "on", `{"brightness":999,"color_temp_kelvin":"warm","supported_color_modes":"brightness"}`,
			"on", true, map[string]any{}, []string{entities.CapOnOff}},
		{"switch", "switch.desk_lamp", "off", `{}`, "off", true, map[string]any{}, []string{entities.CapOnOff}},
		{"fan", "fan.attic", "on", `{"percentage":33.3,"supported_features":1}`, "on", true,
			map[string]any{"percentage": 33.0}, []string{entities.CapOnOff, entities.CapPercentage}},
		{"fan no speed", "fan.attic", "on", `{"percentage":null,"supported_features":0}`, "on", true,
			map[string]any{}, []string{entities.CapOnOff}},
		{"cover", "cover.garage_door", "opening", `{"current_position":40,"supported_features":15}`, "opening", true,
			map[string]any{"position": 40.0}, []string{entities.CapPosition, entities.CapStop}},
		{"cover open close only", "cover.garage_door", "closed", `{"supported_features":3}`, "closed", true,
			map[string]any{}, nil},
		{"lock jammed", "lock.front_door", "jammed", `{}`, "jammed", true, map[string]any{}, []string{entities.CapLock}},
		{"lock open is unlocked", "lock.front_door", "open", `{}`, "unlocked", true, map[string]any{}, []string{entities.CapLock}},
		{"climate", "climate.hallway", "heat",
			`{"current_temperature":20.5,"temperature":21,"hvac_action":"heating","current_humidity":40,"min_temp":7,"max_temp":35,"hvac_modes":["off","heat","dry","fan_only","cool"],"supported_features":385}`,
			"heat", true, map[string]any{"temperature": 20.5, "target_temperature": 21.0, "hvac_action": "heating",
				"humidity": 40.0, "min": 7.0, "max": 35.0, "hvac_modes": []string{"off", "heat", "cool"}},
			[]string{entities.CapTargetTemperature, entities.CapHVACMode}},
		{"climate range", "climate.hallway", "heat_cool",
			`{"target_temp_low":19,"target_temp_high":24,"hvac_modes":["heat_cool"],"supported_features":2}`,
			"heat_cool", true, map[string]any{"target_low": 19.0, "target_high": 24.0, "hvac_modes": []string{"heat_cool"}},
			[]string{entities.CapTargetTemperature}},
		{"climate dry shown", "climate.hallway", "dry", `{"hvac_modes":["dry","off"]}`, "dry", true,
			map[string]any{"hvac_modes": []string{"off"}}, nil},
		{"alarm", "alarm_control_panel.house", "armed_away", `{"code_arm_required":true,"supported_features":7}`,
			"armed_away", true, map[string]any{}, []string{entities.CapArm}},
		{"alarm vacation shown", "alarm_control_panel.house", "armed_vacation", `{}`, "armed_vacation", true,
			map[string]any{}, []string{entities.CapArm}},
		{"sensor", "sensor.water_flow", "12.5", `{"unit_of_measurement":"L/min","device_class":"volume_flow_rate","battery_level":87.4}`,
			"12.5", true, map[string]any{"unit": "L/min", "device_class": "volume_flow_rate", "battery": 87.0}, nil},
		{"sensor text", "sensor.washer", "rinsing", `{}`, "rinsing", true, map[string]any{}, nil},
		{"binary sensor", "binary_sensor.back_door", "on", `{"device_class":"door","battery_level":140}`, "on", true,
			map[string]any{"device_class": "door"}, nil},
		{"light bad state", "light.a", "flashing", `{}`, entities.StateUnknown, false, nil, []string{entities.CapOnOff}},
		{"sensor nan", "sensor.a", "NaN", `{}`, entities.StateUnknown, false, nil, nil},
		{"sensor inf", "sensor.a", "-Infinity", `{}`, entities.StateUnknown, false, nil, nil},
		{"sensor huge", "sensor.a", "1e300", `{}`, entities.StateUnknown, false, nil, nil},
		{"unavailable", "switch.a", "unavailable", `{}`, entities.StateUnknown, false, nil, []string{entities.CapOnOff}},
		{"unknown", "sensor.a", "unknown", `{}`, entities.StateUnknown, false, nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := normalize(entities.DomainOf(c.id), st(c.id, c.state, attrs(t, c.attrs)), nil)
			if v.state != c.wantState || v.ok != c.wantOK {
				t.Fatalf("state %q ok %v, want %q %v", v.state, v.ok, c.wantState, c.wantOK)
			}
			if c.wantAttrs != nil && !reflect.DeepEqual(v.attrs, c.wantAttrs) {
				t.Errorf("attrs %#v\nwant  %#v", v.attrs, c.wantAttrs)
			}
			if !reflect.DeepEqual(v.caps, c.wantCaps) {
				t.Errorf("caps %v, want %v", v.caps, c.wantCaps)
			}
		})
	}
}

func TestNormalizeKeepsLastGood(t *testing.T) {
	prev := normalize("sensor", st("sensor.a", "21.5", map[string]any{"unit_of_measurement": "°C"}), nil)
	for _, s := range []string{"unavailable", "unknown", "NaN", ""} {
		v := normalize("sensor", st("sensor.a", s, nil), &prev)
		if v.ok || v.state != "21.5" || v.attrs["unit"] != "°C" {
			t.Errorf("%q: got %q ok=%v attrs=%v", s, v.state, v.ok, v.attrs)
		}
	}
}

func TestNormalizeSpec(t *testing.T) {
	v := normalize("light", st("light.a", "on", attrs(t,
		`{"supported_color_modes":["color_temp"],"min_color_temp_kelvin":2200,"max_color_temp_kelvin":6500}`)), nil)
	if v.spec.minK != 2200 || v.spec.maxK != 6500 || !v.spec.settable {
		t.Errorf("light spec %+v", v.spec)
	}
	v = normalize("light", st("light.a", "on", attrs(t,
		`{"supported_color_modes":["color_temp"],"min_color_temp_kelvin":6500,"max_color_temp_kelvin":2200}`)), nil)
	if v.spec.maxK != 0 {
		t.Errorf("inverted kelvin range kept: %+v", v.spec)
	}
	v = normalize("climate", st("climate.a", "heat", attrs(t, `{"min_temp":30,"max_temp":10,"hvac_modes":["heat"]}`)), nil)
	if v.spec.hasMinT || v.spec.hasMaxT || v.attrs["min"] != nil {
		t.Errorf("inverted temperature range kept: %+v", v.spec)
	}
	v = normalize("alarm_control_panel", st("alarm_control_panel.a", "disarmed", attrs(t, `{"code_arm_required":"yes"}`)), nil)
	if v.spec.codeArmRequired {
		t.Error("non-bool code_arm_required taken as true")
	}
	v = normalize("cover", st("cover.a", "open", attrs(t, `{"supported_features":0}`)), nil)
	if v.spec.settable {
		t.Error("cover without features is settable")
	}
	for _, f := range []string{`-1`, `1.5`, `1e40`, `"15"`, `null`} {
		v = normalize("cover", st("cover.a", "open", attrs(t, `{"supported_features":`+f+`}`)), nil)
		if v.spec.features != 0 {
			t.Errorf("supported_features %s read as %d", f, v.spec.features)
		}
	}
}

// Garbage must never panic and never produce a non-finite number or an
// unbounded string.
func TestNormalizeGarbage(t *testing.T) {
	huge := strings.Repeat("x", 1<<16)
	garbage := []map[string]any{
		nil,
		{"brightness": math.NaN(), "color_temp_kelvin": math.Inf(1), "current_position": math.Inf(-1)},
		{"friendly_name": huge, "unit_of_measurement": huge, "device_class": 12, "hvac_action": huge},
		{"supported_color_modes": []any{nil, 1, huge, map[string]any{}}, "hvac_modes": "heat"},
		{"current_temperature": "warm", "temperature": []any{1}, "min_temp": math.NaN(), "max_temp": 1e9},
		{"battery_level": -5, "percentage": "half", "code_arm_required": nil},
	}
	for _, id := range []string{"light.a", "switch.a", "fan.a", "cover.a", "lock.a", "climate.a",
		"alarm_control_panel.a", "sensor.a", "binary_sensor.a"} {
		for _, a := range garbage {
			for _, s := range []string{"on", "off", "open", "locked", "heat", "disarmed", huge, "\x00\u202e", "12"} {
				v := normalize(entities.DomainOf(id), st(id, s, a), nil)
				if len([]rune(v.state)) > 64 || len([]rune(v.friendly)) > 80 {
					t.Fatalf("%s: unbounded text", id)
				}
				for k, x := range v.attrs {
					if f, ok := x.(float64); ok && (math.IsNaN(f) || math.IsInf(f, 0)) {
						t.Fatalf("%s: %s is %v", id, k, f)
					}
					if s, ok := x.(string); ok && len([]rune(s)) > maxClassRunes {
						t.Fatalf("%s: %s is %d runes", id, k, len([]rune(s)))
					}
				}
			}
		}
	}
}
