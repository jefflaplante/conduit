package ha

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"

	"conduit/internal/entities"
)

// serviceCall is one compiled Home Assistant service call.
type serviceCall struct {
	service string
	data    map[string]any
	// withCode: add the alarm code from the context when the request is
	// sent, never earlier. needCode: refuse without one (disarm).
	withCode, needCode bool
}

// Execute implements entities.Source. It refuses with unavailable when
// the id no longer names the device e.Identity was taken for (an HA
// entity id can move to another device by a rename), when Home Assistant
// is not live, or when the entity is unavailable; it re-checks what only
// the device knows (supported features, colour temperature and
// temperature ranges, hvac modes) and sends one service call, or two for a
// climate change of both mode and temperature (set_hvac_mode, then
// set_temperature; the first failure stops it, and a failure of the
// second says "mode changed, temperature not set" in the internal
// error). Commands need the WebSocket: while the source is not connected
// (SetConnected(false), including while states come from the REST
// fallback) every command is refused with unavailable. The alarm code is read from the context only while
// the disarm request is built and never appears in an error.
func (s *Source) Execute(ctx context.Context, e entities.Entity, c entities.Command) error {
	if s.caller == nil {
		return fail(entities.CodeNotControllable, "%s: the home assistant source is read-only", e.ID)
	}
	s.tmu.RLock()
	t, ok := s.taken[e.ID]
	live, wsUp := s.live, s.wsUp
	pending := s.pendingLocked(e.ID)
	s.tmu.RUnlock()
	switch {
	case !ok:
		return fail(entities.CodeUnavailable, "%s is not a home assistant entity", e.ID)
	case !wsUp:
		return fail(entities.CodeUnavailable, "%s: commands need the home assistant websocket, which is down", e.ID)
	case pending:
		return fail(entities.CodeUnavailable, "%s: a home assistant registry change is pending", e.ID)
	case t.identity != e.Identity:
		return fail(entities.CodeUnavailable, "%s now refers to a different device", e.ID)
	case !live:
		return fail(entities.CodeUnavailable, "home assistant is not connected")
	case !t.available:
		return fail(entities.CodeUnavailable, "%s is unavailable", e.ID)
	case !t.spec.settable:
		return fail(entities.CodeNotControllable, "%s is read-only", e.ID)
	}
	if c.Action == entities.ActionLock && !slices.Contains(e.Capabilities, entities.CapLock) {
		return fail(entities.CodeInvalid, "%s does not support %s", e.ID, c.Action) // it locks itself (doors.go)
	}
	calls, err := compile(e.ID, t, c)
	if err != nil {
		return err
	}
	for i, call := range calls {
		if i > 0 {
			// Only climate sends two calls. The first changed the mode;
			// re-check that the id still names this device and may be
			// commanded before sending the temperature.
			if why := s.stillCommandable(e); why != "" {
				return fail(entities.CodeUnavailable, "%s: %s/%s (mode changed, temperature not set): %s", e.ID, t.domain, call.service, why)
			}
		}
		data := call.data
		if call.withCode {
			code, ok := entities.CodeFromContext(ctx)
			if !ok && call.needCode {
				return fail(entities.CodeInvalid, "%s: disarm needs a code", e.ID)
			}
			if ok {
				data["code"] = code.Reveal()
			}
		}
		if err := s.caller.CallService(ctx, t.domain, call.service, data); err != nil {
			what := t.domain + "/" + call.service
			if i > 0 { // only climate: set_hvac_mode succeeded
				what += " (mode changed, temperature not set)"
			}
			return callFailed(e.ID, what, c.Action, err)
		}
	}
	return nil
}

// stillCommandable re-checks, between two calls of one command, what
// Execute checked before the first: "" when e may still be commanded.
func (s *Source) stillCommandable(e entities.Entity) string {
	s.tmu.RLock()
	defer s.tmu.RUnlock()
	t, ok := s.taken[e.ID]
	switch {
	case !ok:
		return "no longer a home assistant entity"
	case !s.wsUp:
		return "the websocket went down"
	case s.pendingLocked(e.ID):
		return "a registry change is pending"
	case t.identity != e.Identity:
		return "now refers to a different device"
	}
	return ""
}

// callFailed maps a Caller error to a contract code. Only a *CallError's
// kind and status are used; the text of any other error is dropped, since
// a transport might have put request data (an alarm code) into it.
//
//   - No answer in time (timeout, an expired ctx) is entities.ErrTimeout:
//     unavailable, outcome unknown (the device may still act).
//   - Other transport failures (unavailable, network, a cancelled ctx)
//     and not found are unavailable; a rejected token is
//     failed with "home assistant rejected the token".
//   - disarm: every other failure (wrong code, rejected, failed, code
//     required, an error of unknown type) is entities.ErrWrongCode, so an
//     unrecognized rejection counts toward the commander's wrong-code
//     lockout instead of allowing unlimited guessing (fail closed).
//   - Otherwise: wrong code is ErrWrongCode, code required is
//     entities.ErrCodeRequired, the rest failed.
func callFailed(id, what, action string, err error) error {
	kind := KindFailed
	detail := "transport error"
	var ce *CallError
	switch {
	case errors.As(err, &ce):
		kind, detail = ce.Kind, ce.Error()
	case errors.Is(err, context.DeadlineExceeded):
		kind, detail = KindTimeout, "timed out"
	case errors.Is(err, context.Canceled):
		kind, detail = KindNetwork, "cancelled"
	}
	switch kind {
	case KindTimeout: // no answer: the device may still have acted
		return fmt.Errorf("%s: %s: %s: %w", id, what, detail, entities.ErrTimeout)
	case KindUnavailable, KindNetwork:
		return fail(entities.CodeUnavailable, "%s: %s: %s", id, what, detail)
	case KindUnauthorized:
		return fail(entities.CodeFailed, "%s: %s: home assistant rejected the token", id, what)
	}
	if kind == KindNotFound { // the service or entity is gone; no code was checked
		return fail(entities.CodeUnavailable, "%s: %s: %s", id, what, detail)
	}
	if action == entities.ActionDisarm {
		return fmt.Errorf("%s: %s: rejected (%s), counted as a wrong code: %w", id, what, kind, entities.ErrWrongCode)
	}
	switch kind {
	case KindWrongCode:
		return fmt.Errorf("%s: %s: %w", id, what, entities.ErrWrongCode)
	case KindCodeRequired:
		return fmt.Errorf("%s: %s: %w", id, what, entities.ErrCodeRequired)
	}
	return fail(entities.CodeFailed, "%s: %s: %s", id, what, detail)
}

func fail(code, format string, args ...any) *entities.Error {
	return &entities.Error{Code: code, Msg: fmt.Sprintf(format, args...)}
}

// compile turns a validated command into service calls. toggle must
// already be resolved by the commander.
func compile(id string, t target, c entities.Command) ([]serviceCall, error) {
	one := func(service string, kv ...any) ([]serviceCall, error) {
		return []serviceCall{{service: service, data: data(id, kv...)}}, nil
	}
	bad := func() ([]serviceCall, error) {
		return nil, fail(entities.CodeInvalid, "%s does not support %s", id, c.Action)
	}
	noValue := len(c.Value) == 0
	switch t.domain {
	case entities.DomainSensor, entities.DomainBinarySensor:
		return nil, fail(entities.CodeNotControllable, "%s is a sensor", id)
	case entities.DomainLight:
		return compileLight(id, t, c)
	case entities.DomainSwitch, entities.DomainFan:
		switch {
		case c.Action == entities.ActionTurnOn && noValue:
			return one("turn_on")
		case c.Action == entities.ActionTurnOff && noValue:
			return one("turn_off")
		case c.Action == entities.ActionSet && t.domain == entities.DomainFan:
			p, ok := onlyKey(c.Value, "percentage")
			if !ok || t.spec.features&fanSetSpeed == 0 {
				return bad()
			}
			f, err := ranged(p, "percentage", 0, 100)
			if err != nil {
				return nil, err
			}
			return one("set_percentage", "percentage", int(math.Round(f)))
		}
	case entities.DomainCover:
		switch {
		case c.Action == entities.ActionOpen && noValue && t.spec.features&coverOpen != 0:
			return one("open_cover")
		case c.Action == entities.ActionClose && noValue && t.spec.features&coverClose != 0:
			return one("close_cover")
		case c.Action == entities.ActionStop && noValue && t.spec.features&coverStop != 0:
			return one("stop_cover")
		case c.Action == entities.ActionSet && t.spec.features&coverSetPosition != 0:
			p, ok := onlyKey(c.Value, "position")
			if !ok {
				return bad()
			}
			f, err := ranged(p, "position", 0, 100)
			if err != nil {
				return nil, err
			}
			return one("set_cover_position", "position", int(math.Round(f)))
		}
	case entities.DomainLock:
		switch {
		case c.Action == entities.ActionLock && noValue:
			return one("lock")
		case c.Action == entities.ActionUnlock && noValue:
			return one("unlock")
		}
	case entities.DomainButton:
		if c.Action == entities.ActionUnlock && noValue {
			return one("press")
		}
	case entities.DomainClimate:
		return compileClimate(id, t, c)
	case entities.DomainAlarm:
		return compileAlarm(id, t, c)
	case entities.DomainScene, entities.DomainScript:
		// scene.turn_on / script.turn_on with entity_id alone: never
		// variables, a transition or any other key, whatever the command
		// carried. HA answers script.turn_on once the script has STARTED,
		// not when it finishes (the script integration runs it in the
		// background; calling script.<name> instead would wait), so this
		// is an ordinary 5 s call. A scene's turn_on waits until HA has
		// applied the scene's states, so it has its own 9 s class
		// (timeouts.go). Neither behaviour has been verified against a
		// real instance.
		if c.Action == entities.ActionRun && noValue {
			return one("turn_on")
		}
	case entities.DomainAutomation:
		// turn_off keeps HA's stop_actions default (a run under way is
		// stopped). trigger is sent with entity_id alone, so HA's default
		// skip_condition applies: the conditions are not checked.
		switch {
		case !noValue:
		case c.Action == entities.ActionTurnOn:
			return one("turn_on")
		case c.Action == entities.ActionTurnOff:
			return one("turn_off")
		case c.Action == entities.ActionRun:
			return one("trigger")
		}
	}
	return bad()
}

func compileLight(id string, t target, c entities.Command) ([]serviceCall, error) {
	switch c.Action {
	case entities.ActionTurnOff:
		if len(c.Value) > 0 {
			return nil, fail(entities.CodeInvalid, "turn_off takes no value")
		}
		return []serviceCall{{service: "turn_off", data: data(id)}}, nil
	case entities.ActionTurnOn, entities.ActionSet:
	default:
		return nil, fail(entities.CodeInvalid, "%s does not support %s", id, c.Action)
	}
	if c.Action == entities.ActionSet && len(c.Value) == 0 {
		return nil, fail(entities.CodeInvalid, "set needs a value")
	}
	d := data(id)
	for _, k := range sortedKeys(c.Value) {
		v := c.Value[k]
		switch k {
		case "brightness":
			if !slices.Contains(t.caps, entities.CapBrightness) {
				return nil, fail(entities.CodeInvalid, "%s has no brightness", id)
			}
			f, err := ranged(v, k, 0, 100)
			if err != nil {
				return nil, err
			}
			if f == 0 { // brightness 0 is off (the commander refuses it for turn_on; set sends it)
				if len(c.Value) > 1 {
					return nil, fail(entities.CodeInvalid, "brightness 0 turns %s off and takes no other value", id)
				}
				return []serviceCall{{service: "turn_off", data: data(id)}}, nil
			}
			d["brightness_pct"] = max(1, int(math.Round(f)))
		case "color_temp_k":
			if !slices.Contains(t.caps, entities.CapColorTemp) {
				return nil, fail(entities.CodeInvalid, "%s has no color_temp", id)
			}
			f, err := ranged(v, k, minKelvin, maxKelvin)
			if err != nil {
				return nil, err
			}
			if t.spec.maxK > 0 {
				f = math.Max(t.spec.minK, math.Min(t.spec.maxK, f))
			}
			d["color_temp_kelvin"] = int(math.Round(f))
		default:
			return nil, fail(entities.CodeInvalid, "%s does not take %q", c.Action, clip(k))
		}
	}
	return []serviceCall{{service: "turn_on", data: d}}, nil
}

// compileClimate checks everything before anything is sent (the mode
// against the device's hvac_modes, temperatures against its min/max) and
// returns one or two calls. A mode with a temperature is two calls:
// set_hvac_mode, then set_temperature without hvac_mode. climate's
// set_temperature schema accepts hvac_mode, but core passes it through to
// the integration's async_set_temperature(**kwargs) without validating it
// or calling async_set_hvac_mode (homeassistant/components/climate/
// services.py), and integrations that ignore it report success with the
// mode unchanged.
func compileClimate(id string, t target, c entities.Command) ([]serviceCall, error) {
	if c.Action != entities.ActionSet || len(c.Value) == 0 {
		return nil, fail(entities.CodeInvalid, "%s does not support %s", id, c.Action)
	}
	lo, hi := -float64(maxTemperature), float64(maxTemperature)
	if t.spec.hasMinT {
		lo = t.spec.minT
	}
	if t.spec.hasMaxT {
		hi = t.spec.maxT
	}
	d := data(id)
	mode := ""
	for _, k := range sortedKeys(c.Value) {
		v := c.Value[k]
		switch k {
		case "hvac_mode":
			m, ok := v.(string)
			if !ok || !slices.Contains(t.spec.modes, m) {
				return nil, fail(entities.CodeInvalid, "%s does not support that hvac_mode", id)
			}
			mode = m
		case "target_temperature":
			if t.spec.features&climateTargetTemp == 0 {
				return nil, fail(entities.CodeInvalid, "%s takes no single target temperature", id)
			}
			f, err := ranged(v, k, lo, hi)
			if err != nil {
				return nil, err
			}
			d["temperature"] = f
		case "target_low", "target_high":
			if t.spec.features&climateTargetTempRange == 0 {
				return nil, fail(entities.CodeInvalid, "%s takes no target range", id)
			}
			f, err := ranged(v, k, lo, hi)
			if err != nil {
				return nil, err
			}
			d[map[string]string{"target_low": "target_temp_low", "target_high": "target_temp_high"}[k]] = f
		default:
			return nil, fail(entities.CodeInvalid, "set does not take %q", clip(k))
		}
	}
	_, single := d["temperature"]
	l, hasLo := d["target_temp_low"]
	h, hasHi := d["target_temp_high"]
	switch {
	case hasLo != hasHi:
		return nil, fail(entities.CodeInvalid, "target_low and target_high go together")
	case single && hasLo:
		return nil, fail(entities.CodeInvalid, "give either target_temperature or target_low and target_high")
	case hasLo && l.(float64) > h.(float64):
		return nil, fail(entities.CodeInvalid, "target_low is above target_high")
	}
	var calls []serviceCall
	if mode != "" {
		calls = append(calls, serviceCall{service: "set_hvac_mode", data: data(id, "hvac_mode", mode)})
	}
	if single || hasLo {
		calls = append(calls, serviceCall{service: "set_temperature", data: d})
	}
	return calls, nil
}

var armServices = map[string]struct {
	service string
	feature int
}{
	"home":  {"alarm_arm_home", alarmArmHome},
	"away":  {"alarm_arm_away", alarmArmAway},
	"night": {"alarm_arm_night", alarmArmNight},
}

func compileAlarm(id string, t target, c entities.Command) ([]serviceCall, error) {
	switch c.Action {
	case entities.ActionDisarm:
		if len(c.Value) > 0 {
			return nil, fail(entities.CodeInvalid, "disarm takes no value")
		}
		return []serviceCall{{service: "alarm_disarm", data: data(id), withCode: true, needCode: true}}, nil
	case entities.ActionArm:
		m, ok := onlyKey(c.Value, "mode")
		mode, isStr := m.(string)
		svc, known := armServices[mode]
		if !ok || !isStr || !known || t.spec.features&svc.feature == 0 {
			return nil, fail(entities.CodeInvalid, "%s does not support that arm mode", id)
		}
		// Not refused locally when code_arm_required: HA may hold a
		// default code for the panel. A code on the context is sent;
		// HA's "code required" answer becomes entities.ErrCodeRequired.
		return []serviceCall{{service: svc.service, data: data(id), withCode: true}}, nil
	}
	return nil, fail(entities.CodeInvalid, "%s does not support %s", id, c.Action)
}

// data builds a fresh request body with entity_id and the given pairs.
func data(id string, kv ...any) map[string]any {
	d := map[string]any{"entity_id": id}
	for i := 0; i+1 < len(kv); i += 2 {
		d[kv[i].(string)] = kv[i+1]
	}
	return d
}

// onlyKey returns value[key] when it is the only key.
func onlyKey(value map[string]any, key string) (any, bool) {
	v, ok := value[key]
	return v, ok && len(value) == 1
}

func ranged(v any, k string, lo, hi float64) (float64, error) {
	f, ok := entities.Number(v)
	if !ok {
		return 0, fail(entities.CodeInvalid, "%s must be a number", k)
	}
	if f < lo || f > hi {
		return 0, fail(entities.CodeInvalid, "%s is out of range", k)
	}
	return f, nil
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
