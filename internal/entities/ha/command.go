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
	// sent, never earlier.
	withCode bool
}

// Execute implements entities.Source. It refuses with unavailable when
// the id no longer names the device e.Identity was taken for (an HA
// entity id can move to another device by a rename), when Home Assistant
// is not live, or when the entity is unavailable; it re-checks what only
// the device knows (supported features, colour temperature and
// temperature ranges, hvac modes) and sends one service call, or two for a
// climate change of both mode and temperature (mode first; the first
// failure stops it). The alarm code is read from the context only while
// the disarm request is built and never appears in an error.
func (s *Source) Execute(ctx context.Context, e entities.Entity, c entities.Command) error {
	if s.caller == nil {
		return fail(entities.CodeNotControllable, "%s: the home assistant source is read-only", e.ID)
	}
	s.tmu.RLock()
	t, ok := s.taken[e.ID]
	live := s.live
	s.tmu.RUnlock()
	switch {
	case !ok:
		return fail(entities.CodeUnavailable, "%s is not a home assistant entity", e.ID)
	case t.identity != e.Identity:
		return fail(entities.CodeUnavailable, "%s now refers to a different device", e.ID)
	case !live:
		return fail(entities.CodeUnavailable, "home assistant is not connected")
	case !t.available:
		return fail(entities.CodeUnavailable, "%s is unavailable", e.ID)
	case !t.spec.settable:
		return fail(entities.CodeNotControllable, "%s is read-only", e.ID)
	}
	calls, err := compile(e.ID, t, c)
	if err != nil {
		return err
	}
	for i, call := range calls {
		data := call.data
		if call.withCode {
			code, ok := entities.CodeFromContext(ctx)
			if !ok {
				return fail(entities.CodeInvalid, "%s: disarm needs a code", e.ID)
			}
			data["code"] = code.Reveal()
		}
		if err := s.caller.CallService(ctx, t.domain, call.service, data); err != nil {
			step := ""
			if len(calls) > 1 {
				step = fmt.Sprintf(" (step %d of %d)", i+1, len(calls))
			}
			return callFailed(e.ID, t.domain+"/"+call.service+step, err)
		}
	}
	return nil
}

// callFailed maps a Caller error to a contract code. Only a *CallError's
// kind and status are used; the text of any other error is dropped, since
// a transport might have put request data (an alarm code) into it.
func callFailed(id, what string, err error) error {
	var ce *CallError
	if !errors.As(err, &ce) {
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			return fail(entities.CodeUnavailable, "%s: %s timed out", id, what)
		case errors.Is(err, context.Canceled):
			return fail(entities.CodeUnavailable, "%s: %s was cancelled", id, what)
		}
		return fail(entities.CodeFailed, "%s: %s failed (transport error)", id, what)
	}
	switch ce.Kind {
	case KindWrongCode:
		return fmt.Errorf("%s: %s: %w", id, what, entities.ErrWrongCode)
	case KindUnauthorized:
		return fail(entities.CodeFailed, "%s: %s: home assistant rejected the token", id, what)
	case KindNotFound, KindUnavailable, KindTimeout, KindNetwork:
		return fail(entities.CodeUnavailable, "%s: %s: %s", id, what, ce.Error())
	}
	return fail(entities.CodeFailed, "%s: %s: %s", id, what, ce.Error())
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
	case entities.DomainClimate:
		return compileClimate(id, t, c)
	case entities.DomainAlarm:
		return compileAlarm(id, t, c)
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
			lo := 0.0
			if c.Action == entities.ActionTurnOn {
				lo = 1
			}
			f, err := ranged(v, k, lo, 100)
			if err != nil {
				return nil, err
			}
			if f == 0 { // set brightness 0 is off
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

func compileClimate(id string, t target, c entities.Command) ([]serviceCall, error) {
	if c.Action == entities.ActionTurnOff && len(c.Value) == 0 {
		switch {
		case t.spec.features&climateTurnOff != 0:
			return []serviceCall{{service: "turn_off", data: data(id)}}, nil
		case slices.Contains(t.spec.modes, "off"):
			return []serviceCall{{service: "set_hvac_mode", data: data(id, "hvac_mode", "off")}}, nil
		}
		return nil, fail(entities.CodeInvalid, "%s cannot be turned off", id)
	}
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
	var calls []serviceCall
	temp := data(id)
	for _, k := range sortedKeys(c.Value) {
		v := c.Value[k]
		switch k {
		case "hvac_mode":
			m, ok := v.(string)
			if !ok || !slices.Contains(t.spec.modes, m) {
				return nil, fail(entities.CodeInvalid, "%s does not support that hvac_mode", id)
			}
			calls = append(calls, serviceCall{service: "set_hvac_mode", data: data(id, "hvac_mode", m)})
		case "target_temperature":
			if t.spec.features&climateTargetTemp == 0 {
				return nil, fail(entities.CodeInvalid, "%s takes no single target temperature", id)
			}
			f, err := ranged(v, k, lo, hi)
			if err != nil {
				return nil, err
			}
			temp["temperature"] = f
		case "target_low", "target_high":
			if t.spec.features&climateTargetTempRange == 0 {
				return nil, fail(entities.CodeInvalid, "%s takes no target range", id)
			}
			f, err := ranged(v, k, lo, hi)
			if err != nil {
				return nil, err
			}
			temp[map[string]string{"target_low": "target_temp_low", "target_high": "target_temp_high"}[k]] = f
		default:
			return nil, fail(entities.CodeInvalid, "set does not take %q", clip(k))
		}
	}
	_, single := temp["temperature"]
	l, hasLo := temp["target_temp_low"]
	h, hasHi := temp["target_temp_high"]
	switch {
	case hasLo != hasHi:
		return nil, fail(entities.CodeInvalid, "target_low and target_high go together")
	case single && hasLo:
		return nil, fail(entities.CodeInvalid, "give either target_temperature or target_low and target_high")
	case hasLo && l.(float64) > h.(float64):
		return nil, fail(entities.CodeInvalid, "target_low is above target_high")
	}
	if single || hasLo {
		calls = append(calls, serviceCall{service: "set_temperature", data: temp}) // after set_hvac_mode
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
		return []serviceCall{{service: "alarm_disarm", data: data(id), withCode: true}}, nil
	case entities.ActionArm:
		m, ok := onlyKey(c.Value, "mode")
		mode, isStr := m.(string)
		svc, known := armServices[mode]
		if !ok || !isStr || !known || t.spec.features&svc.feature == 0 {
			return nil, fail(entities.CodeInvalid, "%s does not support that arm mode", id)
		}
		if t.spec.codeArmRequired {
			// The contract has no code for arm (v1): a panel that needs one
			// to arm cannot be armed from a tile.
			return nil, fail(entities.CodeInvalid, "%s needs a code to arm, which this client cannot send", id)
		}
		return []serviceCall{{service: svc.service, data: data(id)}}, nil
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
