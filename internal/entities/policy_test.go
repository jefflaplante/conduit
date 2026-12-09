package entities

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPolicyDefaults(t *testing.T) {
	p := DefaultPolicy()
	cases := []struct {
		id       string
		settable bool
		tier     Tier
		ctrl     bool
	}{
		{"light.a", true, TierDirect, true},
		{"switch.a", true, TierDirect, true},
		{"fan.a", true, TierDirect, true},
		{"media_player.a", true, TierDirect, true},
		{"cover.a", true, TierConfirm, true},
		{"climate.a", true, TierConfirm, true},
		{"valve.a", true, TierConfirm, true},
		{"lock.a", true, TierLocked, false},
		{"alarm_control_panel.a", true, TierLocked, false},
		{"vacuum.a", true, TierConfirm, true}, // unknown settable domain
		{"vacuum.b", false, TierDirect, false},
		{"sensor.a", true, TierDirect, false},
		{"binary_sensor.a", true, TierDirect, false},
		{"light.b", false, TierDirect, false}, // no command path
	}
	for _, c := range cases {
		if got := p.TierOf(c.id, c.settable); got != c.tier {
			t.Errorf("%s tier %s want %s", c.id, got, c.tier)
		}
		if got := p.Controllable(c.id, c.settable); got != c.ctrl {
			t.Errorf("%s controllable %v want %v", c.id, got, c.ctrl)
		}
	}
	if p.Rate() != DefaultRate {
		t.Errorf("rate %+v", p.Rate())
	}
}

func TestPolicyConfig(t *testing.T) {
	raw := `{
	  "tiers": {"direct": ["light","switch","fan","media_player","vacuum"], "confirm": ["cover","climate","valve"], "locked": ["lock","alarm_control_panel"]},
	  "entities": {"cover.garage_door": {"tier": "locked"}, "cover.blinds": {"tier": "direct"}, "light.porch": {"tier": "confirm"}, "lock.shed": {"tier": "locked"}},
	  "allow": ["lock.front_door", "cover.garage_door"],
	  "rate": {"per_entity_burst": 2, "global_per_minute": 100}
	}`
	var cfg ControlConfig
	must(t, json.Unmarshal([]byte(raw), &cfg))
	p, err := NewPolicy(cfg)
	must(t, err)
	checks := []struct {
		id   string
		tier Tier
		ctrl bool
	}{
		{"cover.garage_door", TierLocked, true}, // stricter override, allowed
		{"cover.blinds", TierDirect, true},      // weaker override allowed outside lock/alarm
		{"light.porch", TierConfirm, true},
		{"vacuum.robot", TierDirect, true},
		{"lock.front_door", TierLocked, true},
		{"lock.shed", TierLocked, false},
		{"alarm_control_panel.house", TierLocked, false},
	}
	for _, c := range checks {
		if p.TierOf(c.id, true) != c.tier || p.Controllable(c.id, true) != c.ctrl {
			t.Errorf("%s: tier %s ctrl %v", c.id, p.TierOf(c.id, true), p.Controllable(c.id, true))
		}
	}
	want := RateConfig{PerEntityBurst: 2, PerEntityPerMinute: 60, GlobalBurst: 20, GlobalPerMinute: 100}
	if p.Rate() != want {
		t.Errorf("rate %+v", p.Rate())
	}
	// A present but partial tiers object keeps the default for absent lists.
	p, err = NewPolicy(ControlConfig{Tiers: &TierLists{Direct: []string{"light"}}})
	must(t, err)
	if p.TierOf("cover.a", true) != TierConfirm || p.TierOf("switch.a", true) != TierConfirm {
		t.Error("partial tiers: cover keeps confirm, switch (no longer listed) falls back to confirm")
	}
	// Omitting lock from an explicit locked list does not unlock it.
	p, err = NewPolicy(ControlConfig{Tiers: &TierLists{Locked: []string{}}})
	must(t, err)
	if p.TierOf("lock.a", true) != TierLocked || p.TierOf("alarm_control_panel.a", true) != TierLocked {
		t.Error("lock domains weakened by omission")
	}
}

func TestPolicyHardRules(t *testing.T) {
	bad := []struct {
		name string
		cfg  ControlConfig
		msg  string
	}{
		{"lock direct", ControlConfig{Tiers: &TierLists{Direct: []string{"lock"}}}, "always locked"},
		{"alarm confirm", ControlConfig{Tiers: &TierLists{Confirm: []string{"alarm_control_panel"}}}, "always locked"},
		{"lock entity confirm", ControlConfig{Entities: map[string]EntityOverride{"lock.front_door": {Tier: TierConfirm}}}, "always locked"},
		{"alarm entity direct", ControlConfig{Entities: map[string]EntityOverride{"alarm_control_panel.house": {Tier: TierDirect}}}, "always locked"},
		{"sensor tier", ControlConfig{Tiers: &TierLists{Direct: []string{"sensor"}}}, "read-only"},
		{"sensor entity", ControlConfig{Entities: map[string]EntityOverride{"binary_sensor.door": {Tier: TierConfirm}}}, "read-only"},
		{"dup domain", ControlConfig{Tiers: &TierLists{Direct: []string{"cover"}}}, "both"},
		{"bad domain", ControlConfig{Tiers: &TierLists{Direct: []string{"Light"}}}, "not a valid domain"},
		{"bad tier", ControlConfig{Entities: map[string]EntityOverride{"light.a": {Tier: "open"}}}, "not direct"},
		{"bad entity id", ControlConfig{Entities: map[string]EntityOverride{"light": {Tier: TierDirect}}}, "not a valid entity id"},
		{"bad allow", ControlConfig{Allow: []string{"lock front"}}, "not a valid entity id"},
		{"negative rate", ControlConfig{Rate: RateConfig{GlobalBurst: -1}}, "negative"},
	}
	for _, c := range bad {
		_, err := NewPolicy(c.cfg)
		if err == nil || !strings.Contains(err.Error(), c.msg) {
			t.Errorf("%s: err %v, want %q", c.name, err, c.msg)
		}
	}
}
