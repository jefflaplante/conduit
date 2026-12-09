package entities

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Topic mappings turn plain MQTT topics into read-only sensors, for devices
// that do not go through zigbee2mqtt.

const (
	maxMappingPayload = 16 << 10
	maxMappings       = 500
	maxPathSegments   = 8
	// sweepInterval is how often Run checks stale_after.
	sweepInterval = 15 * time.Second
)

// MappingConfig is one configured topic mapping.
type MappingConfig struct {
	ID          string         `json:"id"` // sensor.* or binary_sensor.*
	Name        string         `json:"name,omitempty"`
	Area        string         `json:"area,omitempty"` // room shown beside the name; cleaned like names
	Topic       string         `json:"topic"`          // exact topic, no wildcards
	Path        string         `json:"path,omitempty"` // dot path into a JSON payload; empty = whole payload
	Unit        string         `json:"unit,omitempty"`
	DeviceClass string         `json:"device_class,omitempty"`
	Binary      *BinaryMapping `json:"binary,omitempty"` // required for binary_sensor, refused for sensor
	StaleAfter  Duration       `json:"stale_after,omitempty"`
}

// BinaryMapping says which payload values mean on and off. Compared with
// the value rendered as text ("true", "1", "open").
type BinaryMapping struct {
	On  string `json:"on"`
	Off string `json:"off"`
}

// Duration is a time.Duration written as a Go duration string ("10m").
type Duration time.Duration

// MarshalJSON writes the duration as a string.
func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}

// UnmarshalJSON reads a duration string.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("duration must be a string like \"10m\"")
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// Mappings is the topic-mapping source.
type Mappings struct {
	name    string
	reg     *Registry
	now     func() time.Time
	byTopic map[string][]*mapping

	mu sync.Mutex // serializes updates, including the registry Apply
}

type mapping struct {
	cfg  MappingConfig
	path []string
	// guarded by Mappings.mu
	state    string
	last     time.Time
	received bool
}

// NewMappings validates cfgs, registers the source with reg under name
// (default "mqtt_mappings") and adds every mapped entity as unavailable
// until its first message.
func NewMappings(name string, cfgs []MappingConfig, reg *Registry, priority int, now func() time.Time) (*Mappings, error) {
	if name == "" {
		name = "mqtt_mappings"
	}
	if now == nil {
		now = time.Now
	}
	byTopic, err := buildMappings(cfgs)
	if err != nil {
		return nil, err
	}
	m := &Mappings{name: name, reg: reg, now: now, byTopic: byTopic}
	if err := reg.Register(m, priority); err != nil {
		return nil, err
	}
	var all []Entity
	for _, list := range m.byTopic {
		for _, mp := range list {
			all = append(all, m.entity(mp))
		}
	}
	if err := reg.Apply(name, all, nil); err != nil {
		return nil, err
	}
	return m, nil
}

// ValidateMappings checks mapping configs the way NewMappings does, without
// a registry, so a bad config can be refused when it is loaded.
func ValidateMappings(cfgs []MappingConfig) error {
	_, err := buildMappings(cfgs)
	return err
}

func buildMappings(cfgs []MappingConfig) (map[string][]*mapping, error) {
	if len(cfgs) > maxMappings {
		return nil, fmt.Errorf("entities: %d topic mappings exceed the limit of %d", len(cfgs), maxMappings)
	}
	byTopic := map[string][]*mapping{}
	ids := map[string]bool{}
	for i, c := range cfgs {
		mp, err := validateMapping(c)
		if err != nil {
			return nil, fmt.Errorf("entities: mapping %d: %w", i, err)
		}
		if ids[c.ID] {
			return nil, fmt.Errorf("entities: mapping %d: duplicate id %q", i, c.ID)
		}
		ids[c.ID] = true
		byTopic[c.Topic] = append(byTopic[c.Topic], mp)
	}
	return byTopic, nil
}

func validateMapping(c MappingConfig) (*mapping, error) {
	if !ValidID(c.ID) {
		return nil, fmt.Errorf("id %q is not a valid entity id", c.ID)
	}
	switch DomainOf(c.ID) {
	case DomainSensor:
		if c.Binary != nil {
			return nil, fmt.Errorf("%s: binary is only for binary_sensor ids", c.ID)
		}
	case DomainBinarySensor:
		if c.Binary == nil || c.Binary.On == "" || c.Binary.Off == "" || c.Binary.On == c.Binary.Off {
			return nil, fmt.Errorf("%s: binary_sensor needs distinct binary.on and binary.off", c.ID)
		}
	default:
		return nil, fmt.Errorf("%s: mappings are read-only; the domain must be sensor or binary_sensor", c.ID)
	}
	if c.Topic == "" || strings.ContainsAny(c.Topic, "+#\x00") || len(c.Topic) > 256 {
		return nil, fmt.Errorf("%s: topic must be an exact topic of at most 256 bytes without wildcards", c.ID)
	}
	if c.StaleAfter < 0 {
		return nil, fmt.Errorf("%s: stale_after must not be negative", c.ID)
	}
	mp := &mapping{cfg: c, state: StateUnknown}
	if c.Path != "" {
		mp.path = strings.Split(c.Path, ".")
		if len(mp.path) > maxPathSegments {
			return nil, fmt.Errorf("%s: path has more than %d segments", c.ID, maxPathSegments)
		}
		for _, seg := range mp.path {
			if !validSegment(seg) {
				return nil, fmt.Errorf("%s: path segment %q must be letters, digits, '_' or '-'", c.ID, seg)
			}
		}
	}
	return mp, nil
}

func validSegment(s string) bool {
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

// Name implements Source.
func (m *Mappings) Name() string { return m.name }

// Execute implements Source. Mappings are read-only.
func (m *Mappings) Execute(context.Context, Entity, Command) error {
	return errf(CodeNotControllable, "topic-mapped sensors are read-only")
}

// Topics lists the topics to subscribe to.
func (m *Mappings) Topics() []string {
	out := make([]string, 0, len(m.byTopic))
	for t := range m.byTopic {
		out = append(out, t)
	}
	return out
}

// HandleMessage updates every mapping on topic. Unknown topics are
// ignored. A payload the path does not resolve in leaves that mapping's
// state unchanged and is reported in the error.
func (m *Mappings) HandleMessage(topic string, payload []byte, retained bool) error {
	list := m.byTopic[topic]
	if len(list) == 0 {
		return nil
	}
	if len(payload) > maxMappingPayload {
		return fmt.Errorf("mapping: %d-byte payload on %s exceeds %d bytes", len(payload), clipForError(topic), maxMappingPayload)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	var up []Entity
	var failed []string
	for _, mp := range list {
		s, ok := extract(payload, mp.path)
		if !ok {
			failed = append(failed, mp.cfg.ID)
			continue
		}
		if b := mp.cfg.Binary; b != nil {
			switch s {
			case b.On:
				s = "on"
			case b.Off:
				s = "off"
			default:
				failed = append(failed, mp.cfg.ID)
				continue
			}
		}
		mp.state, mp.last, mp.received = s, now, true
		up = append(up, m.entity(mp))
	}
	var err error
	if len(up) > 0 {
		err = m.reg.Apply(m.name, up, nil)
	}
	if err == nil && len(failed) > 0 {
		err = fmt.Errorf("mapping: payload on %s has no usable value for %s", clipForError(topic), strings.Join(failed, ", "))
	}
	return err
}

// Sweep marks mappings whose last message is older than their stale_after
// unavailable. Run calls it periodically; it is exported for tests and
// for callers that drive their own clock.
func (m *Mappings) Sweep(now time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var up []Entity
	for _, list := range m.byTopic {
		for _, mp := range list {
			up = append(up, m.entityAt(mp, now))
		}
	}
	return m.reg.Apply(m.name, up, nil)
}

// Run sweeps every 15 s until ctx ends.
func (m *Mappings) Run(ctx context.Context) {
	t := time.NewTicker(sweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			_ = m.Sweep(m.now()) // only fails for an unregistered source, which NewMappings rules out
		}
	}
}

func (m *Mappings) entity(mp *mapping) Entity { return m.entityAt(mp, m.now()) }

func (m *Mappings) entityAt(mp *mapping, now time.Time) Entity {
	attrs := map[string]any{}
	if mp.cfg.Unit != "" {
		attrs["unit"] = mp.cfg.Unit
	}
	if mp.cfg.DeviceClass != "" {
		attrs["device_class"] = mp.cfg.DeviceClass
	}
	avail := mp.received
	if st := time.Duration(mp.cfg.StaleAfter); avail && st > 0 && now.Sub(mp.last) > st {
		avail = false
	}
	return Entity{ID: mp.cfg.ID, Name: mp.cfg.Name, Area: mp.cfg.Area, State: mp.state, Attributes: attrs, Available: avail,
		Identity: "mqtt:" + mp.cfg.Topic + "#" + mp.cfg.Path}
}

// extract renders the value at path as a short string. An empty path takes
// the whole payload: a JSON scalar, or else the trimmed text.
func extract(payload []byte, path []string) (string, bool) {
	var v any
	if err := json.Unmarshal(payload, &v); err != nil {
		if len(path) > 0 {
			return "", false
		}
		s := cleanText(string(payload), maxStateRunes)
		return s, s != ""
	}
	for _, seg := range path {
		switch x := v.(type) {
		case map[string]any:
			next, ok := x[seg]
			if !ok {
				return "", false
			}
			v = next
		case []any:
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(x) {
				return "", false
			}
			v = x[i]
		default:
			return "", false
		}
	}
	switch x := v.(type) {
	case string:
		s := cleanText(x, maxStateRunes)
		return s, s != ""
	case bool:
		return strconv.FormatBool(x), true
	case float64:
		if math.Abs(x) > maxSensorMagnitude {
			return "", false
		}
		return shortNumber(x), true
	}
	return "", false
}
