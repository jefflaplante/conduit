package entities

import (
	"encoding/json"
	"sort"
	"strings"
)

// zigbee2mqtt "exposes" access bits.
const (
	accessState = 1 // published in the device's state message
	accessSet   = 2 // settable through <base>/<name>/set
)

// Bounds on what one bridge/devices message may make us walk.
const (
	maxExposesPerDevice = 200
	maxFeatureDepth     = 3
	maxSlugLen          = 60
	maxSuffixLen        = 24
	maxBaseIDLen        = MaxIDLength - 4 // room for a collision suffix "_999"
)

// z2mDeviceJSON is one entry of <base>/bridge/devices.
type z2mDeviceJSON struct {
	IEEE         string `json:"ieee_address"`
	FriendlyName string `json:"friendly_name"`
	Type         string `json:"type"`
	Disabled     bool   `json:"disabled"`
	Definition   *struct {
		Exposes []z2mExpose `json:"exposes"`
	} `json:"definition"`
}

// z2mExpose is one expose or feature. Only the fields used are decoded;
// value_on/value_off may be strings or booleans.
type z2mExpose struct {
	Type     string      `json:"type"`
	Name     string      `json:"name"`
	Property string      `json:"property"`
	Access   int         `json:"access"`
	Endpoint string      `json:"endpoint"`
	Features []z2mExpose `json:"features"`
	ValueOn  any         `json:"value_on"`
	ValueOff any         `json:"value_off"`
	ValueMin *float64    `json:"value_min"`
	ValueMax *float64    `json:"value_max"`
	Unit     string      `json:"unit"`
	Values   []any       `json:"values"`
}

// z2mKind is what an entity derived from a device does.
type z2mKind int

const (
	kindOnOff z2mKind = iota // light, switch, fan
	kindCover
	kindLock
	kindSensor
	kindBinary
)

// z2mEntity is a derived entity and the device properties behind it.
type z2mEntity struct {
	key    string // ieee|role, stable across renames
	base   string // id before collision suffix
	id     string
	domain string
	kind   z2mKind
	name   string
	caps   []string

	settable bool
	// on/off, cover, lock
	stateProp         string
	valueOn, valueOff any
	brightProp        string
	brightMax         float64
	ctProp            string
	ctMin, ctMax      float64
	posProp           string
	lockStateProp     string
	// sensor / binary sensor
	prop        string
	unit        string
	deviceClass string
	invert      bool // contact: zigbee2mqtt true = closed, contract on = open

	battery bool // carries the device's battery as an attribute

	state string
	attrs map[string]any
}

// z2mDevice is one device and the entities derived from it.
type z2mDevice struct {
	ieee     string
	name     string
	entities []*z2mEntity
}

var specificDomains = map[string]string{
	"light": DomainLight, "switch": DomainSwitch, "fan": DomainFan, "cover": DomainCover, "lock": DomainLock,
}

var numericSensors = map[string]string{ // property -> device_class
	"temperature": "temperature", "humidity": "humidity", "power": "power",
	"energy": "energy", "illuminance": "illuminance",
}

var binarySensors = map[string]string{ // property -> device_class
	"occupancy": "occupancy", "contact": "opening", "water_leak": "moisture", "smoke": "smoke",
}

// deriveDevice turns one bridge/devices entry into entities. It returns nil
// for devices that should not be shown (coordinator, disabled, no
// definition, no ieee or name, nothing worth showing).
func deriveDevice(d z2mDeviceJSON) *z2mDevice {
	if d.Type == "Coordinator" || d.Disabled || d.Definition == nil || d.IEEE == "" ||
		d.FriendlyName == "" || len(d.FriendlyName) > 256 || len(d.IEEE) > 64 {
		return nil
	}
	dev := &z2mDevice{ieee: d.IEEE, name: d.FriendlyName}
	slug := slugify(d.FriendlyName, maxSlugLen)
	if slug == "" {
		slug = "device_" + slugify(d.IEEE, maxSlugLen)
	}
	exposes := d.Definition.Exposes
	if len(exposes) > maxExposesPerDevice {
		exposes = exposes[:maxExposesPerDevice]
	}

	var specifics []z2mExpose
	var battery bool
	var sensors []*z2mEntity
	for _, x := range exposes {
		if _, ok := specificDomains[x.Type]; ok {
			specifics = append(specifics, x)
			continue
		}
		if x.Access&accessState == 0 || x.Property == "" {
			continue
		}
		switch {
		case x.Name == "battery" && x.Type == "numeric":
			battery = true
		case x.Type == "numeric" && numericSensors[x.Name] != "":
			sensors = append(sensors, &z2mEntity{
				key: dev.ieee + "|sensor|" + x.Property, domain: DomainSensor, kind: kindSensor,
				base: idBase(DomainSensor, slug, x.Property), name: d.FriendlyName + " " + humanize(x.Property),
				prop: x.Property, unit: x.Unit, deviceClass: numericSensors[x.Name],
			})
		case x.Type == "binary" && binarySensors[x.Name] != "":
			sensors = append(sensors, &z2mEntity{
				key: dev.ieee + "|binary|" + x.Property, domain: DomainBinarySensor, kind: kindBinary,
				base: idBase(DomainBinarySensor, slug, x.Property), name: d.FriendlyName + " " + humanize(x.Property),
				prop: x.Property, deviceClass: binarySensors[x.Name], invert: x.Name == "contact",
				valueOn: defaultValue(x.ValueOn, true), valueOff: defaultValue(x.ValueOff, false),
			})
		}
	}

	var primaries []*z2mEntity
	for _, x := range specifics {
		if p := derivePrimary(dev, d.FriendlyName, slug, x, len(specifics) > 1); p != nil {
			primaries = append(primaries, p)
		}
	}
	if battery {
		if len(primaries) > 0 {
			for _, p := range primaries {
				p.battery = true
			}
		} else {
			sensors = append(sensors, &z2mEntity{
				key: dev.ieee + "|sensor|battery", domain: DomainSensor, kind: kindSensor,
				base: idBase(DomainSensor, slug, "battery"), name: d.FriendlyName + " battery",
				prop: "battery", unit: "%", deviceClass: "battery",
			})
		}
	}
	dev.entities = append(primaries, sensors...)
	for _, e := range dev.entities {
		e.state = StateUnknown
		e.attrs = map[string]any{}
		if e.kind == kindSensor && e.unit != "" {
			e.attrs["unit"] = e.unit
		}
		if e.deviceClass != "" {
			e.attrs["device_class"] = e.deviceClass
		}
	}
	if len(dev.entities) == 0 {
		return nil
	}
	return dev
}

// derivePrimary builds the light/switch/fan/cover/lock entity of one
// specific expose. multi says the device has several, so the endpoint
// becomes part of the id and name.
func derivePrimary(dev *z2mDevice, friendly, slug string, x z2mExpose, multi bool) *z2mEntity {
	domain := specificDomains[x.Type]
	e := &z2mEntity{domain: domain, name: friendly}
	switch domain {
	case DomainCover:
		e.kind = kindCover
	case DomainLock:
		e.kind = kindLock
	default:
		e.kind = kindOnOff
	}
	role := domain
	suffix := ""
	if multi && x.Endpoint != "" {
		suffix = x.Endpoint
		role += "|" + x.Endpoint
		e.name = friendly + " " + strings.ToUpper(cleanText(x.Endpoint, 8))
	}
	e.key = dev.ieee + "|" + role
	e.base = idBase(domain, slug, suffix)

	caps := map[string]bool{}
	walkFeatures(x.Features, 0, func(f z2mExpose) {
		if f.Property == "" {
			return
		}
		set := f.Access&accessSet != 0
		switch f.Name {
		case "state":
			e.stateProp = f.Property
			switch e.kind {
			case kindOnOff:
				e.valueOn, e.valueOff = defaultValue(f.ValueOn, "ON"), defaultValue(f.ValueOff, "OFF")
				if set {
					caps[CapOnOff] = true
				}
			case kindLock:
				e.valueOn, e.valueOff = defaultValue(f.ValueOn, "LOCK"), defaultValue(f.ValueOff, "UNLOCK")
				if set {
					caps[CapLock] = true
				}
			case kindCover:
				for _, v := range f.Values {
					if v == "STOP" && set {
						caps[CapStop] = true
					}
				}
			}
			e.settable = e.settable || set
		case "brightness":
			if e.kind == kindOnOff {
				e.brightProp, e.brightMax = f.Property, 254
				if f.ValueMax != nil && *f.ValueMax > 0 && *f.ValueMax <= 65535 {
					e.brightMax = *f.ValueMax
				}
				caps[CapBrightness] = set
			}
		case "color_temp":
			if e.kind == kindOnOff {
				e.ctProp, e.ctMin, e.ctMax = f.Property, 150, 500
				if f.ValueMin != nil && *f.ValueMin > 0 {
					e.ctMin = *f.ValueMin
				}
				if f.ValueMax != nil && *f.ValueMax > e.ctMin {
					e.ctMax = *f.ValueMax
				}
				caps[CapColorTemp] = set
			}
		case "position":
			if e.kind == kindCover {
				e.posProp = f.Property
				caps[CapPosition] = set
				e.settable = e.settable || set
			}
		case "lock_state":
			if e.kind == kindLock {
				e.lockStateProp = f.Property
			}
		}
	})
	if e.stateProp == "" && e.posProp == "" {
		return nil
	}
	for c, ok := range caps {
		if ok {
			e.caps = append(e.caps, c)
		}
	}
	sort.Strings(e.caps)
	return e
}

// walkFeatures visits features depth-first (composites nest), bounded.
func walkFeatures(fs []z2mExpose, depth int, fn func(z2mExpose)) {
	if depth >= maxFeatureDepth {
		return
	}
	for _, f := range fs {
		fn(f)
		walkFeatures(f.Features, depth+1, fn)
	}
}

func defaultValue(v, def any) any {
	switch v.(type) {
	case string, bool:
		return v
	}
	return def
}

// slugify lowercases s and turns every run of characters outside [a-z0-9]
// into one "_", trimmed and clipped to max bytes.
func slugify(s string, max int) string {
	var b strings.Builder
	pending := false
	for _, r := range strings.ToLower(s) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			if pending && b.Len() > 0 {
				b.WriteByte('_')
			}
			pending = false
			b.WriteRune(r)
			if b.Len() >= max {
				break
			}
			continue
		}
		pending = true
	}
	out := b.String()
	if len(out) > max {
		out = out[:max]
	}
	return strings.Trim(out, "_")
}

// idBase is domain.slug[_suffix], clipped so a collision suffix still fits.
func idBase(domain, slug, suffix string) string {
	id := domain + "." + slug
	if s := slugify(suffix, maxSuffixLen); s != "" {
		id += "_" + s
	}
	if len(id) > maxBaseIDLen {
		id = strings.TrimRight(id[:maxBaseIDLen], "_")
	}
	return id
}

func humanize(prop string) string {
	return strings.ReplaceAll(cleanText(prop, 40), "_", " ")
}

// parseDevices decodes bridge/devices one entry at a time, so one malformed
// device does not hide the others. It returns nil, false when the payload
// is not a JSON array at all.
func parseDevices(payload []byte) ([]*z2mDevice, bool) {
	var raw []json.RawMessage
	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, false
	}
	var out []*z2mDevice
	seenIEEE := map[string]bool{}
	seenName := map[string]bool{}
	for _, r := range raw {
		var d z2mDeviceJSON
		if json.Unmarshal(r, &d) != nil {
			continue
		}
		dev := deriveDevice(d)
		if dev == nil || seenIEEE[dev.ieee] || seenName[dev.name] {
			continue
		}
		seenIEEE[dev.ieee], seenName[dev.name] = true, true
		out = append(out, dev)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ieee < out[j].ieee })
	return out, true
}
