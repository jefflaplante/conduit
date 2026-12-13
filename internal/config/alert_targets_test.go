package config

import "testing"

// conduit-31jg.73: alert_targets is validated but only alert_targets[0]
// (telegram chat_id) is used; anything else is flagged as reserved.
func TestUnroutedAlertTargets(t *testing.T) {
	tg := AlertTarget{Name: "tg", Type: "telegram", Config: map[string]string{"chat_id": "1"}}
	cases := []struct {
		name    string
		targets []AlertTarget
		want    bool
	}{
		{"none", nil, false},
		{"single telegram", []AlertTarget{tg}, false},
		{"two targets", []AlertTarget{tg, tg}, true},
		{"non-telegram", []AlertTarget{{Name: "w", Type: "webhook"}}, true},
		{"severity filter", []AlertTarget{{Name: "tg", Type: "telegram", Severity: []string{"critical"}}}, true},
		{"every severity", []AlertTarget{{Name: "tg", Type: "telegram", Severity: []string{"critical", "warning", "info"}}}, false},
		{"every severity, repeated", []AlertTarget{{Name: "tg", Type: "telegram", Severity: []string{"info", "info", "warning", "critical"}}}, false},
	}
	for _, c := range cases {
		if got := unroutedAlertTargets(c.targets); got != c.want {
			t.Errorf("%s: unroutedAlertTargets = %v, want %v", c.name, got, c.want)
		}
	}
}

// A target that passes Validate must be able to load without the reserved
// warning: Validate requires a severity level, so the warning may not fire
// on a non-empty list alone.
func TestValidAlertTargetNeedNotWarn(t *testing.T) {
	tg := AlertTarget{
		Name: "tg", Type: "telegram",
		Config:   map[string]string{"chat_id": "1"},
		Severity: []string{"critical", "warning", "info"},
	}
	if err := tg.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if unroutedAlertTargets([]AlertTarget{tg}) {
		t.Error("a valid single telegram target naming every severity is flagged as unrouted")
	}
}
