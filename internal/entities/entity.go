package entities

import (
	"encoding/json"
	"math"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Domains the package knows by name. Any other domain that matches the id
// pattern is accepted and handled by the policy's unknown-domain rule.
const (
	DomainLight        = "light"
	DomainSwitch       = "switch"
	DomainFan          = "fan"
	DomainCover        = "cover"
	DomainLock         = "lock"
	DomainClimate      = "climate"
	DomainValve        = "valve"
	DomainMediaPlayer  = "media_player"
	DomainAlarm        = "alarm_control_panel"
	DomainSensor       = "sensor"
	DomainBinarySensor = "binary_sensor"
)

// Capabilities, as listed in the wire contract.
const (
	CapOnOff             = "on_off"
	CapBrightness        = "brightness"
	CapColorTemp         = "color_temp"
	CapPercentage        = "percentage"
	CapPosition          = "position"
	CapStop              = "stop"
	CapLock              = "lock"
	CapTargetTemperature = "target_temperature"
	CapHVACMode          = "hvac_mode"
	CapArm               = "arm"
)

// StateUnknown is the state of an entity nothing has reported yet, and of
// the placeholder sent for ids the registry does not know.
const StateUnknown = "unknown"

// Bounds on what a source may put into the registry. Names and attributes
// come from the broker (untrusted), so every one is clipped or dropped here.
const (
	MaxIDLength        = 96
	maxNameRunes       = 80
	maxStateRunes      = 64
	maxAttributes      = 32
	maxAttrKeyLen      = 40
	maxAttrStringRunes = 256
	maxCapabilities    = 16
)

// Entity is the normalized view of one controllable thing or sensor. Its
// JSON form is exactly one entry of the contract's entity_state message.
type Entity struct {
	ID     string
	Domain string
	Name   string
	// Area and Device are informational for the gateway and the agent; they
	// are not part of the wire contract and are never marshaled.
	Area   string
	Device string
	State  string
	// Attributes hold strings, bools and float64 numbers only (see sanitize).
	Attributes   map[string]any
	Capabilities []string
	Available    bool
	// Controllable is set by a source to say it has a command path for the
	// entity; the registry then ANDs it with the policy (see Policy).
	Controllable bool
	// Tier is always computed by the registry from the policy.
	Tier      Tier
	UpdatedAt time.Time

	// ieee is the zigbee IEEE address of the device behind a zigbee2mqtt
	// entity. It is never sent to clients. It exists so a later Home
	// Assistant source can join its entity with the zigbee2mqtt one.
	ieee string
}

// Command is one request to change an entity.
type Command struct {
	Entity string
	Action string
	Value  map[string]any
}

// Command actions, as listed in the wire contract.
const (
	ActionTurnOn  = "turn_on"
	ActionTurnOff = "turn_off"
	ActionToggle  = "toggle"
	ActionSet     = "set"
	ActionOpen    = "open"
	ActionClose   = "close"
	ActionStop    = "stop"
	ActionLock    = "lock"
	ActionUnlock  = "unlock"
	ActionArm     = "arm"
	ActionDisarm  = "disarm"
)

type entityJSON struct {
	ID           string         `json:"id"`
	Domain       string         `json:"domain"`
	Name         string         `json:"name"`
	State        string         `json:"state"`
	Attributes   map[string]any `json:"attributes,omitempty"`
	Capabilities []string       `json:"capabilities,omitempty"`
	Available    bool           `json:"available"`
	Controllable bool           `json:"controllable"`
	Tier         Tier           `json:"tier"`
	TS           string         `json:"ts,omitempty"`
}

// MarshalJSON writes the contract's entity_state entry. Map keys are sorted
// by encoding/json and capabilities are kept sorted, so output is stable.
func (e Entity) MarshalJSON() ([]byte, error) {
	j := entityJSON{
		ID: e.ID, Domain: e.Domain, Name: e.Name, State: e.State,
		Available: e.Available, Controllable: e.Controllable, Tier: e.Tier,
	}
	if j.Tier == "" {
		j.Tier = TierDirect
	}
	if len(e.Attributes) > 0 {
		j.Attributes = e.Attributes
	}
	if len(e.Capabilities) > 0 {
		j.Capabilities = e.Capabilities
	}
	if !e.UpdatedAt.IsZero() {
		j.TS = e.UpdatedAt.UTC().Format(time.RFC3339)
	}
	return json.Marshal(j)
}

// ValidID reports whether id matches ^[a-z_]+\.[a-z0-9_]+$ and is at most
// MaxIDLength bytes long.
func ValidID(id string) bool {
	if len(id) == 0 || len(id) > MaxIDLength {
		return false
	}
	domain, object, ok := strings.Cut(id, ".")
	if !ok || domain == "" || object == "" {
		return false
	}
	for i := 0; i < len(domain); i++ {
		if c := domain[i]; !(c >= 'a' && c <= 'z' || c == '_') {
			return false
		}
	}
	for i := 0; i < len(object); i++ {
		if c := object[i]; !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

// DomainOf returns the part of id before the first dot.
func DomainOf(id string) string {
	d, _, _ := strings.Cut(id, ".")
	return d
}

// Placeholder is what clients are sent for an id the registry does not know.
func Placeholder(id string) Entity {
	return Entity{ID: id, Domain: DomainOf(id), State: StateUnknown, Tier: TierDirect}
}

// clone returns a deep copy, so callers never share maps or slices with the
// registry.
func (e Entity) clone() Entity {
	if e.Attributes != nil {
		a := make(map[string]any, len(e.Attributes))
		for k, v := range e.Attributes {
			a[k] = v
		}
		e.Attributes = a
	}
	if e.Capabilities != nil {
		e.Capabilities = append([]string(nil), e.Capabilities...)
	}
	return e
}

// sameView reports whether two entities would look the same to a client.
// UpdatedAt is deliberately not compared.
func sameView(a, b Entity) bool {
	if a.ID != b.ID || a.Domain != b.Domain || a.Name != b.Name || a.Area != b.Area ||
		a.Device != b.Device || a.State != b.State || a.Available != b.Available ||
		a.Controllable != b.Controllable || a.Tier != b.Tier ||
		len(a.Attributes) != len(b.Attributes) || len(a.Capabilities) != len(b.Capabilities) {
		return false
	}
	for i := range a.Capabilities {
		if a.Capabilities[i] != b.Capabilities[i] {
			return false
		}
	}
	for k, av := range a.Attributes {
		bv, ok := b.Attributes[k]
		if !ok || av != bv { // values are scalars after sanitize, so == is safe
			return false
		}
	}
	return true
}

// sanitize bounds everything a source supplies. It returns false when the
// entity cannot be stored at all (bad id).
func sanitize(e Entity) (Entity, bool) {
	if !ValidID(e.ID) {
		return Entity{}, false
	}
	e.Domain = DomainOf(e.ID)
	e.Name = cleanText(e.Name, maxNameRunes)
	e.Area = cleanText(e.Area, maxNameRunes)
	e.Device = cleanText(e.Device, maxNameRunes)
	e.State = cleanText(e.State, maxStateRunes)
	if e.State == "" {
		e.State = StateUnknown
	}
	e.Attributes = cleanAttributes(e.Attributes)
	e.Capabilities = cleanCapabilities(e.Capabilities)
	return e, true
}

// cleanText drops invalid UTF-8 and control characters, trims spaces and
// clips to max runes.
func cleanText(s string, max int) string {
	if s == "" {
		return s
	}
	s = strings.ToValidUTF8(s, "")
	var b strings.Builder
	n := 0
	for _, r := range s {
		if unicode.IsControl(r) || r == utf8.RuneError {
			continue
		}
		if n == max {
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}

func cleanAttributes(in map[string]any) map[string]any {
	if len(in) == 0 {
		return nil
	}
	keys := make([]string, 0, len(in))
	for k := range in {
		if validAttrKey(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys) // which keys survive the cap must not depend on map order
	out := make(map[string]any, len(keys))
	for _, k := range keys {
		if len(out) == maxAttributes {
			break
		}
		if v, ok := cleanScalar(in[k]); ok {
			out[k] = v
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func validAttrKey(k string) bool {
	if k == "" || len(k) > maxAttrKeyLen {
		return false
	}
	for i := 0; i < len(k); i++ {
		if c := k[i]; !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

// cleanScalar keeps strings, bools and finite numbers (as float64) and drops
// everything else, including nested maps and slices.
func cleanScalar(v any) (any, bool) {
	switch x := v.(type) {
	case string:
		return cleanText(x, maxAttrStringRunes), true
	case bool:
		return x, true
	default:
		f, ok := toFloat(v)
		if !ok {
			return nil, false
		}
		return f, true
	}
}

// toFloat converts the numeric types a source or a caller may hand in.
// Non-finite values are refused.
func toFloat(v any) (float64, bool) {
	var f float64
	switch x := v.(type) {
	case float64:
		f = x
	case float32:
		f = float64(x)
	case int:
		f = float64(x)
	case int32:
		f = float64(x)
	case int64:
		f = float64(x)
	case uint8:
		f = float64(x)
	case json.Number:
		g, err := x.Float64()
		if err != nil {
			return 0, false
		}
		f = g
	default:
		return 0, false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

var knownCapabilities = map[string]bool{
	CapOnOff: true, CapBrightness: true, CapColorTemp: true, CapPercentage: true,
	CapPosition: true, CapStop: true, CapLock: true, CapTargetTemperature: true,
	CapHVACMode: true, CapArm: true,
}

func cleanCapabilities(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, c := range in {
		if knownCapabilities[c] && !seen[c] && len(out) < maxCapabilities {
			seen[c] = true
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return nil
	}
	sort.Strings(out)
	return out
}

func hasCap(e Entity, c string) bool {
	for _, x := range e.Capabilities {
		if x == c {
			return true
		}
	}
	return false
}
