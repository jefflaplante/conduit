package entities

import (
	"encoding/json"
	"testing"
)

func TestValidateCommand(t *testing.T) {
	light := Entity{ID: "light.a", Domain: "light", State: "on", Capabilities: []string{CapOnOff, CapBrightness, CapColorTemp}}
	fan := Entity{ID: "fan.a", Domain: "fan", State: "off", Capabilities: []string{CapOnOff, CapPercentage}}
	cover := Entity{ID: "cover.a", Domain: "cover", Capabilities: []string{CapPosition}}
	valve := Entity{ID: "valve.a", Domain: "valve"}
	climate := Entity{ID: "climate.a", Domain: "climate", Capabilities: []string{CapTargetTemperature, CapHVACMode}}
	lock := Entity{ID: "lock.a", Domain: "lock", Capabilities: []string{CapLock}}
	alarm := Entity{ID: "alarm_control_panel.a", Domain: "alarm_control_panel", Capabilities: []string{CapArm}}
	v := func(kv ...any) map[string]any {
		m := map[string]any{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	cases := []struct {
		e      Entity
		action string
		value  map[string]any
		ok     bool
	}{
		{light, ActionTurnOn, v("brightness", 1, "color_temp_k", int64(2700)), true},
		{light, ActionTurnOn, v("color_temp_k", 999), false},
		{light, ActionTurnOn, v("brightness", json.Number("50")), true},
		{light, ActionTurnOn, v("brightness", json.Number("x")), false},
		{light, ActionTurnOn, v("brightness", true), false},
		{light, ActionSet, v("brightness", 0), true},
		{light, ActionSet, v("percentage", 10), false},
		{light, ActionSet, v("position", 10), false},
		{light, ActionStop, nil, false},
		{light, ActionLock, nil, false},
		{light, ActionArm, v("mode", "home"), false},
		{light, ActionDisarm, nil, false},
		{fan, ActionSet, v("percentage", 100), true},
		{fan, ActionSet, v("percentage", 100.5), false},
		{fan, ActionSet, v("brightness", 5), false},
		{cover, ActionOpen, nil, true},
		{cover, ActionClose, v("position", 1), false},
		{cover, ActionStop, nil, false},
		{cover, ActionSet, v("position", 0), true},
		{cover, ActionTurnOff, nil, false},
		{valve, ActionOpen, nil, true},
		{climate, ActionSet, v("target_temperature", 21.5, "hvac_mode", "heat"), true},
		{climate, ActionSet, v("target_temperature", 500), false},
		{climate, ActionSet, v("target_low", 22, "target_high", 18), false},
		{climate, ActionSet, v("target_low", 18, "target_high", 22), true},
		{climate, ActionSet, v("hvac_mode", 1), false},
		{fan, ActionSet, v("hvac_mode", "heat"), false},
		{fan, ActionSet, v("target_temperature", 20), false},
		{lock, ActionLock, nil, true},
		{lock, ActionUnlock, v("x", 1), false},
		{alarm, ActionArm, v("mode", "away"), true},
		{alarm, ActionArm, v("mode", "away", "x", 1), false},
		{alarm, ActionArm, nil, false},
		{alarm, ActionDisarm, nil, true},
		{light, ActionToggle, nil, false},
		{light, "", nil, false},
	}
	for i, c := range cases {
		err := validateCommand(c.e, Command{Entity: c.e.ID, Action: c.action, Value: c.value})
		if (err == nil) != c.ok {
			t.Errorf("case %d %s %s %v: %v", i, c.e.ID, c.action, c.value, err)
		}
		if err != nil && CodeOf(err) != CodeInvalid {
			t.Errorf("case %d: code %s", i, CodeOf(err))
		}
	}
	// toggle
	if c, err := resolveToggle(light, Command{Action: ActionToggle}); err != nil || c.Action != ActionTurnOff {
		t.Errorf("toggle on: %v %v", c, err)
	}
	if _, err := resolveToggle(light, Command{Action: ActionToggle, Value: v("brightness", 1)}); err == nil {
		t.Error("toggle with a value")
	}
	if _, err := resolveToggle(cover, Command{Action: ActionToggle}); err == nil {
		t.Error("toggle without on_off")
	}
	if CodeOf(errBroker) != CodeFailed {
		t.Error("plain error is not failed")
	}
}
