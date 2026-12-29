package entities

import (
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Value ranges every source can rely on after validation.
const (
	minColorTempK = 1000
	maxColorTempK = 20000
	// maxTargetTemperature is a sanity bound, in either unit, applied when
	// the entity does not report its own min/max.
	maxTargetTemperature = 200
)

var hvacModes = map[string]bool{"off": true, "heat": true, "cool": true, "heat_cool": true, "auto": true}
var armModes = map[string]bool{"home": true, "away": true, "night": true}

// runDomains are the domains whose only action is run (home contract
// v1.5).
var runDomains = map[string]bool{DomainScene: true, DomainScript: true}

// takesAction: a scene or script takes run and nothing else, an
// automation is also turned on and off (enabled and disabled), and nothing
// else takes run.
func takesAction(domain, action string) bool {
	if domain == DomainAutomation {
		return action == ActionRun || action == ActionTurnOn || action == ActionTurnOff
	}
	return runDomains[domain] == (action == ActionRun)
}

// Opaque reports whether what a command to domain does is up to its author
// (a scene, script or automation may move a lock or a door): the agent
// needs the owner's approval in a live conversation for every one.
func Opaque(domain string) bool { return confirmByDefault[domain] }

// resolveToggle turns toggle into an explicit turn_on/turn_off from the
// entity's known state, so nothing ever sends a blind TOGGLE to a device.
func resolveToggle(e Entity, c Command) (Command, error) {
	if c.Action != ActionToggle {
		return c, nil
	}
	if !hasCap(e, CapOnOff) {
		return c, errf(CodeInvalid, "%s cannot be toggled", e.ID)
	}
	if len(c.Value) > 0 {
		return c, errf(CodeInvalid, "toggle takes no value")
	}
	switch e.State {
	case "on":
		c.Action = ActionTurnOff
	case "off":
		c.Action = ActionTurnOn
	default:
		return c, errf(CodeInvalid, "cannot toggle %s: its state is %q", e.ID, e.State)
	}
	return c, nil
}

// validateCommand checks an action and its value against the entity's
// domain and capabilities. toggle must already be resolved. Errors carry
// CodeInvalid; value contents are named only by key, never echoed for
// arm/disarm.
func validateCommand(e Entity, c Command) error {
	if !takesAction(e.Domain, c.Action) {
		return unsupported(e, c)
	}
	switch c.Action {
	case ActionRun:
		if !hasCap(e, CapRun) {
			return unsupported(e, c)
		}
		return noValue(c)
	case ActionTurnOn:
		if !hasCap(e, CapOnOff) {
			return unsupported(e, c)
		}
		return checkValue(e, c, map[string]bool{"brightness": true, "color_temp_k": true}, false)
	case ActionTurnOff:
		if !hasCap(e, CapOnOff) {
			return unsupported(e, c)
		}
		return noValue(c)
	case ActionSet:
		return checkValue(e, c, map[string]bool{
			"brightness": true, "percentage": true, "position": true, "target_temperature": true,
			"target_low": true, "target_high": true, "hvac_mode": true,
		}, true)
	case ActionOpen, ActionClose:
		if e.Domain != DomainCover && e.Domain != DomainValve {
			return unsupported(e, c)
		}
		return noValue(c)
	case ActionStop:
		if !hasCap(e, CapStop) {
			return unsupported(e, c)
		}
		return noValue(c)
	case ActionLock, ActionUnlock:
		if !hasCap(e, CapLock) && !(c.Action == ActionUnlock && hasCap(e, CapUnlock)) {
			return unsupported(e, c)
		}
		return noValue(c)
	case ActionArm:
		if !hasCap(e, CapArm) {
			return unsupported(e, c)
		}
		if len(c.Value) != 1 {
			return errf(CodeInvalid, "arm needs exactly one value, mode")
		}
		m, ok := c.Value["mode"].(string)
		if !ok || !armModes[m] {
			return errf(CodeInvalid, "arm mode must be home, away or night")
		}
		return nil
	case ActionDisarm:
		if !hasCap(e, CapArm) {
			return unsupported(e, c)
		}
		return noValue(c)
	case ActionToggle:
		return errf(CodeInvalid, "toggle must be resolved before validation")
	}
	return errf(CodeInvalid, "unknown action %q", clipForError(c.Action))
}

func unsupported(e Entity, c Command) error {
	return errf(CodeInvalid, "%s does not support %s", e.ID, c.Action)
}

func noValue(c Command) error {
	if len(c.Value) > 0 {
		return errf(CodeInvalid, "%s takes no value", c.Action)
	}
	return nil
}

// checkValue validates every key of c.Value. needOne requires at least one.
func checkValue(e Entity, c Command, allowed map[string]bool, needOne bool) error {
	if needOne && len(c.Value) == 0 {
		return errf(CodeInvalid, "%s needs a value", c.Action)
	}
	keys := make([]string, 0, len(c.Value))
	for k := range c.Value {
		keys = append(keys, k)
	}
	sort.Strings(keys) // report the same error for the same input
	for _, k := range keys {
		if !allowed[k] {
			return errf(CodeInvalid, "%s does not take %q", c.Action, clipForError(k))
		}
		if err := checkKey(e, c, k, c.Value[k]); err != nil {
			return err
		}
	}
	_, lo := c.Value["target_low"]
	_, hi := c.Value["target_high"]
	if lo != hi {
		return errf(CodeInvalid, "target_low and target_high go together")
	}
	if lo && hi {
		l, _ := toFloat(c.Value["target_low"])
		h, _ := toFloat(c.Value["target_high"])
		if l > h {
			return errf(CodeInvalid, "target_low is above target_high")
		}
	}
	return nil
}

func checkKey(e Entity, c Command, k string, v any) error {
	if k == "hvac_mode" {
		if !hasCap(e, CapHVACMode) {
			return errf(CodeInvalid, "%s has no hvac_mode", e.ID)
		}
		s, ok := v.(string)
		if !ok || !hvacModes[s] {
			return errf(CodeInvalid, "hvac_mode must be off, heat, cool, heat_cool or auto")
		}
		if supported, ok := e.Attributes["hvac_modes"].([]string); ok && !slices.Contains(supported, s) {
			return errf(CodeInvalid, "%s does not support hvac_mode %s", e.ID, s)
		}
		return nil
	}
	f, ok := toFloat(v)
	if !ok {
		return errf(CodeInvalid, "%s must be a number", k)
	}
	switch k {
	case "brightness":
		if !hasCap(e, CapBrightness) {
			return errf(CodeInvalid, "%s has no brightness", e.ID)
		}
		min := 0.0
		if c.Action == ActionTurnOn {
			min = 1 // turning on to 0 % is ambiguous; use turn_off or set
		}
		return inRange(k, f, min, 100)
	case "color_temp_k":
		if !hasCap(e, CapColorTemp) {
			return errf(CodeInvalid, "%s has no color_temp", e.ID)
		}
		return inRange(k, f, minColorTempK, maxColorTempK)
	case "percentage":
		if !hasCap(e, CapPercentage) {
			return errf(CodeInvalid, "%s has no percentage", e.ID)
		}
		return inRange(k, f, 0, 100)
	case "position":
		if !hasCap(e, CapPosition) {
			return errf(CodeInvalid, "%s has no position", e.ID)
		}
		return inRange(k, f, 0, 100)
	default: // target_temperature, target_low, target_high
		if !hasCap(e, CapTargetTemperature) {
			return errf(CodeInvalid, "%s has no target temperature", e.ID)
		}
		lo, hi := -maxTargetTemperature*1.0, maxTargetTemperature*1.0
		if m, ok := toFloat(e.Attributes["min"]); ok {
			lo = m
		}
		if m, ok := toFloat(e.Attributes["max"]); ok {
			hi = m
		}
		return inRange(k, f, lo, hi)
	}
}

func inRange(k string, f, lo, hi float64) error {
	if f < lo || f > hi {
		return errf(CodeInvalid, "%s must be between %s and %s", k, shortNumber(lo), shortNumber(hi))
	}
	return nil
}

// clipForError keeps caller-supplied strings short in error text.
func clipForError(s string) string {
	s = cleanText(s, 40)
	return strings.TrimSpace(s)
}

// shortNumber renders a number with at most two decimals and no trailing
// zeros: 21.5, 3000, 0.25.
func shortNumber(f float64) string {
	f = math.Round(f*100) / 100
	if f == 0 {
		f = 0 // no "-0"
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}
