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
	// DomainScene and DomainScript are Home Assistant scenes and scripts
	// (home contract v1.5): one action, run, and no state the gateway can
	// predict.
	DomainScene  = "scene"
	DomainScript = "script"
	// DomainAutomation is a Home Assistant automation (home contract
	// v1.9): on or off (enabled), and run now.
	DomainAutomation = "automation"
	// DomainButton is the unlock button of an access-controlled door (home
	// contract v1.10): one action, unlock, and the door's own state (open,
	// closed or unknown; never locked). A source may use it for nothing
	// else, since the policy treats every one as a lock.
	DomainButton = "button"
)

// Capabilities, as listed in the wire contract.
const (
	CapOnOff      = "on_off"
	CapBrightness = "brightness"
	CapColorTemp  = "color_temp"
	CapPercentage = "percentage"
	CapPosition   = "position"
	CapStop       = "stop"
	CapLock       = "lock"
	// CapUnlock is unlock alone: a door that locks itself again.
	CapUnlock            = "unlock"
	CapTargetTemperature = "target_temperature"
	CapHVACMode          = "hvac_mode"
	CapArm               = "arm"
	// CapRun is the run action: a scene's or script's one control, and an
	// automation's beside CapOnOff.
	CapRun = "run"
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
	maxIdentityLen     = 128
	maxListItems       = 8
	maxListItemRunes   = 24
)

// Entity is the normalized view of one controllable thing or sensor. Its
// JSON form is exactly one entry of the contract's entity_state message.
type Entity struct {
	ID     string
	Domain string
	Name   string
	// Area is the cleaned name of the room the source puts the entity in
	// ("" when unknown); it is sent as the entry's optional "area" (home
	// contract v1.3). Device is informational for the gateway and the
	// agent and is never marshaled.
	Area string
	// AreaID is the source's stable identifier of that room (Home
	// Assistant's area_id), "" when the source has none. It is never
	// sent to clients; household members' area grants match it, never
	// the display name (which anyone with access to the source can
	// rename). Only ValidAreaID values are kept.
	AreaID string
	// DeviceClass is the source's device class ("garage", "door",
	// "moisture"...), lower case, "" when unknown. Never sent to clients
	// (a class a client needs is in Attributes); IsSecurity reads it.
	// When a source sets only the "device_class" attribute, sanitize
	// copies it from there.
	DeviceClass string
	// OnSecurityDevice says the source knows the entity belongs to a
	// device that also has a lock or alarm panel entity (a lock's battery
	// sensor, an alarm panel's keypad button). Never sent; IsSecurity
	// reads it.
	OnSecurityDevice bool
	Device           string
	// PartOf is the entity this one's state already belongs to (a door's
	// position sensor: the door), "" for most. Never sent; a picker leaves
	// such an entity out.
	PartOf string
	State  string
	// Attributes hold strings, bools, float64 numbers and short string
	// lists ([]string, e.g. hvac_modes) only (see sanitize).
	Attributes   map[string]any
	Capabilities []string
	Available    bool
	// Controllable is set by a source to say it has a command path for the
	// entity; the registry then ANDs it with the policy (see Policy).
	Controllable bool
	// Tier is always computed by the registry from the policy.
	Tier      Tier
	UpdatedAt time.Time

	// Identity names the physical thing behind the id, as the source sees
	// it; it is never sent to clients. Every source sets it, and it changes
	// when the id comes to mean a different device (a zigbee2mqtt rename
	// swap). Confirmation tokens are bound to it and a source refuses to
	// execute when it no longer matches. zigbee2mqtt uses "zigbee:<ieee
	// address>", so a later Home Assistant source can join its entity to
	// the zigbee2mqtt one by producing the same identity.
	Identity string

	// History is the recent numeric readings of the state, oldest first,
	// sent as the entry's optional "history" (home contract v1.3/v1.4).
	// Only the gateway's pusher sets it, on the copies it puts in a
	// snapshot frame for a spark bound to the state (History type). The
	// registry never holds it: sanitize drops it, so a source cannot set
	// it and a delta never carries it.
	History []float64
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
	// ActionRun activates a scene, starts a script or triggers an
	// automation. It takes no value.
	ActionRun = "run"
)

type entityJSON struct {
	ID           string         `json:"id"`
	Domain       string         `json:"domain"`
	Name         string         `json:"name"`
	Area         string         `json:"area,omitempty"`
	State        string         `json:"state"`
	Attributes   map[string]any `json:"attributes,omitempty"`
	Capabilities []string       `json:"capabilities,omitempty"`
	Available    bool           `json:"available"`
	Controllable bool           `json:"controllable"`
	Tier         Tier           `json:"tier"`
	TS           string         `json:"ts,omitempty"`
	History      []float64      `json:"history,omitempty"`
}

// MarshalJSON writes the contract's entity_state entry. Map keys are sorted
// by encoding/json and capabilities are kept sorted, so output is stable.
func (e Entity) MarshalJSON() ([]byte, error) {
	j := entityJSON{
		ID: e.ID, Domain: e.Domain, Name: e.Name, Area: e.Area, State: e.State,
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
	if len(e.History) > 0 {
		j.History = e.History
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
			if l, ok := v.([]string); ok {
				v = append([]string(nil), l...)
			}
			a[k] = v
		}
		e.Attributes = a
	}
	if e.Capabilities != nil {
		e.Capabilities = append([]string(nil), e.Capabilities...)
	}
	if e.History != nil {
		e.History = append([]float64(nil), e.History...)
	}
	return e
}

// sameView reports whether two entities would look the same to a client.
// UpdatedAt is deliberately not compared.
func sameView(a, b Entity) bool {
	if a.ID != b.ID || a.Domain != b.Domain || a.Name != b.Name || a.Area != b.Area || a.AreaID != b.AreaID ||
		a.DeviceClass != b.DeviceClass || a.OnSecurityDevice != b.OnSecurityDevice ||
		a.Device != b.Device || a.Identity != b.Identity || a.State != b.State || a.Available != b.Available ||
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
		if !ok || !attrEqual(av, bv) {
			return false
		}
	}
	return true
}

// attrEqual compares two sanitized attribute values. Lists are compared
// element-wise; comparing them with == would panic.
func attrEqual(a, b any) bool {
	al, aList := a.([]string)
	bl, bList := b.([]string)
	if aList || bList {
		if !aList || !bList || len(al) != len(bl) {
			return false
		}
		for i := range al {
			if al[i] != bl[i] {
				return false
			}
		}
		return true
	}
	return a == b
}

// ValidAreaID reports whether s can be a stable area identifier: 1 to 64
// ASCII letters, digits, '_' and '-' (Home Assistant's area ids are
// slugs). Nothing is folded: ids are compared exactly.
func ValidAreaID(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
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
	e.History = nil // the pusher's alone (see Entity.History)
	e.Name = cleanText(e.Name, maxNameRunes)
	e.Area = cleanText(e.Area, maxNameRunes)
	if !ValidAreaID(e.AreaID) {
		e.AreaID = ""
	}
	if e.DeviceClass == "" {
		e.DeviceClass, _ = e.Attributes["device_class"].(string)
	}
	e.DeviceClass = cleanDeviceClass(e.DeviceClass)
	e.Device = cleanText(e.Device, maxNameRunes)
	if len(e.Identity) > maxIdentityLen {
		e.Identity = e.Identity[:maxIdentityLen]
	}
	e.State = cleanText(e.State, maxStateRunes)
	if e.State == "" {
		e.State = StateUnknown
	}
	e.Attributes = cleanAttributes(e.Attributes)
	e.Capabilities = cleanCapabilities(e.Capabilities)
	return e, true
}

// cleanText makes untrusted text safe to show and to put in a prompt: it
// drops invalid UTF-8 and every control (Cc) and format (Cf: zero-width
// characters, bidi overrides and isolates) character, turns line (Zl) and
// paragraph (Zp) separators into spaces like any other whitespace (so
// "Movie\u2028night" reads "Movie night", never as two lines), collapses
// whitespace runs to one space, trims, and clips to max runes.
func cleanText(s string, max int) string {
	if s == "" {
		return s
	}
	var b strings.Builder
	n := 0
	space := false
	for _, r := range strings.ToValidUTF8(s, "") {
		if r == utf8.RuneError || unicode.In(r, unicode.Cc, unicode.Cf) {
			continue
		}
		if unicode.IsSpace(r) || unicode.In(r, unicode.Zl, unicode.Zp) {
			space = n > 0
			continue
		}
		if space {
			if n+1 >= max {
				break
			}
			b.WriteByte(' ')
			n++
			space = false
		}
		if n >= max {
			break
		}
		b.WriteRune(r)
		n++
	}
	return b.String()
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

// cleanScalar keeps strings, bools, finite numbers (as float64) and short
// string lists, and drops everything else, including nested maps.
func cleanScalar(v any) (any, bool) {
	switch x := v.(type) {
	case []string:
		return cleanList(x)
	case []any:
		l := make([]string, 0, len(x))
		for _, it := range x {
			s, ok := it.(string)
			if !ok {
				return nil, false
			}
			l = append(l, s)
		}
		return cleanList(l)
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

// cleanList keeps at most maxListItems non-empty cleaned strings.
func cleanList(in []string) (any, bool) {
	out := make([]string, 0, min(len(in), maxListItems))
	for _, s := range in {
		if len(out) == maxListItems {
			break
		}
		if c := cleanText(s, maxListItemRunes); c != "" {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return nil, false
	}
	return out, true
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
	CapHVACMode: true, CapArm: true, CapRun: true, CapUnlock: true,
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
