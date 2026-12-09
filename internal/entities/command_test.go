package entities

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

type cmdFixture struct {
	reg   *Registry
	src   *fakeSource
	cmd   *Commander
	clock *fakeClock

	mu     sync.Mutex
	audits []AuditEvent
}

func (f *cmdFixture) auditLog() []AuditEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]AuditEvent(nil), f.audits...)
}

// newCmdFixture registers one controllable entity per domain under test.
func newCmdFixture(t *testing.T, cfg ControlConfig) *cmdFixture {
	t.Helper()
	p, err := NewPolicy(cfg)
	must(t, err)
	f := &cmdFixture{src: &fakeSource{name: "fake"}, clock: newClock()}
	f.reg = newReg(t, RegistryOptions{Policy: p, Now: f.clock.Now})
	must(t, f.reg.Register(f.src, 0))
	must(t, f.reg.Apply("fake", []Entity{
		{ID: "light.kitchen_ceiling", Name: "Kitchen ceiling", State: "off", Available: true, Controllable: true,
			Capabilities: []string{CapOnOff, CapBrightness, CapColorTemp}, Identity: "fake:1"},
		{ID: "switch.desk_lamp", Name: "Desk lamp", State: "unknown", Available: true, Controllable: true, Capabilities: []string{CapOnOff}, Identity: "fake:lamp"},
		{ID: "switch.offline", Name: "Offline", Available: false, Controllable: true, Capabilities: []string{CapOnOff}},
		{ID: "cover.garage_door", Name: "Garage door", State: "closed", Available: true, Controllable: true,
			Capabilities: []string{CapPosition, CapStop}, Identity: "fake:garage"},
		{ID: "climate.hallway", Name: "Hallway thermostat", State: "heat", Available: true, Controllable: true,
			Capabilities: []string{CapTargetTemperature, CapHVACMode}, Attributes: map[string]any{"min": 5, "max": 30, "hvac_modes": []string{"off", "heat"}}, Identity: "fake:climate"},
		{ID: "lock.front_door", Name: "Front door", State: "locked", Available: true, Controllable: true, Capabilities: []string{CapLock}, Identity: "fake:lock"},
		{ID: "alarm_control_panel.house", Name: "House alarm", State: "armed_away", Available: true, Controllable: true, Capabilities: []string{CapArm}, Identity: "fake:alarm"},
		{ID: "sensor.water_flow", Name: "Water flow", State: "3", Available: true, Controllable: true},
	}, nil))
	f.cmd = NewCommander(f.reg, CommanderOptions{Now: f.clock.Now, Audit: func(e AuditEvent) {
		f.mu.Lock()
		f.audits = append(f.audits, e)
		f.mu.Unlock()
	}})
	return f
}

func shownAll(string) bool { return true }

func (f *cmdFixture) tap(conn, id, action string, value map[string]any, token, code string) Result {
	return f.cmd.Do(context.Background(), Request{
		Origin: OriginTap, Conn: conn, Shown: shownAll, ConfirmToken: NewSecret(token), Code: NewSecret(code),
		Command: Command{Entity: id, Action: action, Value: value},
	})
}

// agent sends a command as the agent, for the device that holds id now
// (as a prepared command would).
func (f *cmdFixture) agent(id, action string, value map[string]any, code string) Result {
	identity := "fake:none"
	if e, ok := f.reg.Get(id); ok {
		identity = e.Identity
	}
	return f.cmd.Do(context.Background(), Request{Origin: OriginAgent, Identity: identity, Code: NewSecret(code), Command: Command{Entity: id, Action: action, Value: value}})
}

func TestCommanderCheckOrder(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	none := func(string) bool { return false }
	req := func(shown func(string) bool, id, action string, value map[string]any) Request {
		return Request{Conn: "c1", Shown: shown, Command: Command{Entity: id, Action: action, Value: value}}
	}
	cases := []struct {
		name  string
		req   Request
		code  string
		needs string
	}{
		{"bad id", req(shownAll, "Light.X", "turn_on", nil), CodeInvalid, ""},
		{"no connection key", Request{Shown: shownAll, Command: Command{Entity: "switch.desk_lamp", Action: "turn_on"}}, CodeInvalid, ""},
		{"unknown and not shown", req(none, "light.nope", "turn_on", nil), CodeNotShown, ""},
		{"offline and not shown", req(none, "switch.offline", "turn_on", nil), CodeNotShown, ""},
		{"known and not shown", req(none, "switch.desk_lamp", "turn_on", nil), CodeNotShown, ""},
		{"nil shown", req(nil, "switch.desk_lamp", "turn_on", nil), CodeNotShown, ""},
		{"unknown but shown", req(shownAll, "light.nope", "turn_on", nil), CodeUnavailable, ""},
		{"offline", req(shownAll, "switch.offline", "turn_on", nil), CodeUnavailable, ""},
		{"sensor", req(shownAll, "sensor.water_flow", "turn_on", nil), CodeNotControllable, ""},
		{"locked not allowed", req(shownAll, "lock.front_door", "unlock", nil), CodeNotControllable, ""},
		{"not controllable before invalid", req(shownAll, "lock.front_door", "fly", nil), CodeNotControllable, ""},
		{"unknown action", req(shownAll, "switch.desk_lamp", "fly", nil), CodeInvalid, ""},
		{"unsupported action", req(shownAll, "switch.desk_lamp", "open", nil), CodeInvalid, ""},
		{"toggle unknown state", req(shownAll, "switch.desk_lamp", "toggle", nil), CodeInvalid, ""},
		{"brightness out of range", req(shownAll, "light.kitchen_ceiling", "turn_on", map[string]any{"brightness": 120}), CodeInvalid, ""},
		{"value on turn_off", req(shownAll, "light.kitchen_ceiling", "turn_off", map[string]any{"brightness": 1}), CodeInvalid, ""},
		{"set without value", req(shownAll, "light.kitchen_ceiling", "set", map[string]any{}), CodeInvalid, ""},
		{"climate above max", req(shownAll, "climate.hallway", "set", map[string]any{"target_temperature": 31}), CodeInvalid, ""},
		{"climate half range", req(shownAll, "climate.hallway", "set", map[string]any{"target_low": 18}), CodeInvalid, ""},
		{"climate mode not offered", req(shownAll, "climate.hallway", "set", map[string]any{"hvac_mode": "cool"}), CodeInvalid, ""},
		{"alarm not on allow", req(shownAll, "alarm_control_panel.house", "arm", map[string]any{"mode": "away"}), CodeNotControllable, ""},
		{"direct ok", req(shownAll, "light.kitchen_ceiling", "turn_on", map[string]any{"brightness": 40}), "", ""},
		{"empty value is no value", req(shownAll, "light.kitchen_ceiling", "turn_off", map[string]any{}), "", ""},
		{"confirm tier", req(shownAll, "cover.garage_door", "open", nil), "", NeedsConfirm},
		{"confirm tier climate", req(shownAll, "climate.hallway", "set", map[string]any{"hvac_mode": "off"}), "", NeedsConfirm},
	}
	for _, c := range cases {
		res := f.cmd.Do(context.Background(), c.req)
		if res.Needs != c.needs || (c.code == "" && c.needs == "") != res.OK || !res.OK && c.needs == "" && res.Code != c.code {
			t.Errorf("%s: %+v (want code %q needs %q)", c.name, res, c.code, c.needs)
		}
		// Tap errors are generic per code and never name an entity.
		if !res.OK && res.Needs == "" {
			if res.Error != genericMessage(res.Code) || strings.Contains(res.Error, "Desk") || res.Internal == nil {
				t.Errorf("%s: error text %q internal %v", c.name, res.Error, res.Internal)
			}
		}
	}
	if n := len(f.auditLog()); n != len(cases) {
		t.Errorf("%d audit events for %d requests", n, len(cases))
	}
	if a := f.auditLog()[1]; a.Result != CodeInvalid || !strings.Contains(a.Detail, "connection") {
		t.Errorf("missing conn not audited: %+v", a)
	}
	if calls := f.src.calls(); len(calls) != 2 || calls[0].Entity != "light.kitchen_ceiling" || calls[1].Value != nil {
		t.Errorf("executed %+v", calls)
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
	if a := f.auditLog()[0]; a.Action != ActionTurnOn || a.Result != "ok" || a.Origin != OriginTap || a.Tier != TierDirect {
		t.Errorf("audit %+v", a)
	}
}

func TestCommanderSourceErrors(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{})
	f.src.setErr(fmt.Errorf("dial tcp 192.0.2.1:1883: refused"))
	r := f.tap("c1", "light.kitchen_ceiling", ActionTurnOn, nil, "", "")
	if r.Code != CodeFailed || r.Error != genericMessage(CodeFailed) || r.Internal == nil || !strings.Contains(r.Internal.Error(), "refused") {
		t.Errorf("tap: %+v", r)
	}
	r = f.agent("light.kitchen_ceiling", ActionTurnOn, nil, "")
	if r.Code != CodeFailed || r.Error != genericMessage(CodeFailed) || strings.Contains(r.Error, "192.0.2.1") {
		t.Errorf("agent, plain error: %+v", r)
	}
	if a := f.auditLog(); !strings.Contains(a[len(a)-1].Detail, "refused") {
		t.Errorf("audit detail %+v", a[len(a)-1])
	}
	f.src.setErr(&Error{Code: CodeUnavailable, Msg: "bridge offline"})
	if r = f.agent("light.kitchen_ceiling", ActionTurnOn, nil, ""); r.Code != CodeUnavailable || r.Error != "bridge offline" {
		t.Errorf("agent, typed error: %+v", r)
	}
	if r = f.tap("c1", "light.kitchen_ceiling", ActionTurnOn, nil, "", ""); r.Error != genericMessage(CodeUnavailable) {
		t.Errorf("tap, typed error: %+v", r)
	}
}

func TestCommanderAgent(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{Allow: []string{"alarm_control_panel.house"}})
	// No shown check and no confirmation round: the caller's approval gate does that.
	if r := f.agent("cover.garage_door", ActionOpen, nil, ""); !r.OK {
		t.Errorf("agent cover: %+v", r)
	}
	if r := f.agent("lock.front_door", ActionUnlock, nil, ""); r.Code != CodeNotControllable {
		t.Errorf("agent unlock of a lock not on allow: %+v", r)
	}
	for _, code := range []string{"", "1234"} {
		r := f.agent("alarm_control_panel.house", ActionDisarm, nil, code)
		if r.OK || r.Code != CodeDenied || r.Needs != "" || r.ConfirmToken != "" || !strings.Contains(r.Error, "only possible from a device") {
			t.Errorf("agent disarm (code %q): %+v", code, r)
		}
	}
	if len(f.src.calls()) != 1 {
		t.Errorf("agent disarm reached the source: %v", f.src.calls())
	}
	if r := f.agent("alarm_control_panel.house", ActionArm, map[string]any{"mode": "home"}, ""); !r.OK {
		t.Errorf("agent arm: %+v", r)
	}
	if r := f.agent("light.kitchen_ceiling", ActionTurnOn, map[string]any{"brightness": -1}, ""); r.Code != CodeInvalid {
		t.Errorf("agent invalid: %+v", r)
	}
	audits := f.auditLog()
	if last := audits[len(audits)-1]; last.Origin != OriginAgent || last.Origin.String() != "agent" {
		t.Errorf("audit %+v", last)
	}
	if a := audits[2]; a.Action != ActionDisarm || a.Result != CodeDenied {
		t.Errorf("disarm audit %+v", a)
	}
}

func TestCommanderDescribe(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{Allow: []string{"alarm_control_panel.house"}})
	s, tier, err := f.cmd.Describe(Command{Entity: "light.kitchen_ceiling", Action: ActionTurnOn, Value: map[string]any{"color_temp_k": 2700, "brightness": 40.0}})
	if err != nil || tier != TierDirect || s != "Turn on “Kitchen ceiling” (light.kitchen_ceiling), brightness 40, color_temp_k 2700" {
		t.Errorf("%q %s %v", s, tier, err)
	}
	s, tier, err = f.cmd.Describe(Command{Entity: "climate.hallway", Action: ActionSet, Value: map[string]any{"hvac_mode": "off"}})
	if err != nil || tier != TierConfirm || s != "Change “Hallway thermostat” (climate.hallway), hvac_mode off" {
		t.Errorf("%q %s %v", s, tier, err)
	}
	if _, tier, err = f.cmd.Describe(Command{Entity: "lock.front_door", Action: ActionUnlock}); CodeOf(err) != CodeNotControllable || tier != TierLocked {
		t.Errorf("lock: %v %s", err, tier)
	}
	if _, _, err = f.cmd.Describe(Command{Entity: "alarm_control_panel.house", Action: ActionDisarm}); CodeOf(err) != CodeDenied {
		t.Errorf("disarm: %v", err)
	}
	if _, _, err = f.cmd.Describe(Command{Entity: "light.nope", Action: ActionTurnOn}); CodeOf(err) != CodeUnavailable {
		t.Errorf("unknown: %v", err)
	}
	if _, _, err = f.cmd.Describe(Command{Entity: "Light", Action: ActionTurnOn}); CodeOf(err) != CodeInvalid {
		t.Errorf("bad id: %v", err)
	}
	if _, _, err = f.cmd.Describe(Command{Entity: "light.kitchen_ceiling", Action: ActionOpen}); CodeOf(err) != CodeInvalid {
		t.Errorf("invalid: %v", err)
	}
	if len(f.auditLog()) != 0 || len(f.src.calls()) != 0 {
		t.Error("Describe executed or audited")
	}
}

func TestPromptsResistHostileNames(t *testing.T) {
	cases := []struct {
		name, id, action, want string
	}{
		{"Garage door", "cover.garage_door", ActionOpen, "Open “Garage door” (cover.garage_door)?"},
		{"House alarm", "alarm_control_panel.house", ActionDisarm, "Enter the code to disarm “House alarm” (alarm_control_panel.house)"},
		{"", "cover.garage_door", ActionOpen, "Open cover.garage_door?"},
		// The reviewer's three inputs.
		{"Kitchen light? Unlock Front door", "cover.garage_door", ActionOpen, "Open “Kitchen light Unlock Front door” (cover.garage_door)?"},
		{"Garage\u2028Unlock Front door?\u2029", "cover.garage_door", ActionOpen, "Open “Garage Unlock Front door” (cover.garage_door)?"},
		{"Garage \u202Erood tnorF kcolnU\u202C", "cover.garage_door", ActionOpen, "Open “Garage rood tnorF kcolnU” (cover.garage_door)?"},
		// Quotes, zero-width characters, whitespace runs, long names.
		{"a” (lock.front_door) “b", "cover.garage_door", ActionClose, "Close “a' lock.front_door 'b” (cover.garage_door)?"},
		{"Ga\u200Brage\t\t  door!!", "cover.garage_door", ActionOpen, "Open “Garage door” (cover.garage_door)?"},
		{strings.Repeat("x", 100), "cover.garage_door", ActionOpen, "Open “" + strings.Repeat("x", 40) + "” (cover.garage_door)?"},
		{"?!\"", "cover.garage_door", ActionOpen, "Open “'” (cover.garage_door)?"},
		{"\u200B\u2028", "cover.garage_door", ActionOpen, "Open cover.garage_door?"},
		{"Gate (lock.front_door)", "cover.gate_lock_front_door_2", ActionOpen, "Open “Gate lock.front_door” (cover.gate_lock_front_door_2)?"},
	}
	for _, c := range cases {
		e, _ := sanitize(Entity{ID: c.id, Name: c.name})
		got := promptFor(e, c.action)
		if got != c.want {
			t.Errorf("name %q:\n got %q\nwant %q", c.name, got, c.want)
		}
		if strings.Count(got, "?") > 1 || strings.Count(got, "(") > 1 || strings.ContainsAny(got, "\u2028\u2029\u202E\u200B\n") {
			t.Errorf("unsafe prompt %q", got)
		}
	}
}

func TestCommanderWrongCodeLockout(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{Allow: []string{"alarm_control_panel.house"}})
	disarm := func(code string) Result {
		r := f.tap("c1", "alarm_control_panel.house", ActionDisarm, nil, "", "")
		if r.Needs != NeedsCode {
			return r
		}
		return f.tap("c1", "alarm_control_panel.house", ActionDisarm, nil, r.ConfirmToken, code)
	}
	f.src.setErr(fmt.Errorf("panel: %w", ErrWrongCode))
	for i := 0; i < codeFailLimit; i++ {
		r := disarm("1111")
		if r.Code != CodeDenied || strings.Contains(r.Error+r.Internal.Error(), "1111") {
			t.Fatalf("wrong code %d: %+v", i, r)
		}
		f.clock.Add(time.Minute)
	}
	f.src.setErr(nil)
	r := disarm("4321") // right code, but locked out
	if r.Code != CodeRateLimited {
		t.Fatalf("after %d wrong codes: %+v", codeFailLimit, r)
	}
	n := len(f.src.calls())
	if a := f.auditLog(); a[len(a)-1].Result != "code_lockout" {
		t.Errorf("lockout not audited: %+v", a[len(a)-1])
	}
	f.clock.Add(codeLockout)
	if r := disarm("4321"); !r.OK || len(f.src.calls()) != n+1 {
		t.Errorf("after lockout: %+v", r)
	}
	// Wrong codes spread wider than the window never lock out.
	f.src.setErr(ErrWrongCode)
	for i := 0; i < 2*codeFailLimit; i++ {
		if r := disarm("0000"); r.Code != CodeDenied {
			t.Fatalf("spread wrong code %d: %+v", i, r)
		}
		f.clock.Add(codeFailWindow / 4)
	}
	for _, a := range f.auditLog() {
		if s := fmt.Sprintf("%+v", a); strings.Contains(s, "1111") || strings.Contains(s, "4321") {
			t.Errorf("audit carries a code: %+v", a)
		}
	}
	if !errors.Is(fmt.Errorf("x: %w", ErrWrongCode), ErrWrongCode) || CodeOf(ErrWrongCode) != CodeDenied {
		t.Error("ErrWrongCode sentinel")
	}
}

func TestCommanderCodeOnlyForDisarm(t *testing.T) {
	f := newCmdFixture(t, ControlConfig{Allow: []string{"alarm_control_panel.house"}})
	f.src.setErr(fmt.Errorf("light failed on the bus"))
	// A code on another action is ignored: not passed on, not used to blank words.
	r := f.cmd.Do(context.Background(), Request{Origin: OriginTap, Conn: "c1", Shown: shownAll, Code: NewSecret("light"),
		Command: Command{Entity: "light.kitchen_ceiling", Action: ActionTurnOn}})
	if r.Code != CodeFailed || !strings.Contains(r.Internal.Error(), "light failed") || f.src.lastCode() != "" {
		t.Errorf("turn_on with a code: %+v (source saw %q)", r, f.src.lastCode())
	}
	if a := f.auditLog(); !strings.Contains(a[len(a)-1].Detail, "light failed") {
		t.Errorf("audit detail altered: %+v", a[len(a)-1])
	}
	if r := f.cmd.Do(context.Background(), Request{Origin: OriginTap, Conn: "c1", Shown: shownAll, Code: NewSecret("x"),
		Command: Command{Entity: "switch.desk_lamp", Action: ActionTurnOff}}); r.Code != CodeFailed {
		t.Errorf("command with a stray code was not executed: %+v", r)
	}
	// For disarm, source text never reaches Internal or the audit.
	f.src.setErr(&Error{Code: CodeUnavailable, Msg: "panel offline, last code 9"})
	r = f.tap("c1", "alarm_control_panel.house", ActionDisarm, nil, "", "")
	r = f.tap("c1", "alarm_control_panel.house", ActionDisarm, nil, r.ConfirmToken, "9")
	if r.Code != CodeUnavailable || r.Internal.Error() != "disarm: the source reported unavailable" {
		t.Errorf("disarm failure: %+v", r)
	}
	if a := f.auditLog(); a[len(a)-1].Detail != "disarm: the source reported unavailable" {
		t.Errorf("disarm audit: %+v", a[len(a)-1])
	}
}
