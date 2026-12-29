package ha

import (
	"errors"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"conduit/internal/entities"
)

// view is one entity's normalized state. It is built when a StateEvent
// arrives, so the source never keeps Home Assistant's raw attributes, and
// it is never modified afterwards (maps and slices are shared between
// views and must not be written to).
type view struct {
	state string
	// ok is false when HA reported unavailable or unknown, or a value this
	// domain cannot show; state and attrs are then the last good ones.
	ok       bool
	attrs    map[string]any
	caps     []string
	friendly string
	spec     spec
	// class is the state's device_class, whatever the domain (covers
	// included), for entities.Entity.DeviceClass.
	class string
}

// spec is what Execute needs to know about the device beyond its
// capabilities.
type spec struct {
	settable   bool // the source has a command path for this kind of entity
	features   int  // supported_features
	minK, maxK float64
	modes      []string // hvac modes that may be set: the contract's five, as HA lists them
	minT, maxT float64
	hasMinT    bool
	hasMaxT    bool
}

// Home Assistant supported_features bits used here.
const (
	fanSetSpeed = 1

	coverOpen        = 1
	coverClose       = 2
	coverSetPosition = 4
	coverStop        = 8

	climateTargetTemp      = 1
	climateTargetTempRange = 2

	alarmArmHome  = 1
	alarmArmAway  = 2
	alarmArmNight = 4
)

// Bounds on values taken from Home Assistant.
const (
	maxSensorMagnitude = 1e12 // as the entities package bounds sensor readings
	maxTemperature     = 200  // either unit
	minKelvin          = 1000
	maxKelvin          = 20000
	maxListIn          = 32 // list items read from an attribute
	maxUnitRunes       = 16
	maxClassRunes      = 40
	maxActionRunes     = 24
	maxFeatures        = 1 << 30
	maxRuns            = 1000 // an automation's runs under way
)

var contractModes = []string{"off", "heat", "cool", "heat_cool", "auto"}

var (
	coverStates = set("open", "closed", "opening", "closing")
	// alarmStates are the contract's (v1.2). Any other state HA reports is
	// shown as pending: transitional, so a client never takes it for
	// disarmed.
	alarmStates = set("disarmed", "armed_home", "armed_away", "armed_night", "armed_vacation",
		"armed_custom_bypass", "arming", "disarming", "pending", "triggered")
	// Newer locks also report open and opening (an unlatched door); the
	// contract has neither, and both mean the door is not locked.
	lockStates = map[string]string{"locked": "locked", "unlocked": "unlocked", "locking": "locking",
		"unlocking": "unlocking", "jammed": "jammed", "open": "unlocked", "opening": "unlocking"}
)

func set(xs ...string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

// normalize builds the view of ev for an entity of domain. prev is the
// last view, or nil. A state of unavailable or unknown, or one the domain
// cannot show, keeps prev's state, attributes and capabilities and marks
// the view not ok.
func normalize(domain string, ev StateEvent, prev *view) view {
	a := ev.Attributes
	friendly := entities.CleanName(str(a, "friendly_name"))
	state, attrs, ok := parse(domain, strings.TrimSpace(ev.State), a)
	if !ok {
		if prev != nil {
			v := *prev
			v.ok = false
			if friendly != "" {
				v.friendly = friendly
			}
			return v
		}
		v := view{state: entities.StateUnknown, friendly: friendly}
		v.spec, v.caps = specOf(domain, a)
		return v
	}
	// A scene, script or automation keeps its own attributes only: no
	// generic device attribute.
	if b, ok := number(a, "battery_level"); ok && b >= 0 && b <= 100 && !entities.Opaque(domain) {
		attrs["battery"] = math.Round(b)
	}
	v := view{state: state, ok: true, attrs: attrs, friendly: friendly, class: cleanClip(str(a, "device_class"), maxClassRunes)}
	v.spec, v.caps = specOf(domain, a)
	if domain == entities.DomainClimate && len(v.spec.modes) > 0 {
		attrs["hvac_modes"] = v.spec.modes
	}
	if v.spec.hasMinT {
		attrs["min"] = v.spec.minT
	}
	if v.spec.hasMaxT {
		attrs["max"] = v.spec.maxT
	}
	return v
}

// parse returns the contract state and attributes, or false when the
// state is unavailable, unknown or not one this domain has.
func parse(domain, s string, a map[string]any) (string, map[string]any, bool) {
	if domain == entities.DomainScene {
		return parseScene(s)
	}
	if domain == entities.DomainButton {
		// The time of the last press, unknown before the first: nothing
		// about the door, whose state is its sensor's (doors.go).
		return entities.StateUnknown, map[string]any{}, s != "" && s != "unavailable"
	}
	if s == "" || s == "unavailable" || s == entities.StateUnknown {
		return "", nil, false
	}
	attrs := map[string]any{}
	switch domain {
	case entities.DomainLight:
		if s != "on" && s != "off" {
			return "", nil, false
		}
		if s == "on" {
			if b, ok := number(a, "brightness"); ok && b >= 0 && b <= 255 {
				attrs["brightness"] = brightnessToPct(b)
			}
			if k, ok := number(a, "color_temp_kelvin"); ok && k >= minKelvin && k <= maxKelvin {
				attrs["color_temp_k"] = math.Round(k)
			}
		}
	case entities.DomainSwitch:
		if s != "on" && s != "off" {
			return "", nil, false
		}
	case entities.DomainFan:
		if s != "on" && s != "off" {
			return "", nil, false
		}
		if p, ok := number(a, "percentage"); ok && p >= 0 && p <= 100 {
			attrs["percentage"] = math.Round(p)
		}
	case entities.DomainCover:
		if !coverStates[s] {
			return "", nil, false
		}
		if p, ok := number(a, "current_position"); ok && p >= 0 && p <= 100 {
			attrs["position"] = math.Round(p)
		}
		addClass(attrs, a) // a garage door is not a blind (contract v1.10)
	case entities.DomainLock:
		m, ok := lockStates[s]
		if !ok {
			return "", nil, false
		}
		s = m
	case entities.DomainClimate:
		// The hvac mode, shown as text: the contract's five, dry and
		// fan_only (contract v1.2), or any other mode a device reports.
		// Only the contract's five can ever be set (spec.modes).
		if s = entities.CleanState(s); s == "" {
			return "", nil, false
		}
		for from, to := range map[string]string{"current_temperature": "temperature", "temperature": "target_temperature",
			"target_temp_low": "target_low", "target_temp_high": "target_high"} {
			if t, ok := temperature(a, from); ok {
				attrs[to] = t
			}
		}
		if h, ok := number(a, "current_humidity"); ok && h >= 0 && h <= 100 {
			attrs["humidity"] = h
		}
		if act := cleanClip(str(a, "hvac_action"), maxActionRunes); act != "" {
			attrs["hvac_action"] = act
		}
	case entities.DomainAlarm:
		if !alarmStates[s] {
			s = "pending"
		}
	case entities.DomainScript:
		// A script is on while a run of it is in progress.
		switch s {
		case "on":
			s = stateRunning
		case "off":
			s = stateIdle
		default:
			return "", nil, false
		}
		if t, ok := lastRun(str(a, "last_triggered")); ok {
			attrs["last_run"] = t
		}
	case entities.DomainAutomation:
		// on is enabled. It runs while current is above zero.
		if s != "on" && s != "off" {
			return "", nil, false
		}
		if t, ok := lastRun(str(a, "last_triggered")); ok {
			attrs["last_triggered"] = t
		}
		if n, ok := number(a, "current"); ok && n >= 0 && n <= maxRuns {
			attrs["current"] = math.Round(n)
		}
	case entities.DomainBinarySensor:
		if s != "on" && s != "off" {
			return "", nil, false
		}
		addClass(attrs, a)
	case entities.DomainSensor:
		if !saneReading(s) {
			return "", nil, false // keep the last reading
		}
		s = entities.CleanState(s)
		if s == "" {
			return "", nil, false
		}
		if u := cleanClip(str(a, "unit_of_measurement"), maxUnitRunes); u != "" {
			attrs["unit"] = u
		}
		addClass(attrs, a)
	default:
		return "", nil, false
	}
	return s, attrs, true
}

// Scene and script states (home contract v1.5).
const (
	stateIdle    = "idle"
	stateRunning = "running"
	// maxTimestampBytes bounds a timestamp before it is parsed; HA's
	// longest (microseconds and an offset) is 32 bytes.
	maxTimestampBytes = 40
)

// parseScene: a Home Assistant scene's state is the time it was last
// activated, or unknown (never activated since it was created), or
// unavailable. The contract's state is always idle; a parseable time is
// last_run; unknown, and anything else that is not a time, is idle with
// no last_run (still available: the scene can be activated). Only
// unavailable (or an empty state) makes it unavailable.
func parseScene(s string) (string, map[string]any, bool) {
	if s == "" || s == "unavailable" {
		return "", nil, false
	}
	attrs := map[string]any{}
	if t, ok := lastRun(s); ok {
		attrs["last_run"] = t
	}
	return stateIdle, attrs, true
}

// lastRun turns an HA timestamp (ISO 8601 with an offset, e.g.
// "2026-01-01T10:00:00.123456+00:00") into RFC 3339 UTC at whole
// seconds. Anything longer than maxTimestampBytes, not RFC 3339, or
// before 1970 is refused.
func lastRun(s string) (string, bool) {
	if s == "" || len(s) > maxTimestampBytes {
		return "", false
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil || t.Unix() < 0 {
		return "", false
	}
	return t.UTC().Format(time.RFC3339), true
}

// saneReading refuses a sensor state that looks numeric but is not a
// plain finite decimal of sane size: "NaN", "Inf", "1e400" (ParseFloat
// gives +Inf with ErrRange), hex floats ("0x1p4") and digit separators
// ("1_000"). Text that is not numeric at all ("charging") passes.
func saneReading(s string) bool {
	_, err := strconv.ParseFloat(s, 64)
	numeric := err == nil || errors.Is(err, strconv.ErrRange)
	if !numeric {
		return true
	}
	if !decimalPattern.MatchString(s) || err != nil {
		return false
	}
	f, _ := strconv.ParseFloat(s, 64)
	return math.Abs(f) <= maxSensorMagnitude
}

var decimalPattern = regexp.MustCompile(`^[+-]?([0-9]+\.?[0-9]*|\.[0-9]+)([eE][+-]?[0-9]+)?$`)

func addClass(attrs, a map[string]any) {
	if c := cleanClip(str(a, "device_class"), maxClassRunes); c != "" {
		attrs["device_class"] = c
	}
}

// specOf derives capabilities and the command spec from the attributes.
func specOf(domain string, a map[string]any) (spec, []string) {
	sp := spec{features: features(a)}
	var caps []string
	switch domain {
	case entities.DomainLight:
		sp.settable = true
		caps = append(caps, entities.CapOnOff)
		modes := strList(a, "supported_color_modes")
		for _, m := range modes {
			if m != "onoff" {
				caps = append(caps, entities.CapBrightness)
				break
			}
		}
		if slices.Contains(modes, "color_temp") {
			caps = append(caps, entities.CapColorTemp)
			lo, okLo := number(a, "min_color_temp_kelvin")
			hi, okHi := number(a, "max_color_temp_kelvin")
			if okLo && okHi && lo >= minKelvin && hi <= maxKelvin && lo <= hi {
				sp.minK, sp.maxK = lo, hi
			}
		}
	case entities.DomainSwitch:
		sp.settable = true
		caps = append(caps, entities.CapOnOff)
	case entities.DomainFan:
		sp.settable = true
		caps = append(caps, entities.CapOnOff)
		if sp.features&fanSetSpeed != 0 {
			caps = append(caps, entities.CapPercentage)
		}
	case entities.DomainCover:
		sp.settable = sp.features&(coverOpen|coverClose|coverSetPosition|coverStop) != 0
		if sp.features&coverSetPosition != 0 {
			caps = append(caps, entities.CapPosition)
		}
		if sp.features&coverStop != 0 {
			caps = append(caps, entities.CapStop)
		}
	case entities.DomainLock:
		sp.settable = true
		caps = append(caps, entities.CapLock)
	case entities.DomainButton:
		sp.settable = true
		caps = append(caps, entities.CapUnlock)
	case entities.DomainClimate:
		for _, m := range strList(a, "hvac_modes") {
			if slices.Contains(contractModes, m) && !slices.Contains(sp.modes, m) {
				sp.modes = append(sp.modes, m)
			}
		}
		if sp.features&(climateTargetTemp|climateTargetTempRange) != 0 {
			caps = append(caps, entities.CapTargetTemperature)
		}
		if len(sp.modes) >= 2 {
			caps = append(caps, entities.CapHVACMode)
		}
		sp.minT, sp.hasMinT = temperature(a, "min_temp")
		sp.maxT, sp.hasMaxT = temperature(a, "max_temp")
		if sp.hasMinT && sp.hasMaxT && sp.minT > sp.maxT {
			sp.hasMinT, sp.hasMaxT = false, false
		}
		sp.settable = len(caps) > 0
	case entities.DomainAlarm:
		sp.settable = true
		caps = append(caps, entities.CapArm)
	case entities.DomainScene, entities.DomainScript:
		sp.settable = true
		caps = append(caps, entities.CapRun)
	case entities.DomainAutomation:
		sp.settable = true
		caps = append(caps, entities.CapOnOff, entities.CapRun)
	}
	return sp, caps
}

func features(a map[string]any) int {
	f, ok := number(a, "supported_features")
	if !ok || f < 0 || f > maxFeatures || f != math.Trunc(f) {
		return 0
	}
	return int(f)
}

func number(a map[string]any, key string) (float64, bool) {
	v, ok := a[key]
	if !ok {
		return 0, false
	}
	return entities.Number(v)
}

func temperature(a map[string]any, key string) (float64, bool) {
	t, ok := number(a, key)
	if !ok || math.Abs(t) > maxTemperature {
		return 0, false
	}
	return t, true
}

func str(a map[string]any, key string) string {
	s, _ := a[key].(string)
	return s
}

// strList reads a list of short strings; anything else in it is skipped.
func strList(a map[string]any, key string) []string {
	l, _ := a[key].([]any)
	var out []string
	for i, it := range l {
		if i == maxListIn {
			break
		}
		if s, ok := it.(string); ok && len(s) <= 32 {
			out = append(out, s)
		}
	}
	return out
}

func cleanClip(s string, max int) string {
	r := []rune(entities.CleanState(s))
	if len(r) > max {
		r = r[:max]
	}
	return strings.TrimSpace(string(r))
}

// brightnessToPct maps HA's 0-255 to 0-100 so that 1-255 never becomes 0.
func brightnessToPct(b float64) float64 {
	if b <= 0 {
		return 0
	}
	p := math.Round(b * 100 / 255)
	if p < 1 {
		p = 1
	}
	return math.Min(p, 100)
}
