package entities

import "testing"

// The load-time checks refuse exactly what the constructors refuse.
func TestConfigValidators(t *testing.T) {
	for _, tc := range []struct {
		cfg Z2MConfig
		ok  bool
	}{
		{Z2MConfig{}, true},
		{Z2MConfig{BaseTopic: "/acme/z2m/"}, true},
		{Z2MConfig{BaseTopic: "acme/+"}, false},
		{Z2MConfig{BaseTopic: "#"}, false},
		{Z2MConfig{MaxDevicesBytes: -1}, false},
	} {
		if err := tc.cfg.Validate(); (err == nil) != tc.ok {
			t.Errorf("%+v: %v", tc.cfg, err)
		}
		_, err := NewZ2M(tc.cfg, newReg(t, RegistryOptions{}), nil)
		if (err == nil) != tc.ok {
			t.Errorf("NewZ2M %+v: %v", tc.cfg, err)
		}
	}
	if got := (Z2MConfig{BaseTopic: "/acme/z2m/"}).Subscription(); got != "acme/z2m/#" {
		t.Errorf("subscription %q", got)
	}
	if got := (Z2MConfig{}).Subscription(); got != "zigbee2mqtt/#" {
		t.Errorf("default subscription %q", got)
	}

	good := MappingConfig{ID: "sensor.water_flow", Topic: "acme/water/state", Path: "flow"}
	for _, tc := range []struct {
		cfgs []MappingConfig
		ok   bool
	}{
		{nil, true},
		{[]MappingConfig{good}, true},
		{[]MappingConfig{good, good}, false},
		{[]MappingConfig{{ID: "light.x", Topic: "a"}}, false},
		{[]MappingConfig{{ID: "sensor.x", Topic: "a/#"}}, false},
	} {
		if err := ValidateMappings(tc.cfgs); (err == nil) != tc.ok {
			t.Errorf("%+v: %v", tc.cfgs, err)
		}
		_, err := NewMappings("", tc.cfgs, newReg(t, RegistryOptions{}), 0, nil)
		if (err == nil) != tc.ok {
			t.Errorf("NewMappings %+v: %v", tc.cfgs, err)
		}
	}
}
