package ha

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"conduit/internal/entities"
)

func commandFixture(t *testing.T) (*Source, *entities.Registry, *fakeCaller) {
	t.Helper()
	s, reg, fc := newSource(t, nil)
	must(t, setRegs(s, []RegistryEntry{{EntityID: "light.kitchen_ceiling", UniqueID: "u1"}}, nil, nil))
	must(t, s.SetStates([]StateEvent{
		st("light.kitchen_ceiling", "on", attrs(t, `{"supported_color_modes":["color_temp","hs"],"min_color_temp_kelvin":2000,"max_color_temp_kelvin":6500}`)),
		st("light.onoff", "off", attrs(t, `{"supported_color_modes":["onoff"]}`)),
		st("switch.desk_lamp", "off", nil),
		st("fan.attic", "on", attrs(t, `{"supported_features":1}`)),
		st("fan.plain", "on", attrs(t, `{"supported_features":0}`)),
		st("cover.garage_door", "closed", attrs(t, `{"supported_features":15}`)),
		st("cover.basic", "closed", attrs(t, `{"supported_features":3}`)),
		st("lock.front_door", "locked", nil),
		st("climate.hallway", "heat", attrs(t, `{"supported_features":131,"hvac_modes":["off","heat","cool","dry"],"min_temp":7,"max_temp":35}`)),
		st("climate.basic", "heat", attrs(t, `{"supported_features":1,"hvac_modes":["heat","off"]}`)),
		st("alarm_control_panel.house", "armed_away", attrs(t, `{"supported_features":3,"code_arm_required":false}`)),
		st("alarm_control_panel.strict", "disarmed", attrs(t, `{"supported_features":7,"code_arm_required":true}`)),
		st("sensor.water_flow", "3", nil),
	}))
	return s, reg, fc
}

func call(domain, service string, kv ...any) recorded {
	return recorded{domain, service, data(kv[0].(string), kv[1:]...)}
}

func TestExecuteServiceCalls(t *testing.T) {
	const L, C = "light.kitchen_ceiling", "climate.hallway"
	cases := []struct {
		name, id, action string
		value            map[string]any
		want             []recorded
		code             string
	}{
		{"light on", L, "turn_on", nil, []recorded{call("light", "turn_on", L)}, ""},
		{"light off", L, "turn_off", nil, []recorded{call("light", "turn_off", L)}, ""},
		{"light on values", L, "turn_on", map[string]any{"brightness": 40.4, "color_temp_k": 3000.0},
			[]recorded{call("light", "turn_on", L, "brightness_pct", 40, "color_temp_kelvin", 3000)}, ""},
		{"light kelvin clamped high", L, "turn_on", map[string]any{"color_temp_k": 9000},
			[]recorded{call("light", "turn_on", L, "color_temp_kelvin", 6500)}, ""},
		{"light kelvin clamped low", L, "turn_on", map[string]any{"color_temp_k": 1500},
			[]recorded{call("light", "turn_on", L, "color_temp_kelvin", 2000)}, ""},
		{"light set brightness", L, "set", map[string]any{"brightness": 0.4},
			[]recorded{call("light", "turn_on", L, "brightness_pct", 1)}, ""},
		{"light set 0 is off", L, "set", map[string]any{"brightness": 0},
			[]recorded{call("light", "turn_off", L)}, ""},
		{"light set 0 plus ct", L, "set", map[string]any{"brightness": 0, "color_temp_k": 3000}, nil, entities.CodeInvalid},
		{"light on 0 is off", L, "turn_on", map[string]any{"brightness": 0}, []recorded{call("light", "turn_off", L)}, ""},
		{"light over 100", L, "set", map[string]any{"brightness": 101}, nil, entities.CodeInvalid},
		{"light ct out of range", L, "turn_on", map[string]any{"color_temp_k": 500}, nil, entities.CodeInvalid},
		{"light unknown key", L, "turn_on", map[string]any{"rgb": 1}, nil, entities.CodeInvalid},
		{"light off with value", L, "turn_off", map[string]any{"brightness": 1}, nil, entities.CodeInvalid},
		{"onoff light no brightness", "light.onoff", "turn_on", map[string]any{"brightness": 50}, nil, entities.CodeInvalid},
		{"light open", L, "open", nil, nil, entities.CodeInvalid},
		{"switch on", "switch.desk_lamp", "turn_on", nil, []recorded{call("switch", "turn_on", "switch.desk_lamp")}, ""},
		{"switch off", "switch.desk_lamp", "turn_off", nil, []recorded{call("switch", "turn_off", "switch.desk_lamp")}, ""},
		{"switch set", "switch.desk_lamp", "set", map[string]any{"brightness": 1}, nil, entities.CodeInvalid},
		{"fan on", "fan.attic", "turn_on", nil, []recorded{call("fan", "turn_on", "fan.attic")}, ""},
		{"fan off", "fan.attic", "turn_off", nil, []recorded{call("fan", "turn_off", "fan.attic")}, ""},
		{"fan pct", "fan.attic", "set", map[string]any{"percentage": 66.6},
			[]recorded{call("fan", "set_percentage", "fan.attic", "percentage", 67)}, ""},
		{"fan pct unsupported", "fan.plain", "set", map[string]any{"percentage": 50}, nil, entities.CodeInvalid},
		{"fan pct range", "fan.attic", "set", map[string]any{"percentage": -1}, nil, entities.CodeInvalid},
		{"cover open", "cover.garage_door", "open", nil, []recorded{call("cover", "open_cover", "cover.garage_door")}, ""},
		{"cover close", "cover.garage_door", "close", nil, []recorded{call("cover", "close_cover", "cover.garage_door")}, ""},
		{"cover stop", "cover.garage_door", "stop", nil, []recorded{call("cover", "stop_cover", "cover.garage_door")}, ""},
		{"cover position", "cover.garage_door", "set", map[string]any{"position": 30},
			[]recorded{call("cover", "set_cover_position", "cover.garage_door", "position", 30)}, ""},
		{"cover no stop", "cover.basic", "stop", nil, nil, entities.CodeInvalid},
		{"cover no position", "cover.basic", "set", map[string]any{"position": 30}, nil, entities.CodeInvalid},
		{"cover two keys", "cover.garage_door", "set", map[string]any{"position": 30, "brightness": 1}, nil, entities.CodeInvalid},
		{"lock", "lock.front_door", "lock", nil, []recorded{call("lock", "lock", "lock.front_door")}, ""},
		{"unlock", "lock.front_door", "unlock", nil, []recorded{call("lock", "unlock", "lock.front_door")}, ""},
		{"lock toggle", "lock.front_door", "toggle", nil, nil, entities.CodeInvalid},
		{"climate temp", C, "set", map[string]any{"target_temperature": 21.5},
			[]recorded{call("climate", "set_temperature", C, "temperature", 21.5)}, ""},
		{"climate range", C, "set", map[string]any{"target_low": 19, "target_high": 23},
			[]recorded{call("climate", "set_temperature", C, "target_temp_low", 19.0, "target_temp_high", 23.0)}, ""},
		{"climate mode", C, "set", map[string]any{"hvac_mode": "cool"},
			[]recorded{call("climate", "set_hvac_mode", C, "hvac_mode", "cool")}, ""},
		{"climate mode then temp, two calls", C, "set", map[string]any{"target_temperature": 20, "hvac_mode": "heat"},
			[]recorded{call("climate", "set_hvac_mode", C, "hvac_mode", "heat"), call("climate", "set_temperature", C, "temperature", 20.0)}, ""},
		{"climate mode and range", C, "set", map[string]any{"target_low": 19, "target_high": 23, "hvac_mode": "cool"},
			[]recorded{call("climate", "set_hvac_mode", C, "hvac_mode", "cool"),
				call("climate", "set_temperature", C, "target_temp_low", 19.0, "target_temp_high", 23.0)}, ""},
		{"climate bad mode with temp sends nothing", C, "set", map[string]any{"target_temperature": 20, "hvac_mode": "auto"}, nil, entities.CodeInvalid},
		{"climate mode with bad temp sends nothing", C, "set", map[string]any{"target_temperature": 99, "hvac_mode": "heat"}, nil, entities.CodeInvalid},
		{"climate mode not listed", C, "set", map[string]any{"hvac_mode": "auto"}, nil, entities.CodeInvalid},
		{"climate extra mode", C, "set", map[string]any{"hvac_mode": "dry"}, nil, entities.CodeInvalid},
		{"climate below min", C, "set", map[string]any{"target_temperature": 5}, nil, entities.CodeInvalid},
		{"climate above max", C, "set", map[string]any{"target_temperature": 36}, nil, entities.CodeInvalid},
		{"climate half range", C, "set", map[string]any{"target_low": 19}, nil, entities.CodeInvalid},
		{"climate inverted range", C, "set", map[string]any{"target_low": 25, "target_high": 20}, nil, entities.CodeInvalid},
		{"climate both kinds", C, "set", map[string]any{"target_temperature": 20, "target_low": 19, "target_high": 23}, nil, entities.CodeInvalid},
		{"climate range unsupported", "climate.basic", "set", map[string]any{"target_low": 19, "target_high": 23}, nil, entities.CodeInvalid},
		{"climate turn_off is not a climate action", C, "turn_off", nil, nil, entities.CodeInvalid},
		{"climate bad key", C, "set", map[string]any{"fan_mode": "auto"}, nil, entities.CodeInvalid},
		{"arm away", "alarm_control_panel.house", "arm", map[string]any{"mode": "away"},
			[]recorded{call("alarm_control_panel", "alarm_arm_away", "alarm_control_panel.house")}, ""},
		{"arm home", "alarm_control_panel.house", "arm", map[string]any{"mode": "home"},
			[]recorded{call("alarm_control_panel", "alarm_arm_home", "alarm_control_panel.house")}, ""},
		{"arm night unsupported", "alarm_control_panel.house", "arm", map[string]any{"mode": "night"}, nil, entities.CodeInvalid},
		{"arm with code_arm_required is sent", "alarm_control_panel.strict", "arm", map[string]any{"mode": "away"},
			[]recorded{call("alarm_control_panel", "alarm_arm_away", "alarm_control_panel.strict")}, ""},
		{"arm bad mode", "alarm_control_panel.house", "arm", map[string]any{"mode": "vacation"}, nil, entities.CodeInvalid},
		{"disarm without code", "alarm_control_panel.house", "disarm", nil, nil, entities.CodeInvalid},
		{"sensor", "sensor.water_flow", "turn_on", nil, nil, entities.CodeNotControllable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, reg, fc := commandFixture(t)
			err := s.Execute(context.Background(), get(t, reg, c.id), entities.Command{Entity: c.id, Action: c.action, Value: c.value})
			if c.code != "" {
				if entities.CodeOf(err) != c.code {
					t.Fatalf("err %v (code %s), want %s", err, entities.CodeOf(err), c.code)
				}
				if n := len(fc.recorded()); n != 0 {
					t.Fatalf("%d calls made for a refused command", n)
				}
				return
			}
			if err != nil {
				t.Fatalf("err %v", err)
			}
			if got := fc.recorded(); !reflect.DeepEqual(got, c.want) {
				t.Errorf("calls %#v\nwant  %#v", got, c.want)
			}
		})
	}
}

func TestExecuteIdentity(t *testing.T) {
	s, reg, fc := commandFixture(t)
	old := get(t, reg, "light.kitchen_ceiling")
	// A rename in HA gives the entity id to another device (unique id u2).
	must(t, setRegs(s, []RegistryEntry{{EntityID: "light.kitchen_ceiling", UniqueID: "u2"}}, nil, nil))
	err := s.Execute(context.Background(), old, entities.Command{Entity: old.ID, Action: "turn_on"})
	if entities.CodeOf(err) != entities.CodeUnavailable || !strings.Contains(err.Error(), "different device") {
		t.Fatalf("stale identity: %v", err)
	}
	if len(fc.recorded()) != 0 {
		t.Fatal("call made to the wrong device")
	}
	if err := s.Execute(context.Background(), get(t, reg, old.ID), entities.Command{Entity: old.ID, Action: "turn_on"}); err != nil {
		t.Fatalf("current identity: %v", err)
	}
	gone := entities.Entity{ID: "switch.gone", Identity: "ha:switch.gone"}
	if err := s.Execute(context.Background(), gone, entities.Command{Entity: gone.ID, Action: "turn_on"}); entities.CodeOf(err) != entities.CodeUnavailable {
		t.Errorf("unknown id: %v", err)
	}
	must(t, s.HandleState(st("switch.desk_lamp", "unavailable", nil)))
	e := get(t, reg, "switch.desk_lamp")
	if err := s.Execute(context.Background(), e, entities.Command{Entity: e.ID, Action: "turn_on"}); entities.CodeOf(err) != entities.CodeUnavailable {
		t.Errorf("unavailable entity: %v", err)
	}
}

func TestExecuteCallErrors(t *testing.T) {
	cases := []struct {
		err      error
		code     string
		wrong    bool
		contains string
	}{
		{&CallError{Status: 401, Kind: KindUnauthorized}, entities.CodeFailed, false, "home assistant rejected the token"},
		{&CallError{Status: 404, Kind: KindNotFound}, entities.CodeUnavailable, false, "not_found"},
		{&CallError{Status: 503, Kind: KindUnavailable}, entities.CodeUnavailable, false, ""},
		{&CallError{Kind: KindTimeout}, entities.CodeUnavailable, false, ""},
		{&CallError{Kind: KindNetwork}, entities.CodeUnavailable, false, ""},
		{&CallError{Status: 400, Kind: KindWrongCode}, entities.CodeDenied, true, ""},
		{&CallError{Status: 500, Kind: KindFailed}, entities.CodeFailed, false, "HTTP 500"},
		{context.DeadlineExceeded, entities.CodeUnavailable, false, "timed out"},
		{errors.New("boom 1234"), entities.CodeFailed, false, "transport error"},
	}
	for _, c := range cases {
		s, reg, fc := commandFixture(t)
		fc.err = func(string, string) error { return c.err }
		err := s.Execute(context.Background(), get(t, reg, "switch.desk_lamp"), entities.Command{Entity: "switch.desk_lamp", Action: "turn_on"})
		if entities.CodeOf(err) != c.code || errors.Is(err, entities.ErrWrongCode) != c.wrong || !strings.Contains(err.Error(), c.contains) {
			t.Errorf("%v: got %v (code %s)", c.err, err, entities.CodeOf(err))
		}
		if strings.Contains(err.Error(), "1234") {
			t.Errorf("foreign error text kept: %v", err)
		}
	}
}

// No answer in time is entities.ErrTimeout (the device may still act),
// for disarm too, and never a wrong code.
func TestExecuteTimeoutIsUnknownOutcome(t *testing.T) {
	for _, e := range []error{&CallError{Kind: KindTimeout}, context.DeadlineExceeded} {
		s, reg, fc := commandFixture(t)
		fc.err = func(string, string) error { return e }
		err := s.Execute(context.Background(), get(t, reg, "switch.desk_lamp"), entities.Command{Entity: "switch.desk_lamp", Action: "turn_on"})
		if !errors.Is(err, entities.ErrTimeout) || entities.CodeOf(err) != entities.CodeUnavailable {
			t.Errorf("%v: %v", e, err)
		}
		if err := callFailed("alarm_control_panel.house", "a/b", entities.ActionDisarm, e); !errors.Is(err, entities.ErrTimeout) || errors.Is(err, entities.ErrWrongCode) {
			t.Errorf("disarm %v: %v", e, err)
		}
	}
}

func TestClimateTwoCallFailures(t *testing.T) {
	for _, failing := range []string{"set_hvac_mode", "set_temperature"} {
		s, reg, fc := commandFixture(t)
		fc.err = func(_, service string) error {
			if service == failing {
				return &CallError{Status: 500}
			}
			return nil
		}
		err := s.Execute(context.Background(), get(t, reg, "climate.hallway"), entities.Command{Entity: "climate.hallway", Action: "set",
			Value: map[string]any{"hvac_mode": "heat", "target_temperature": 20}})
		if entities.CodeOf(err) != entities.CodeFailed {
			t.Errorf("%s failing: %v", failing, err)
		}
		partial := strings.Contains(err.Error(), "mode changed, temperature not set")
		n := len(fc.recorded())
		switch failing {
		case "set_hvac_mode":
			if n != 1 || partial {
				t.Errorf("mode failed: %d calls, %v", n, err)
			}
		case "set_temperature":
			if n != 2 || !partial {
				t.Errorf("temperature failed after the mode: %d calls, %v", n, err)
			}
		}
	}
}

// Between set_hvac_mode and set_temperature the entity is re-checked: if
// the socket went down or a registry change arrived, the temperature is
// not sent.
func TestClimateSecondCallRechecks(t *testing.T) {
	for _, during := range []string{"disconnect", "registry change"} {
		s, reg, fc := commandFixture(t)
		fc.err = func(_, service string) error {
			if service == "set_hvac_mode" {
				// As if HA's event arrived while the call was in flight.
				if during == "disconnect" {
					_ = s.SetConnected(false)
				} else {
					_ = s.RegistryChanged("climate.hallway")
				}
			}
			return nil
		}
		err := s.Execute(context.Background(), get(t, reg, "climate.hallway"), entities.Command{Entity: "climate.hallway", Action: "set",
			Value: map[string]any{"hvac_mode": "heat", "target_temperature": 20}})
		if entities.CodeOf(err) != entities.CodeUnavailable || !strings.Contains(err.Error(), "mode changed, temperature not set") {
			t.Errorf("%s: %v", during, err)
		}
		if n := len(fc.recorded()); n != 1 {
			t.Errorf("%s: %d calls, want only set_hvac_mode", during, n)
		}
	}
}

// Disarm through the commander: the code reaches the service call data
// and nothing else, and a rejected code is a wrong code.
func TestDisarmCode(t *testing.T) {
	const code = "4321"
	const id = "alarm_control_panel.house"
	s, reg, fc := commandFixture(t)
	pol, err := entities.NewPolicy(entities.ControlConfig{Allow: []string{id}})
	must(t, err)
	reg.SetPolicy(pol)
	var audit []string
	cmd := entities.NewCommander(reg, entities.CommanderOptions{Audit: func(ev entities.AuditEvent) { audit = append(audit, ev.Result+" "+ev.Detail) }})
	do := func() entities.Result {
		req := entities.Request{Origin: entities.OriginTap, Conn: "c1", Shown: func(string) bool { return true },
			Command: entities.Command{Entity: id, Action: "disarm"}}
		r := cmd.Do(context.Background(), req)
		if r.Needs != entities.NeedsCode {
			t.Fatalf("first step: %+v", r)
		}
		req.ConfirmToken, req.Code = entities.NewSecret(r.ConfirmToken), entities.NewSecret(code)
		return cmd.Do(context.Background(), req)
	}
	if r := do(); !r.OK {
		t.Fatalf("disarm: %+v", r)
	}
	want := []recorded{call("alarm_control_panel", "alarm_disarm", id, "code", code)}
	if got := fc.recorded(); !reflect.DeepEqual(got, want) {
		t.Fatalf("calls %#v", got)
	}
	fc.err = func(string, string) error { return &CallError{Status: 400, Kind: KindWrongCode} }
	r := do()
	if r.OK || r.Code != entities.CodeDenied {
		t.Fatalf("wrong code: %+v", r)
	}
	for _, text := range append(audit, r.Error, r.Internal.Error()) {
		if strings.Contains(text, code) {
			t.Fatalf("code leaked: %q", text)
		}
	}
	// Called without the commander there is no code on the context.
	err = s.Execute(context.Background(), get(t, reg, id), entities.Command{Entity: id, Action: "disarm"})
	if entities.CodeOf(err) != entities.CodeInvalid {
		t.Fatalf("disarm without code: %v", err)
	}
}
