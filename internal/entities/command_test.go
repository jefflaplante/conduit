package entities

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

type cmdFixture struct {
	reg    *Registry
	src    *fakeSource
	cmd    *Commander
	clock  *fakeClock
	audits []AuditEvent
}

// newCmdFixture registers one controllable entity per domain under test.
func newCmdFixture(t *testing.T, cfg ControlConfig) *cmdFixture {
	t.Helper()
	p, err := NewPolicy(cfg)
	must(t, err)
	f := &cmdFixture{src: &fakeSource{name: "fake"}, clock: newClock()}
	f.reg = NewRegistry(RegistryOptions{Policy: p, Now: f.clock.Now})
	must(t, f.reg.Register(f.src, 0))
	must(t, f.reg.Apply("fake", []Entity{
		{ID: "light.kitchen_ceiling", Name: "Kitchen ceiling", State: "off", Available: true, Controllable: true,
			Capabilities: []string{CapOnOff, CapBrightness, CapColorTemp}},
		{ID: "switch.desk_lamp", Name: "Desk lamp", State: "unknown", Available: true, Controllable: true, Capabilities: []string{CapOnOff}},
		{ID: "switch.offline", Name: "Offline", Available: false, Controllable: true, Capabilities: []string{CapOnOff}},
		{ID: "cover.garage_door", Name: "Garage door", State: "closed", Available: true, Controllable: true, Capabilities: []string{CapPosition, CapStop}},
		{ID: "climate.hallway", Name: "Hallway thermostat", State: "heat", Available: true, Controllable: true,
			Capabilities: []string{CapTargetTemperature, CapHVACMode}, Attributes: map[string]any{"min": 5, "max": 30}},
		{ID: "lock.front_door", Name: "Front door", State: "locked", Available: true, Controllable: true, Capabilities: []string{CapLock}},
		{ID: "alarm_control_panel.house", Name: "House alarm", State: "armed_away", Available: true, Controllable: true, Capabilities: []string{CapArm}},
		{ID: "sensor.water_flow", Name: "Water flow", State: "3", Available: true, Controllable: true},
	}, nil))
	f.cmd = NewCommander(f.reg, CommanderOptions{Now: f.clock.Now, Audit: func(e AuditEvent) { f.audits = append(f.audits, e) }})
	return f
}

func shownAll(string) bool { return true }

func (f *cmdFixture) tap(conn, id, action string, value map[string]any, token, code string) Result {
	return f.cmd.Do(context.Background(), Request{
		Origin: OriginTap, Conn: conn, Shown: shownAll, ConfirmToken: token, Code: code,
		Command: Command{Entity: id, Action: action, Value: value},
	})
}

func TestCommanderCheckOrder(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	cases := []struct {
		name  string
		req   Request
		code  string
		needs string
	}{
		{"bad id", Request{Shown: shownAll, Command: Command{Entity: "Light.X", Action: "turn_on"}}, CodeInvalid, ""},
		{"unknown", Request{Shown: shownAll, Command: Command{Entity: "light.nope", Action: "turn_on"}}, CodeUnavailable, ""},
		{"offline before not shown", Request{Command: Command{Entity: "switch.offline", Action: "turn_on"}}, CodeUnavailable, ""},
		{"not shown", Request{Shown: func(string) bool { return false }, Command: Command{Entity: "switch.desk_lamp", Action: "turn_on"}}, CodeNotShown, ""},
		{"nil shown", Request{Command: Command{Entity: "switch.desk_lamp", Action: "turn_on"}}, CodeNotShown, ""},
		{"not shown before not controllable", Request{Shown: func(string) bool { return false }, Command: Command{Entity: "lock.front_door", Action: "lock"}}, CodeNotShown, ""},
		{"sensor", Request{Shown: shownAll, Command: Command{Entity: "sensor.water_flow", Action: "turn_on"}}, CodeNotControllable, ""},
		{"locked not allowed", Request{Shown: shownAll, Command: Command{Entity: "lock.front_door", Action: "unlock"}}, CodeNotControllable, ""},
		{"not controllable before invalid", Request{Shown: shownAll, Command: Command{Entity: "lock.front_door", Action: "fly"}}, CodeNotControllable, ""},
		{"unknown action", Request{Shown: shownAll, Command: Command{Entity: "switch.desk_lamp", Action: "fly"}}, CodeInvalid, ""},
		{"unsupported action", Request{Shown: shownAll, Command: Command{Entity: "switch.desk_lamp", Action: "open"}}, CodeInvalid, ""},
		{"toggle unknown state", Request{Shown: shownAll, Command: Command{Entity: "switch.desk_lamp", Action: "toggle"}}, CodeInvalid, ""},
		{"brightness out of range", Request{Shown: shownAll, Command: Command{Entity: "light.kitchen_ceiling", Action: "turn_on", Value: map[string]any{"brightness": 120}}}, CodeInvalid, ""},
		{"value on turn_off", Request{Shown: shownAll, Command: Command{Entity: "light.kitchen_ceiling", Action: "turn_off", Value: map[string]any{"brightness": 1}}}, CodeInvalid, ""},
		{"set without value", Request{Shown: shownAll, Command: Command{Entity: "light.kitchen_ceiling", Action: "set"}}, CodeInvalid, ""},
		{"climate above max", Request{Shown: shownAll, Command: Command{Entity: "climate.hallway", Action: "set", Value: map[string]any{"target_temperature": 31}}}, CodeInvalid, ""},
		{"climate half range", Request{Shown: shownAll, Command: Command{Entity: "climate.hallway", Action: "set", Value: map[string]any{"target_low": 18}}}, CodeInvalid, ""},
		{"climate bad mode", Request{Shown: shownAll, Command: Command{Entity: "climate.hallway", Action: "set", Value: map[string]any{"hvac_mode": "dry"}}}, CodeInvalid, ""},
		{"alarm not on allow", Request{Shown: shownAll, Command: Command{Entity: "alarm_control_panel.house", Action: "arm", Value: map[string]any{"mode": "vacation"}}}, CodeNotControllable, ""},
		{"direct ok", Request{Shown: shownAll, Command: Command{Entity: "light.kitchen_ceiling", Action: "turn_on", Value: map[string]any{"brightness": 40}}}, "", ""},
		{"confirm tier", Request{Shown: shownAll, Command: Command{Entity: "cover.garage_door", Action: "open"}}, "", NeedsConfirm},
		{"confirm tier climate", Request{Shown: shownAll, Command: Command{Entity: "climate.hallway", Action: "set", Value: map[string]any{"target_low": 18, "target_high": 22}}}, "", NeedsConfirm},
	}
	for _, c := range cases {
		res := f.cmd.Do(context.Background(), c.req)
		if res.Needs != c.needs || (c.code == "" && c.needs == "") != res.OK || !res.OK && c.needs == "" && res.Code != c.code {
			t.Errorf("%s: %+v (want code %q needs %q)", c.name, res, c.code, c.needs)
		}
	}
	if len(f.audits) != len(cases) {
		t.Errorf("%d audit events for %d requests", len(f.audits), len(cases))
	}
	if calls := f.src.calls(); len(calls) != 1 || calls[0].Entity != "light.kitchen_ceiling" {
		t.Errorf("executed %v", calls)
	}
}

func TestCommanderToggleResolves(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	if res := f.tap("c1", "light.kitchen_ceiling", ActionToggle, nil, "", ""); !res.OK {
		t.Fatal(res)
	}
	if got := f.src.calls()[0].Action; got != ActionTurnOn {
		t.Errorf("toggle of off light sent %s", got)
	}
	if a := f.audits[0]; a.Action != ActionTurnOn || a.Result != "ok" || a.Origin != OriginTap || a.Tier != TierDirect {
		t.Errorf("audit %+v", a)
	}
}

func TestCommanderConfirmFlow(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	res := f.tap("c1", "cover.garage_door", ActionOpen, nil, "", "")
	if res.Needs != NeedsConfirm || res.Prompt != "Open Garage door?" || !strings.HasPrefix(res.ConfirmToken, "ct_") || res.OK {
		t.Fatalf("%+v", res)
	}
	tok := res.ConfirmToken
	if r := f.tap("c1", "cover.garage_door", ActionOpen, nil, tok, ""); !r.OK {
		t.Fatalf("valid token refused: %+v", r)
	}
	// Single use.
	r := f.tap("c1", "cover.garage_door", ActionOpen, nil, tok, "")
	if r.Needs != NeedsConfirm || r.ConfirmToken == tok {
		t.Errorf("reused token: %+v", r)
	}
	if n := len(f.src.calls()); n != 1 {
		t.Errorf("%d executions", n)
	}
}

func TestCommanderTokenBinding(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	pos := func(p float64) map[string]any { return map[string]any{"position": p} }
	issue := func() string {
		r := f.tap("c1", "cover.garage_door", ActionSet, pos(30), "", "")
		if r.Needs != NeedsConfirm {
			t.Fatalf("%+v", r)
		}
		f.clock.Add(time.Second) // keep the rate limiter happy
		return r.ConfirmToken
	}
	mismatches := []struct {
		name   string
		conn   string
		action string
		value  map[string]any
	}{
		{"other connection", "c2", ActionSet, pos(30)},
		{"changed value", "c1", ActionSet, pos(31)},
		{"other action", "c1", ActionOpen, nil},
	}
	for _, m := range mismatches {
		tok := issue()
		r := f.tap(m.conn, "cover.garage_door", m.action, m.value, tok, "")
		if r.OK || r.Needs != NeedsConfirm || r.ConfirmToken == tok {
			t.Errorf("%s: %+v", m.name, r)
		}
		// The presented token is spent even though it did not match.
		if r := f.tap("c1", "cover.garage_door", ActionSet, pos(30), tok, ""); r.OK {
			t.Errorf("%s: token usable after a mismatch", m.name)
		}
		f.clock.Add(5 * time.Second)
	}
	// Integer and float forms of the same value bind the same.
	tok := issue()
	if r := f.tap("c1", "cover.garage_door", ActionSet, map[string]any{"position": 30}, tok, ""); !r.OK {
		t.Errorf("30 vs 30.0: %+v", r)
	}
	// Expiry.
	tok = issue()
	f.clock.Add(tokenTTL)
	if r := f.tap("c1", "cover.garage_door", ActionSet, pos(30), tok, ""); r.OK || r.Needs != NeedsConfirm {
		t.Errorf("expired token: %+v", r)
	}
	if len(f.src.calls()) != 1 {
		t.Errorf("executions: %v", f.src.calls())
	}
	if r := f.tap("c1", "cover.garage_door", ActionSet, pos(30), "ct_forged", ""); r.Needs != NeedsConfirm {
		t.Errorf("forged token: %+v", r)
	}
}

func TestTokenStoreEviction(t *testing.T) {
	var s tokenStore
	now := newClock().Now()
	first, err := s.issue("b0", now)
	must(t, err)
	var last string
	for i := 1; i <= maxTokens; i++ {
		last, err = s.issue(fmt.Sprintf("b%d", i), now)
		must(t, err)
	}
	if s.len() != maxTokens {
		t.Fatalf("%d tokens", s.len())
	}
	if s.consume(first, "b0", now) {
		t.Error("oldest token not evicted")
	}
	if !s.consume(last, fmt.Sprintf("b%d", maxTokens), now) {
		t.Error("newest token lost")
	}
	if s.consume("", "", now) {
		t.Error("empty token accepted")
	}
	// Expired tokens are pruned on issue.
	_, err = s.issue("x", now.Add(2*tokenTTL))
	must(t, err)
	if s.len() != 1 {
		t.Errorf("%d tokens after prune", s.len())
	}
}

func TestCommanderLockAndAlarm(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{Allow: []string{"lock.front_door", "alarm_control_panel.house"}})
	// Even an allowed lock confirms every command.
	for _, action := range []string{ActionLock, ActionUnlock} {
		r := f.tap("c1", "lock.front_door", action, nil, "", "")
		want := verbs[action] + " Front door?"
		if r.Needs != NeedsConfirm || r.Prompt != want {
			t.Errorf("%s: %+v", action, r)
		}
		if r := f.tap("c1", "lock.front_door", action, nil, r.ConfirmToken, ""); !r.OK {
			t.Errorf("%s confirmed: %+v", action, r)
		}
	}
	// Disarm always needs a code, and a token with an empty code is not enough.
	r := f.tap("c1", "alarm_control_panel.house", ActionDisarm, nil, "", "")
	if r.Needs != NeedsCode || r.Prompt != "Enter the code to disarm House alarm" {
		t.Fatalf("%+v", r)
	}
	r2 := f.tap("c1", "alarm_control_panel.house", ActionDisarm, nil, r.ConfirmToken, "")
	if r2.Needs != NeedsCode || r2.ConfirmToken == r.ConfirmToken {
		t.Fatalf("empty code: %+v", r2)
	}
	f.src.err = &Error{Code: CodeFailed, Msg: "panel said no to 4321"} // a source that leaks the code
	r3 := f.tap("c1", "alarm_control_panel.house", ActionDisarm, nil, r2.ConfirmToken, "4321")
	if r3.OK || r3.Code != CodeFailed || strings.Contains(r3.Error, "4321") {
		t.Errorf("leaky source: %+v", r3)
	}
	if f.src.code != "4321" {
		t.Error("code not passed to the source")
	}
	f.src.err = nil
	f.clock.Add(time.Minute)
	r = f.tap("c1", "alarm_control_panel.house", ActionDisarm, nil, "", "")
	if r = f.tap("c1", "alarm_control_panel.house", ActionDisarm, nil, r.ConfirmToken, "4321"); !r.OK {
		t.Errorf("disarm: %+v", r)
	}
	for _, a := range f.audits {
		if strings.Contains(fmt.Sprintf("%+v", a), "4321") {
			t.Errorf("audit carries the code: %+v", a)
		}
	}
	// Arm with a mode.
	r = f.tap("c1", "alarm_control_panel.house", ActionArm, map[string]any{"mode": "night"}, "", "")
	if r.Needs != NeedsConfirm || r.Prompt != "Arm House alarm?" {
		t.Errorf("arm: %+v", r)
	}
	if r := f.tap("c1", "alarm_control_panel.house", ActionArm, map[string]any{"mode": "vacation"}, "", ""); r.Code != CodeInvalid {
		t.Errorf("arm bad mode: %+v", r)
	}
	if r := f.tap("c1", "alarm_control_panel.house", ActionDisarm, map[string]any{"code": "1"}, "", ""); r.Code != CodeInvalid {
		t.Errorf("disarm with a value: %+v", r)
	}
}

func TestCommanderAgent(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{Allow: []string{"alarm_control_panel.house"}})
	agent := func(id, action string, value map[string]any, code string) Result {
		return f.cmd.Do(context.Background(), Request{Origin: OriginAgent, Code: code, Command: Command{Entity: id, Action: action, Value: value}})
	}
	// No shown check and no confirmation round: the caller's approval gate does that.
	if r := agent("cover.garage_door", ActionOpen, nil, ""); !r.OK {
		t.Errorf("agent cover: %+v", r)
	}
	if r := agent("lock.front_door", ActionUnlock, nil, ""); r.Code != CodeNotControllable {
		t.Errorf("agent unlock of a lock not on allow: %+v", r)
	}
	if r := agent("alarm_control_panel.house", ActionDisarm, nil, ""); r.OK || r.Needs != NeedsCode || r.ConfirmToken != "" {
		t.Errorf("agent disarm without code: %+v", r)
	}
	if r := agent("alarm_control_panel.house", ActionDisarm, nil, "1234"); !r.OK || f.src.code != "1234" {
		t.Errorf("agent disarm with code: %+v", r)
	}
	if r := agent("light.kitchen_ceiling", ActionTurnOn, map[string]any{"brightness": -1}, ""); r.Code != CodeInvalid {
		t.Errorf("agent invalid: %+v", r)
	}
	if last := f.audits[len(f.audits)-1]; last.Origin != OriginAgent || last.Origin.String() != "agent" {
		t.Errorf("audit %+v", last)
	}
}

func TestCommanderDescribe(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	s, tier, err := f.cmd.Describe(Command{Entity: "light.kitchen_ceiling", Action: ActionTurnOn, Value: map[string]any{"color_temp_k": 2700, "brightness": 40.0}})
	if err != nil || tier != TierDirect || s != "Turn on Kitchen ceiling (light.kitchen_ceiling), brightness 40, color_temp_k 2700" {
		t.Errorf("%q %s %v", s, tier, err)
	}
	s, tier, err = f.cmd.Describe(Command{Entity: "climate.hallway", Action: ActionSet, Value: map[string]any{"hvac_mode": "off"}})
	if err != nil || tier != TierConfirm || s != "Change Hallway thermostat (climate.hallway), hvac_mode off" {
		t.Errorf("%q %s %v", s, tier, err)
	}
	if _, tier, err = f.cmd.Describe(Command{Entity: "lock.front_door", Action: ActionUnlock}); CodeOf(err) != CodeNotControllable || tier != TierLocked {
		t.Errorf("lock: %v %s", err, tier)
	}
	if _, _, err = f.cmd.Describe(Command{Entity: "light.nope", Action: ActionTurnOn}); CodeOf(err) != CodeUnavailable {
		t.Errorf("unknown: %v", err)
	}
	if _, _, err = f.cmd.Describe(Command{Entity: "light.kitchen_ceiling", Action: ActionOpen}); CodeOf(err) != CodeInvalid {
		t.Errorf("invalid: %v", err)
	}
	if len(f.audits) != 0 || len(f.src.calls()) != 0 {
		t.Error("Describe executed or audited")
	}
}

func TestCommanderRateLimits(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{Rate: RateConfig{PerEntityBurst: 2, PerEntityPerMinute: 60, GlobalBurst: 3, GlobalPerMinute: 60}})
	on := func(id string) Result { return f.tap("c", id, ActionTurnOn, nil, "", "") }
	for i := 0; i < 2; i++ {
		if !on("light.kitchen_ceiling").OK {
			t.Fatalf("burst refused at %d", i)
		}
	}
	if r := on("light.kitchen_ceiling"); r.Code != CodeRateLimited {
		t.Errorf("per-entity: %+v", r)
	}
	if !on("switch.desk_lamp").OK {
		t.Error("other entity limited by the first one's bucket")
	}
	if r := on("switch.desk_lamp"); r.Code != CodeRateLimited {
		t.Errorf("global: %+v", r)
	}
	f.clock.Add(time.Second) // one token back in each bucket
	if !on("light.kitchen_ceiling").OK {
		t.Error("no refill")
	}
	if r := on("switch.desk_lamp"); r.Code != CodeRateLimited {
		t.Errorf("global refill too fast: %+v", r)
	}
	// A per-entity refusal does not spend a global token.
	f.clock.Add(time.Minute)
	for i := 0; i < 2; i++ {
		on("light.kitchen_ceiling")
	}
	for i := 0; i < 5; i++ {
		on("light.kitchen_ceiling") // limited per entity
	}
	if !on("switch.desk_lamp").OK {
		t.Error("per-entity refusals drained the global bucket")
	}
}

func TestLimiterBoundsBuckets(t *testing.T) {
	l := newLimiter()
	rc := DefaultRate
	now := newClock().Now()
	for i := 0; i < maxBuckets+50; i++ {
		l.allow(fmt.Sprintf("switch.s%d", i), RateConfig{PerEntityBurst: rc.PerEntityBurst, PerEntityPerMinute: 60, GlobalBurst: 1 << 20, GlobalPerMinute: 60}, now)
		now = now.Add(10 * time.Second)
	}
	if len(l.perEntity) > maxBuckets {
		t.Errorf("%d buckets", len(l.perEntity))
	}
}
