package ha

import (
	"context"
	"errors"
	"strings"
	"testing"

	"conduit/internal/entities"
)

func TestContractV12States(t *testing.T) {
	for state, want := range map[string]string{"armed_vacation": "armed_vacation", "armed_custom_bypass": "armed_custom_bypass",
		"disarming": "disarming", "triggered": "triggered", "armed_holiday_mode": "pending", "weird": "pending"} {
		v := normalize("alarm_control_panel", st("alarm_control_panel.house", state, nil), nil)
		if v.state != want || !v.ok {
			t.Errorf("alarm %s -> %q ok=%v, want %q", state, v.state, v.ok, want)
		}
	}
	for _, mode := range []string{"dry", "fan_only", "eco_boost"} {
		v := normalize("climate", st("climate.hallway", mode, map[string]any{"hvac_modes": []any{mode, "heat", "off"}}), nil)
		if v.state != mode || !v.ok {
			t.Errorf("climate %s -> %q ok=%v", mode, v.state, v.ok)
		}
		if l, _ := v.attrs["hvac_modes"].([]string); strings.Contains(strings.Join(l, ","), mode) {
			t.Errorf("%s offered for setting: %v", mode, l)
		}
	}
}

func TestSensorNumbers(t *testing.T) {
	for s, ok := range map[string]bool{"21.5": true, "-3": true, ".5": true, "1e3": true, "+2.": true,
		"charging": true, "1e400": false, "-1e400": false, "NaN": false, "inf": false, "Infinity": false,
		"0x1p4": false, "1_000": false, "1e13": false} {
		v := normalize("sensor", st("sensor.a", s, nil), nil)
		if v.ok != ok {
			t.Errorf("%q: ok=%v want %v", s, v.ok, ok)
		}
	}
}

func TestTokenPlaceholderAndCopy(t *testing.T) {
	c := Config{Enabled: true, URL: "http://ha.example.com", Token: entities.SecretPlaceholder}
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "placeholder") {
		t.Errorf("placeholder token: %v", err)
	}
	c.Token = " " + entities.SecretPlaceholder + " "
	if c.Validate() == nil {
		t.Error("padded placeholder accepted")
	}
	s, _, _ := newSource(t, &Config{Enabled: true, URL: "http://ha.example.com", Token: testToken})
	if s.cfg.Token != "" {
		t.Error("the source keeps the token")
	}
}

// Disarm fails closed: every non-transport failure counts as a wrong code.
func TestDisarmFailureMapping(t *testing.T) {
	cases := []struct {
		err   error
		code  string
		wrong bool
	}{
		{&CallError{Kind: KindWrongCode}, entities.CodeDenied, true},
		{&CallError{Status: 400, Kind: KindRejected}, entities.CodeDenied, true},
		{&CallError{Kind: KindFailed}, entities.CodeDenied, true},
		{&CallError{Kind: KindNotFound}, entities.CodeUnavailable, false}, // no code was checked
		{&CallError{Kind: KindCodeRequired}, entities.CodeDenied, true},
		{errors.New("odd"), entities.CodeDenied, true},
		{&CallError{Kind: KindUnauthorized}, entities.CodeFailed, false},
		{&CallError{Kind: KindUnavailable}, entities.CodeUnavailable, false},
		{&CallError{Kind: KindTimeout}, entities.CodeUnavailable, false},
		{&CallError{Kind: KindNetwork}, entities.CodeUnavailable, false},
		{context.DeadlineExceeded, entities.CodeUnavailable, false},
	}
	for _, c := range cases {
		err := callFailed("alarm_control_panel.house", "alarm_control_panel/alarm_disarm", entities.ActionDisarm, c.err)
		if entities.CodeOf(err) != c.code || errors.Is(err, entities.ErrWrongCode) != c.wrong {
			t.Errorf("disarm %v: %v", c.err, err)
		}
	}
	// Other actions: rejected is a plain failure, code required is typed.
	if err := callFailed("x.y", "a/b", entities.ActionArm, &CallError{Kind: KindRejected}); entities.CodeOf(err) != entities.CodeFailed {
		t.Errorf("arm rejected: %v", err)
	}
	if err := callFailed("x.y", "a/b", entities.ActionArm, &CallError{Kind: KindCodeRequired}); !errors.Is(err, entities.ErrCodeRequired) {
		t.Errorf("arm code required: %v", err)
	}
	if err := callFailed("x.y", "a/b", entities.ActionArm, &CallError{Kind: KindWrongCode}); !errors.Is(err, entities.ErrWrongCode) {
		t.Errorf("arm wrong code: %v", err)
	}
}

// Arm sends a code when the context holds one (through the commander):
// HA's code-required answer makes the commander ask for the code
// (contract v1.2), and the re-sent request carries it.
func TestArmSendsCodeFromContext(t *testing.T) {
	_, reg, fc := commandFixture(t)
	pol, err := entities.NewPolicy(entities.ControlConfig{Allow: []string{"alarm_control_panel.strict"}})
	must(t, err)
	reg.SetPolicy(pol)
	fc.err = func(string, string) error { return &CallError{Kind: KindCodeRequired} }
	cmd := entities.NewCommander(reg, entities.CommanderOptions{})
	req := entities.Request{Origin: entities.OriginTap, Conn: "c", Shown: func(string) bool { return true },
		Command: entities.Command{Entity: "alarm_control_panel.strict", Action: "arm", Value: map[string]any{"mode": "away"}}}
	r := cmd.Do(context.Background(), req)
	req.ConfirmToken = entities.NewSecret(r.ConfirmToken)
	r = cmd.Do(context.Background(), req)
	if r.OK || r.Needs != entities.NeedsCode || r.ConfirmToken == "" {
		t.Fatalf("arm needing a code: %+v", r)
	}
	if calls := fc.recorded(); len(calls) != 1 || calls[0].Data["code"] != nil {
		t.Errorf("calls %+v", calls)
	}
	fc.err = nil
	req.ConfirmToken, req.Code = entities.NewSecret(r.ConfirmToken), entities.NewSecret("2468")
	if r = cmd.Do(context.Background(), req); !r.OK {
		t.Fatalf("arm with the code: %+v", r)
	}
	if calls := fc.recorded(); len(calls) != 2 || calls[1].Data["code"] != "2468" || !strings.HasSuffix(calls[1].Service, "alarm_arm_away") {
		t.Errorf("calls %+v", calls)
	}
}
