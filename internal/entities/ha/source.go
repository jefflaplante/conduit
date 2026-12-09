package ha

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"conduit/internal/entities"
)

// Bounds on what the transport may hand in. Larger inputs are cut
// deterministically (by id) and counted in Stats.
const (
	// trackFactor * max_entities states (and registry entries) are kept,
	// so entities beyond the cap can take a freed place without a resync.
	trackFactor    = 4
	maxDevices     = 20000
	maxAreas       = 2000
	maxIdentifiers = 16
	maxIdentityLen = 128
	identityPrefix = "ha:"
	hashedIdentity = "ha:sha256:"
	// zigbeeIdentPfx starts the identifier HA gives a device it
	// discovered from zigbee2mqtt (also the bridge's own device, whose
	// "zigbee2mqtt_bridge_<ieee>" is not an IEEE address and is not
	// listed by ZigbeeIEEE).
	zigbeeIdentPfx = "zigbee2mqtt_"
)

// Source is the Home Assistant entity source. The transport feeds it
// registries and states; it keeps a normalized view of each entity,
// decides which entities are taken, writes them to the registry, and turns
// commands into service calls through the Caller. All methods are safe for
// concurrent use.
type Source struct {
	cfg     Config
	name    string
	max     int
	track   int
	domains map[string]int // domain -> rank in the take order
	reg     *entities.Registry
	caller  Caller

	// mu serializes every update, including the registry Apply it ends
	// with, so updates reach the registry in arrival order.
	mu        sync.Mutex
	entries   map[string]RegistryEntry
	devices   map[string]deviceInfo
	areas     map[string]string // id -> cleaned name
	views     map[string]*view  // by entity id, in the configured domains only
	unit      string
	ieee      []string
	stats     Stats
	ignored   int // states outside the configured domains, last dump
	untracked int // states dropped beyond the tracking bound since the last dump

	// tmu guards what Execute and the health getters read; writers hold mu
	// as well.
	tmu   sync.RWMutex
	taken map[string]target
	live  bool

	connected atomic.Bool
	lastEvent atomic.Int64 // unix nanoseconds of the last state handed in
	now       func() time.Time
}

type deviceInfo struct {
	name, area string
	zigbee     bool
}

// target is what Execute reads for one taken entity.
type target struct {
	identity  string
	domain    string
	available bool
	spec      spec
	caps      []string // shared with the view; never written
}

// Stats counts what the last selection did. Counts only; no ids.
type Stats struct {
	Taken int `json:"taken"`
	// OverLimit eligible entities were not taken because max_entities was
	// reached.
	OverLimit int `json:"over_limit"`
	Disabled  int `json:"disabled"`
	Hidden    int `json:"hidden"`
	// Category: entity_category config, or diagnostic without
	// include_diagnostic.
	Category  int `json:"category"`
	Excluded  int `json:"excluded"`
	InvalidID int `json:"invalid_id"`
	// Zigbee entities were left to the zigbee2mqtt source.
	Zigbee int `json:"zigbee"`
	// NoState: in the entity registry, eligible, but HA reported no state.
	NoState int `json:"no_state"`
	// OtherDomain: states in the last full dump outside the configured
	// domains.
	OtherDomain int `json:"other_domain"`
	// Untracked: states dropped because more than 4 x max_entities were
	// tracked.
	Untracked int `json:"untracked"`
}

// New creates the source and registers it with reg under cfg.Name
// (default "home_assistant") and cfg.Priority. caller may be nil: every
// entity is then read-only. cfg must pass Validate; Enabled is not
// checked (the wiring decides whether to construct the source).
func New(cfg Config, reg *entities.Registry, caller Caller) (*Source, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if reg == nil {
		return nil, errors.New("home_assistant: nil registry")
	}
	domains := map[string]int{}
	for rank, d := range Domains {
		if len(cfg.Domains) == 0 || contains(cfg.Domains, d) {
			domains[d] = rank
		}
	}
	s := &Source{
		cfg: cfg, name: cfg.name(), max: cfg.maxEntities(), domains: domains, reg: reg, caller: caller,
		entries: map[string]RegistryEntry{}, devices: map[string]deviceInfo{}, areas: map[string]string{},
		views: map[string]*view{}, taken: map[string]target{}, now: time.Now,
	}
	s.track = trackFactor * s.max
	if err := reg.Register(s, cfg.Priority); err != nil {
		return nil, err
	}
	return s, nil
}

// Name implements entities.Source.
func (s *Source) Name() string { return s.name }

// SetRegistries replaces the entity, device and area registries and
// re-selects. Call it after the initial sync and whenever HA reports a
// registry change. The error is for a log line.
func (s *Source) SetRegistries(entries []RegistryEntry, devices []Device, areas []Area) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = map[string]RegistryEntry{}
	for _, e := range s.sortedEntries(entries) {
		if _, ok := s.domains[entities.DomainOf(e.EntityID)]; !ok {
			continue
		}
		if len(s.entries) == s.track {
			break
		}
		s.entries[e.EntityID] = e
	}
	s.areas = map[string]string{}
	for _, a := range areas {
		if len(s.areas) == maxAreas {
			break
		}
		if a.ID != "" {
			s.areas[a.ID] = entities.CleanName(a.Name)
		}
	}
	s.devices = map[string]deviceInfo{}
	seen := map[string]bool{}
	s.ieee = s.ieee[:0:0]
	for _, d := range devices {
		if len(s.devices) == maxDevices {
			break
		}
		if d.ID == "" {
			continue
		}
		info := deviceInfo{name: entities.CleanName(d.Name), area: d.AreaID}
		for i, id := range d.Identifiers {
			if i == maxIdentifiers {
				break
			}
			if id[0] != "mqtt" || len(id[1]) < len(zigbeeIdentPfx) || id[1][:len(zigbeeIdentPfx)] != zigbeeIdentPfx {
				continue
			}
			info.zigbee = true
			if addr := id[1][len(zigbeeIdentPfx):]; validIEEE(addr) && !seen[addr] {
				seen[addr] = true
				s.ieee = append(s.ieee, addr)
			}
		}
		s.devices[d.ID] = info
	}
	sortStrings(s.ieee)
	return s.selectAll()
}

// SetStates replaces every state with a full dump (get_states, or the
// REST fallback's GET /api/states): entities not in it are removed. It
// also marks the source live again after SetConnected(false).
func (s *Source) SetStates(all []StateEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.views
	s.views = make(map[string]*view, min(len(all), s.track))
	s.ignored, s.untracked = 0, 0
	for _, ev := range s.sortedStates(all) {
		domain := entities.DomainOf(ev.EntityID)
		if _, ok := s.domains[domain]; !ok {
			s.ignored++
			continue
		}
		if ev.Removed {
			continue
		}
		if len(s.views) == s.track {
			s.untracked++
			continue
		}
		v := normalize(domain, ev, old[ev.EntityID])
		s.views[ev.EntityID] = &v
	}
	s.noteEvent()
	s.tmu.Lock()
	s.live = true
	s.tmu.Unlock()
	return s.selectAll()
}

// HandleState applies one state_changed event. An update of an entity
// already taken touches only that entity; a new or removed entity
// re-selects, so a freed place is filled deterministically.
func (s *Source) HandleState(ev StateEvent) error {
	domain := entities.DomainOf(ev.EntityID)
	if _, ok := s.domains[domain]; !ok {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.noteEvent()
	prev, known := s.views[ev.EntityID]
	if ev.Removed {
		if !known {
			return nil
		}
		delete(s.views, ev.EntityID)
		return s.selectAll()
	}
	if !known && len(s.views) >= s.track {
		s.untracked++
		s.stats.Untracked = s.untracked
		return nil
	}
	v := normalize(domain, ev, prev)
	s.views[ev.EntityID] = &v
	if !known {
		return s.selectAll()
	}
	s.tmu.RLock()
	t, taken := s.taken[ev.EntityID]
	s.tmu.RUnlock()
	if !taken {
		return nil
	}
	e := s.entity(ev.EntityID, t.identity)
	s.tmu.Lock()
	t.available, t.spec, t.caps = v.ok, v.spec, v.caps
	s.taken[ev.EntityID] = t
	s.tmu.Unlock()
	return s.reg.Apply(s.name, []entities.Entity{e}, nil)
}

// SetConnected records whether the transport has a live data path.
// false marks every entity of this source unavailable, keeping its last
// values; true alone does not make them available again: the next
// SetStates does.
func (s *Source) SetConnected(up bool) error {
	s.connected.Store(up)
	if up {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tmu.Lock()
	was := s.live
	s.live = false
	s.tmu.Unlock()
	if !was {
		return nil
	}
	return s.publishAll()
}

// SetUnitSystem sets the temperature unit climate entities report ("°C"
// or "°F", from HA's get_config).
func (s *Source) SetUnitSystem(unit string) error {
	if unit != "°C" && unit != "°F" {
		return fmt.Errorf("home_assistant: unknown temperature unit %q", clip(unit))
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.unit == unit {
		return nil
	}
	s.unit = unit
	return s.publishAll()
}

// Stats returns the counts of the last selection.
func (s *Source) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}

// ZigbeeIEEE returns the IEEE addresses of the zigbee2mqtt devices Home
// Assistant knows, sorted (for health checks: a device zigbee2mqtt lists
// but HA does not, or the reverse).
func (s *Source) ZigbeeIEEE() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ieee...)
}

// Connected reports the last SetConnected value.
func (s *Source) Connected() bool { return s.connected.Load() }

// Live reports whether entities can be available: a full state dump has
// arrived since the last SetConnected(false).
func (s *Source) Live() bool {
	s.tmu.RLock()
	defer s.tmu.RUnlock()
	return s.live
}

// LastEvent is when the transport last handed in a state (zero: never).
func (s *Source) LastEvent() time.Time {
	n := s.lastEvent.Load()
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n)
}

func (s *Source) noteEvent() { s.lastEvent.Store(s.now().UnixNano()) }

// identity is "ha:" + the registry unique id (stable across renames), else
// "ha:" + the entity id. One that would exceed the registry's identity
// bound is replaced by a hash of the unique id, so truncation can never
// make two devices share an identity.
func identity(entityID string, e RegistryEntry, hasEntry bool) string {
	key := entityID
	if hasEntry && e.UniqueID != "" {
		key = e.UniqueID
	}
	if id := identityPrefix + key; len(id) <= maxIdentityLen {
		return id
	}
	sum := sha256.Sum256([]byte(key))
	return hashedIdentity + hex.EncodeToString(sum[:])
}

func validIEEE(s string) bool {
	if len(s) != 18 || s[0] != '0' || s[1] != 'x' {
		return false
	}
	for i := 2; i < len(s); i++ {
		if c := s[i]; !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

var _ entities.Source = (*Source)(nil)
