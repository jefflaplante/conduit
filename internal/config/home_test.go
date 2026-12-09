package config

import (
	"strings"
	"testing"
)

func homeDoc(mqtt, home string) string {
	return `{
  "port": 19999,
  "ai": {"default_provider": "p", "providers": [{"name": "p", "type": "openai", "base_url": "https://llm.example.com/v1", "model": "m"}]},
  "tools": {"enabled_tools": ["Read"], "max_tool_chains": 25},
  "mqtt": ` + mqtt + `,
  "home": ` + home + `
}`
}

const homeMQTTOn = `{"enabled": true, "broker_url": "tcp://broker.example.com:1883", "topics": ["acme/#"]}`

func TestHomeConfigParse(t *testing.T) {
	cfg, err := Parse([]byte(homeDoc(homeMQTTOn, `{
	  "enabled": true,
	  "zigbee2mqtt": {"base_topic": "zigbee2mqtt", "max_devices_bytes": 0},
	  "mappings": [{"id": "sensor.water_flow", "name": "Water flow", "topic": "acme/water/state", "path": "flow", "unit": "L/min"}],
	  "control": {"tiers": {"direct": ["switch", "fan"], "confirm": ["cover", "climate", "light"]}, "entities": {"switch.desk_lamp": {"tier": "confirm"}},
	              "allow": ["lock.front_door"], "rate": {"per_entity_burst": 3}}
	}`)))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	h := cfg.Home
	if !h.Enabled || h.Zigbee2MQTT == nil || h.Zigbee2MQTT.BaseTopic != "zigbee2mqtt" || len(h.Mappings) != 1 ||
		h.Mappings[0].Unit != "L/min" || len(h.Control.Allow) != 1 || h.Control.Rate.PerEntityBurst != 3 {
		t.Fatalf("home = %+v", h)
	}

	// zigbee2mqtt null: mappings only.
	cfg, err = Parse([]byte(homeDoc(homeMQTTOn, `{"enabled": true, "zigbee2mqtt": null}`)))
	if err != nil || cfg.Home.Zigbee2MQTT != nil {
		t.Fatalf("null zigbee2mqtt: %v %+v", err, cfg)
	}
	// Absent: off, nothing checked.
	cfg, err = Parse([]byte(homeDoc(`{"enabled": false}`, `{}`)))
	if err != nil || cfg.Home.Enabled {
		t.Fatalf("absent: %v", err)
	}
}

func TestHomeConfigValidation(t *testing.T) {
	for _, tc := range []struct {
		name, mqtt, home, want string
	}{
		{"needs mqtt", `{"enabled": false}`, `{"enabled": true}`, "home.enabled requires mqtt.enabled"},
		{"lock not direct", homeMQTTOn, `{"enabled": true, "control": {"tiers": {"direct": ["lock"]}}}`, "home.control.tiers.direct"},
		{"alarm override", homeMQTTOn, `{"enabled": true, "control": {"entities": {"alarm_control_panel.house": {"tier": "direct"}}}}`, "always locked"},
		{"bad tier", homeMQTTOn, `{"enabled": true, "control": {"entities": {"cover.garage_door": {"tier": "open"}}}}`, "home.control.entities"},
		{"bad allow", homeMQTTOn, `{"enabled": true, "control": {"allow": ["Lock.Front"]}}`, "home.control.allow"},
		{"negative rate", homeMQTTOn, `{"enabled": true, "control": {"rate": {"global_burst": -1}}}`, "home.control.rate"},
		{"wildcard base", homeMQTTOn, `{"enabled": true, "zigbee2mqtt": {"base_topic": "z2m/#"}}`, "home.zigbee2mqtt"},
		{"mapping domain", homeMQTTOn, `{"enabled": true, "mappings": [{"id": "light.x", "topic": "acme/x"}]}`, "home.mappings"},
		{"mapping wildcard", homeMQTTOn, `{"enabled": true, "mappings": [{"id": "sensor.x", "topic": "acme/+"}]}`, "home.mappings"},
	} {
		_, err := Parse([]byte(homeDoc(tc.mqtt, tc.home)))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
	// Disabled: a bad section is not looked at.
	if _, err := Parse([]byte(homeDoc(`{"enabled": false}`, `{"enabled": false, "control": {"tiers": {"direct": ["lock"]}}}`))); err != nil {
		t.Errorf("disabled section validated: %v", err)
	}
}

func TestHomeKeyRisk(t *testing.T) {
	for _, path := range []string{"home", "home.enabled", "home.control", "home.control.allow", "home.control.tiers.direct",
		"home.control.entities.cover.garage_door.tier", "home.control.rate.global_burst", "Home.Control.Allow", "HOME.ENABLED"} {
		r := KeyRisk(strings.Split(path, "."))
		if !strings.Contains(r, "home device safety policy") {
			t.Errorf("KeyRisk(%s) = %q, want the home safety policy", path, r)
		}
		if !IsHomeSafetyKey(strings.Split(path, ".")) {
			t.Errorf("IsHomeSafetyKey(%s) = false", path)
		}
	}
	for _, path := range []string{"home.mappings", "home.zigbee2mqtt.base_topic"} {
		if r := KeyRisk(strings.Split(path, ".")); r != "device control" {
			t.Errorf("KeyRisk(%s) = %q, want device control", path, r)
		}
		if IsHomeSafetyKey(strings.Split(path, ".")) {
			t.Errorf("IsHomeSafetyKey(%s) = true", path)
		}
	}
	if IsHomeSafetyKey([]string{"homes"}) || IsHomeSafetyKey(nil) {
		t.Error("unrelated key classified as home safety")
	}
}

func TestHomeSafetyChanged(t *testing.T) {
	a := &Config{}
	b := &Config{}
	if HomeSafetyChanged(a, b) {
		t.Fatal("equal configs")
	}
	b.Home.Mappings = append(b.Home.Mappings, b.Home.Mappings...)
	b.Home.Zigbee2MQTT = nil
	if HomeSafetyChanged(a, b) {
		t.Fatal("non-safety change flagged")
	}
	b.Home.Enabled = true
	if !HomeSafetyChanged(a, b) {
		t.Fatal("enabled change missed")
	}
	b.Home.Enabled = false
	b.Home.Control.Allow = []string{"lock.front_door"}
	if !HomeSafetyChanged(a, b) {
		t.Fatal("allow change missed")
	}
}
