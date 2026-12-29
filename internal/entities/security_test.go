package entities

import "testing"

func TestIsSecurity(t *testing.T) {
	cases := []struct {
		id, class string
		onLock    bool
		want      bool
	}{
		// Security whatever the class.
		{"lock.front", "", false, true},
		{"alarm_control_panel.house", "", false, true},
		{"camera.porch", "", false, true},
		{"siren.hall", "", false, true},
		{"device_tracker.phone", "", false, true},
		{"person.someone", "", false, true},
		// Covers: garage, gate, door and unknown are security.
		{"cover.garage", "garage", false, true},
		{"cover.gate", "gate", false, true},
		{"cover.front", "door", false, true},
		{"cover.unknown", "", false, true},
		{"cover.damper", "damper", false, true},
		{"cover.odd", "something_new", false, true},
		{"cover.weird", "Bl ind", false, true},
		{"cover.blind", "blind", false, false},
		{"cover.shade", "shade", false, false},
		{"cover.curtain", "curtain", false, false},
		{"cover.awning", "awning", false, false},
		{"cover.shutter", "shutter", false, false},
		{"cover.window", "window", false, false},
		{"cover.blind_upper", "BLIND", false, false},
		// Binary sensors: ways in and presence, and unknown.
		{"binary_sensor.d", "door", false, true},
		{"binary_sensor.w", "window", false, true},
		{"binary_sensor.g", "garage_door", false, true},
		{"binary_sensor.o", "opening", false, true},
		{"binary_sensor.l", "lock", false, true},
		{"binary_sensor.m", "motion", false, true},
		{"binary_sensor.oc", "occupancy", false, true},
		{"binary_sensor.p", "presence", false, true},
		{"binary_sensor.t", "tamper", false, true},
		{"binary_sensor.s", "safety", false, true},
		{"binary_sensor.v", "vibration", false, true},
		{"binary_sensor.none", "", false, true},
		{"binary_sensor.new", "flux_capacitor", false, true},
		{"binary_sensor.leak", "moisture", false, false},
		{"binary_sensor.batt", "battery", false, false},
		{"binary_sensor.net", "connectivity", false, false},
		{"binary_sensor.plug", "plug", false, false},
		{"binary_sensor.light", "light", false, false},
		{"binary_sensor.problem", "problem", false, false},
		// Parts of a lock or alarm device.
		{"sensor.lock_battery", "battery", true, true},
		{"event.keypad", "", true, true},
		{"button.alarm_test", "", true, true},
		{"sensor.temperature", "temperature", false, false},
		{"button.front_gate", "", false, true}, // only ever a door's unlock button
		// Everything else is not security.
		{"switch.relay", "", false, false},
		{"light.lamp", "", false, false},
		{"fan.ceiling", "", false, false},
		{"climate.hall", "", false, false},
		{"media_player.tv", "", false, false},
		{"valve.garden", "", false, false},
	}
	for _, c := range cases {
		if got := IsSecurity(Entity{ID: c.id, DeviceClass: c.class, OnSecurityDevice: c.onLock}); got != c.want {
			t.Errorf("IsSecurity(%s, class %q, on lock %v) = %v", c.id, c.class, c.onLock, got)
		}
	}
}

// The registry fills DeviceClass from the device_class attribute when the
// source sets only that (zigbee2mqtt, mappings), cleaning it; a class it
// cannot read is unknown.
func TestSanitizeDeviceClass(t *testing.T) {
	for in, want := range map[string]string{"Door": "door", " moisture ": "moisture", "garage door": "", "dKor": ""} {
		e, ok := sanitize(Entity{ID: "binary_sensor.x", Attributes: map[string]any{"device_class": in}})
		if !ok || e.DeviceClass != want {
			t.Errorf("class %q -> %q, want %q", in, e.DeviceClass, want)
		}
	}
	e, _ := sanitize(Entity{ID: "cover.x", DeviceClass: "garage", Attributes: map[string]any{"device_class": "blind"}})
	if e.DeviceClass != "garage" {
		t.Fatalf("explicit class replaced: %q", e.DeviceClass)
	}
}
