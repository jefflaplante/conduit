package ha

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"conduit/internal/entities"
)

// Bounds on what the transport may hand in.
const (
	// trackFactor * max_entities states are kept, so entities beyond the
	// cap can take a freed place without a resync. Only states are cut.
	trackFactor = 4
	// maxEntries bounds the entity registry. It is never cut by
	// max_entities (a cut entry would lose its filters); beyond it the
	// registry counts as incomplete and entities without an entry are not
	// taken.
	maxEntries     = 100000
	maxDevices     = 50000
	maxAreas       = 5000
	maxIdentifiers = 16
	maxPending     = 10000 // pending registry marks before all are marked
	maxIdentityLen = 128
	identityPrefix = "ha:"
	hashedIdentity = "ha:sha256:"
	// zigbeeIdentPfx starts the identifier HA gives a device it
	// discovered from zigbee2mqtt (also the bridge's own device, whose
	// "zigbee2mqtt_bridge_<ieee>" is not an IEEE address and is not
	// listed by ZigbeeIEEE).
	zigbeeIdentPfx = "zigbee2mqtt_"
)

// Registries is one fetch of HA's three registries.
type Registries struct {
	Entries []RegistryEntry
	Devices []Device
	Areas   []Area
	// EntriesIncomplete and DevicesIncomplete say the transport dropped
	// elements it could not read. The source then fails closed: an entity
	// without a registry entry, or whose device is missing, is not taken
	// (its filters and Zigbee check cannot be applied).
	EntriesIncomplete bool
	DevicesIncomplete bool
	// Generation is RegistryGeneration() read before the registries were
	// fetched. Registry changes reported later (RegistryChanged) stay
	// pending after this set is applied, because the fetch may predate
	// them.
	Generation uint64
}

// Source is the Home Assistant entity source. The transport feeds it
// registries and states; it keeps a normalized view of each entity,
// decides which entities are taken, writes them to the registry, and turns
// commands into service calls through the Caller. All methods are safe for
// concurrent use.
type Source struct {
	cfg     Config // Token cleared: the source never uses it
	name    string
	max     int
	track   int
	domains map[string]int // domain -> rank in the take order
	reg     *entities.Registry
	caller  Caller

	// mu serializes every update, including the registry Apply it ends
	// with, so updates reach the registry in arrival order.
	mu      sync.Mutex
	entries map[string]RegistryEntry
	// securityDevices are the devices that have a lock or alarm panel
	// entity in the entity registry (any entry, taken or not), so their
	// other parts (a battery sensor, a keypad button) count as security
	// devices (entities.Entity.OnSecurityDevice).
	securityDevices   map[string]bool
	doorSensor        map[string]string // door button -> its position sensor (doors.go)
	sensorDoor        map[string]string // and back
	entriesIncomplete bool
	devicesIncomplete bool
	devices           map[string]deviceInfo
	areas             map[string]string // id -> cleaned name
	views             map[string]*view  // by entity id, in the configured domains only
	unit              string
	ieee              []string
	overLimit         int    // eligible entities not taken (cap reached)
	reselections      int    // full re-selections so far (tests assert on it)
	last              string // the taken id last in take order; "" = recompute
	ignored           int    // states outside the configured domains, last dump
	untracked         int    // states dropped beyond the tracking bound since the last dump
	regGen            uint64

	// tmu guards what Execute and the health getters read; writers hold mu
	// as well.
	tmu          sync.RWMutex
	taken        map[string]target
	live         bool
	wsUp         bool            // SetConnected(true): commands possible
	pending      map[string]mark // entity id -> its registry change
	pendingAll   uint64          // generation of an all-entities mark; 0 = none
	pendingAllAt time.Time

	relMu       sync.Mutex
	relations   map[string]AutomationRefs // by automation entity id (relations.go)
	onRelations func()

	connected atomic.Bool
	lastEvent atomic.Int64 // unix nanoseconds of the last state handed in
	now       func() time.Time
}

// mark is one pending registry change of an entity.
type mark struct {
	gen uint64
	at  time.Time
}

// StalePending is how long a registry mark may wait for a refresh before
// Stats reports it as stale (a refresh not landing).
const StalePending = 30 * time.Second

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

// Stats counts what the selection does, computed when asked. Counts only.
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
	// Unresolved: no registry entry (or no device) while the registry is
	// incomplete or a registry change is pending: not taken (fail closed).
	Unresolved int `json:"unresolved"`
	// NoState: in the entity registry, eligible, but HA reported no state.
	NoState int `json:"no_state"`
	// OtherKind: buttons that are no UniFi Access door, and that system's
	// switches for every door at once.
	OtherKind int `json:"other_kind"`
	// OtherDomain: states in the last full dump outside the configured
	// domains.
	OtherDomain int `json:"other_domain"`
	// Untracked: states dropped because more than 4 x max_entities were
	// tracked.
	Untracked int `json:"untracked"`
	// PendingRegistry: entities waiting for a registry refresh (all
	// entities when PendingAll).
	PendingRegistry int  `json:"pending_registry"`
	PendingAll      bool `json:"pending_all"`
	// PendingSince is when the oldest pending mark was made (zero: none);
	// PendingStale is true when that is longer than StalePending ago.
	PendingSince time.Time `json:"pending_since,omitzero"`
	PendingStale bool      `json:"pending_stale"`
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
	cfg.Token = ""
	domains := map[string]int{}
	for rank, d := range Domains {
		if len(cfg.Domains) == 0 || contains(cfg.Domains, d) {
			domains[d] = rank
		}
	}
	s := &Source{
		cfg: cfg, name: cfg.name(), max: cfg.maxEntities(), domains: domains, reg: reg, caller: caller,
		entries: map[string]RegistryEntry{}, devices: map[string]deviceInfo{}, areas: map[string]string{},
		views: map[string]*view{}, taken: map[string]target{}, pending: map[string]mark{}, now: time.Now,
	}
	s.track = trackFactor * s.max
	if err := reg.Register(s, cfg.Priority); err != nil {
		return nil, err
	}
	return s, nil
}

// Name implements entities.Source.
func (s *Source) Name() string { return s.name }

// RegistryGeneration counts RegistryChanged calls. A transport reads it
// before fetching the registries and passes it in Registries.Generation.
func (s *Source) RegistryGeneration() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.regGen
}

// RegistryChanged is called as soon as HA reports an entity registry
// change, before the registries are fetched again. The named entity ids
// (the event's entity_id and old_entity_id), or every entity when none are
// named, become not controllable and Execute refuses them with
// unavailable until a SetRegistries fetched after this call is applied:
// an entity id that now names another device must never be commanded
// under the old identity. It may be called from a goroutine other than
// the one delivering states.
func (s *Source) RegistryChanged(entityIDs ...string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(entityIDs) == 0 {
		return s.markAll()
	}
	return s.markIDs(entityIDs)
}

// DeviceChanged is called as soon as HA reports a device registry change
// for deviceID: that device's entities wait for the refresh (a device
// change can alter the Zigbee classification). An area change needs no
// call: it cannot change which device an entity id names.
func (s *Source) DeviceChanged(deviceID string) error {
	if deviceID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for id, e := range s.entries {
		if e.DeviceID == deviceID {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return s.markIDs(ids)
}

// markIDs marks ids pending. Caller holds s.mu.
func (s *Source) markIDs(ids []string) error {
	s.regGen++
	now := s.now()
	s.tmu.Lock()
	if len(s.pending)+len(ids) > maxPending {
		s.tmu.Unlock()
		return s.markAll()
	}
	var marked []string
	for _, id := range ids {
		if id != "" {
			m := mark{gen: s.regGen, at: now}
			if old, already := s.pending[id]; already {
				m.at = old.at // keep the age of the oldest change
			}
			s.pending[id] = m
			marked = append(marked, id)
		}
	}
	s.tmu.Unlock()
	return s.publish(marked)
}

// markAll marks every entity pending. Caller holds s.mu.
func (s *Source) markAll() error {
	s.regGen++
	s.tmu.Lock()
	if s.pendingAll == 0 {
		s.pendingAllAt = s.now()
	}
	s.pendingAll = s.regGen
	s.tmu.Unlock()
	return s.publishAll()
}

// oldestPendingLocked is the oldest pending mark's time (zero when none).
// Caller holds tmu.
func (s *Source) oldestPendingLocked() time.Time {
	oldest := time.Time{}
	if s.pendingAll != 0 {
		oldest = s.pendingAllAt
	}
	for _, m := range s.pending {
		if oldest.IsZero() || m.at.Before(oldest) {
			oldest = m.at
		}
	}
	return oldest
}

// PendingSince is when the oldest registry mark still waiting for a
// refresh was made (zero: none). A transport logs when it is older than
// StalePending.
func (s *Source) PendingSince() time.Time {
	s.tmu.RLock()
	defer s.tmu.RUnlock()
	return s.oldestPendingLocked()
}

// SetRegistries replaces the entity, device and area registries, clears
// the registry changes it covers (those reported before r.Generation was
// read) and re-selects. The error is for a log line.
func (s *Source) SetRegistries(r Registries) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = make(map[string]RegistryEntry, min(len(r.Entries), maxEntries))
	s.entriesIncomplete = r.EntriesIncomplete || len(r.Entries) > maxEntries
	s.securityDevices = map[string]bool{}
	for i, e := range r.Entries {
		if i == maxEntries {
			break
		}
		if d := entities.DomainOf(e.EntityID); e.DeviceID != "" && (d == entities.DomainLock || d == entities.DomainAlarm || isDoor(e)) {
			s.securityDevices[e.DeviceID] = true
		}
	}
	for _, e := range s.sortedEntries(r.Entries) {
		if len(s.entries) == maxEntries {
			break
		}
		if _, ok := s.domains[entities.DomainOf(e.EntityID)]; ok {
			s.entries[e.EntityID] = e
		}
	}
	s.joinDoors()
	s.areas = map[string]string{}
	for _, a := range r.Areas {
		if len(s.areas) == maxAreas {
			break
		}
		if a.ID != "" {
			s.areas[a.ID] = entities.CleanName(a.Name)
		}
	}
	s.devices = map[string]deviceInfo{}
	s.devicesIncomplete = r.DevicesIncomplete || len(r.Devices) > maxDevices
	seen := map[string]bool{}
	s.ieee = nil
	for _, d := range r.Devices {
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
	sort.Strings(s.ieee)
	// The marks are cleared in the same tmu critical section that
	// rebuilds the targets: Execute must never see "no mark" together
	// with a target from before this refresh (a swapped id's old
	// identity).
	return s.reselect(func() {
		for id, m := range s.pending {
			if m.gen <= r.Generation {
				delete(s.pending, id)
			}
		}
		if s.pendingAll <= r.Generation {
			s.pendingAll = 0
		}
	})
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
		if _, dup := s.views[ev.EntityID]; !dup && len(s.views) == s.track {
			s.untracked++
			continue
		}
		v := normalize(domain, ev, old[ev.EntityID])
		s.views[ev.EntityID] = &v
	}
	s.noteEvent()
	// live flips with the new targets (their availability comes from the
	// new views), in one tmu critical section.
	return s.reselect(func() { s.live = true })
}

// HandleState applies one state_changed event; see HandleStates.
func (s *Source) HandleState(ev StateEvent) error { return s.HandleStates([]StateEvent{ev}) }

// HandleStates applies a batch of state_changed events (in order). An
// update of a taken entity rebuilds only that entity; a new entity is
// taken directly while there is room; only a new entity at the cap, or the
// removal of a taken entity while others wait over the cap, re-selects,
// once per batch. One registry Apply per batch.
func (s *Source) HandleStates(evs []StateEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(evs) == 0 {
		return nil
	}
	s.noteEvent()
	touched := map[string]bool{}
	removed := map[string]bool{}
	full := false
	s.tmu.Lock()
	for _, ev := range evs {
		id := ev.EntityID
		domain := entities.DomainOf(id)
		if _, ok := s.domains[domain]; !ok {
			continue
		}
		prev, known := s.views[id]
		_, isTaken := s.taken[id]
		if door, ok := s.sensorDoor[id]; ok {
			if _, shown := s.taken[door]; shown {
				touched[door] = true // its state is this sensor's
			}
		}
		if ev.Removed {
			if !known {
				continue
			}
			delete(s.views, id)
			if isTaken {
				if s.overLimit > 0 {
					full = true
				}
				delete(s.taken, id)
				delete(touched, id)
				removed[id] = true
				if id == s.last {
					s.last = ""
				}
			}
			continue
		}
		if !known && len(s.views) >= s.track {
			s.untracked++
			continue
		}
		v := normalize(domain, ev, prev)
		s.views[id] = &v
		switch {
		case isTaken:
			t := s.taken[id]
			t.available, t.spec, t.caps = v.ok, v.spec, v.caps
			s.taken[id] = t
			touched[id] = true
		case known: // tracked, not taken: its eligibility does not depend on its state
		case s.classify(id) != reasonEligible:
		case len(s.taken) < s.max:
			s.taken[id] = s.newTarget(id)
			touched[id] = true
			delete(removed, id)
			if s.last != "" && s.less(s.last, id) {
				s.last = id
			}
		case s.less(id, s.lastTaken()):
			full = true // it would displace a taken entity
		default:
			s.overLimit++ // sorts after every taken entity: never taken at this cap
		}
	}
	s.tmu.Unlock()
	if full {
		rm := make([]string, 0, len(removed))
		for id := range removed {
			rm = append(rm, id)
		}
		return s.selectAll(rm...)
	}
	if len(touched) == 0 && len(removed) == 0 {
		return nil
	}
	ids := make([]string, 0, len(touched))
	for id := range touched {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var rm []string
	for id := range removed {
		rm = append(rm, id)
	}
	sort.Strings(rm)
	up := make([]entities.Entity, 0, len(ids))
	s.tmu.RLock()
	for _, id := range ids {
		up = append(up, s.entity(id, s.taken[id].identity))
	}
	s.tmu.RUnlock()
	return s.reg.Apply(s.name, up, rm)
}

// SetConnected records whether the transport's WebSocket session is up.
// Commands need it: only the socket delivers the registry events that
// detect an entity id moving to another device.
//
// false marks every entity unavailable (keeping its last values) and not
// controllable, and marks all entities pending, so only registries fetched
// after a reconnect make them commandable again. States the transport
// still delivers meanwhile (the REST fallback's SetStates) make them
// available but read-only. true alone does not make entities available or
// commandable: the next SetStates and SetRegistries do.
func (s *Source) SetConnected(up bool) error {
	s.connected.Store(up)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tmu.Lock()
	changed := s.wsUp != up
	s.wsUp = up
	if !up {
		s.live = false
	}
	s.tmu.Unlock()
	if !up {
		return s.markAll() // republishes everything
	}
	if !changed {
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

// Stats classifies every known entity (O(n); for status pages).
func (s *Source) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tmu.RLock()
	_, st := s.classifyAll()
	st.Taken = len(s.taken)
	st.PendingRegistry, st.PendingAll = len(s.pending), s.pendingAll != 0
	st.PendingSince = s.oldestPendingLocked()
	st.PendingStale = !st.PendingSince.IsZero() && s.now().Sub(st.PendingSince) > StalePending
	s.tmu.RUnlock()
	return st
}

// ZigbeeIEEE returns the IEEE addresses of the zigbee2mqtt devices Home
// Assistant knows, sorted (for health checks: a device zigbee2mqtt lists
// but HA does not, or the reverse).
func (s *Source) ZigbeeIEEE() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.ieee...)
}

// Connected reports the last SetConnected value (the WebSocket is up).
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

// lastTaken is the taken id that sorts last in take order. Caller holds
// s.mu and tmu.
func (s *Source) lastTaken() string {
	if s.last == "" {
		for id := range s.taken {
			if s.last == "" || s.less(s.last, id) {
				s.last = id
			}
		}
	}
	return s.last
}

// pendingLocked reports whether id waits for a registry refresh. Caller
// holds tmu.
func (s *Source) pendingLocked(id string) bool {
	_, ok := s.pending[id]
	return ok || s.pendingAll != 0
}

// identity names the HA entity behind an id. HA keys an entity by domain,
// platform and unique id, so the identity is "ha:<platform>:<unique id>",
// or "ha:sha256:<hex>" of domain, platform and unique id (NUL-separated)
// when that would exceed the registry's identity bound (truncation could
// make two devices share one). An entity without a registry entry (or
// without a unique id) has "ha:<entity id>": HA cannot rename such
// entities from its UI, and a swap of one cannot be detected.
func identity(entityID string, e RegistryEntry, hasEntry bool) string {
	if !hasEntry || e.UniqueID == "" {
		return identityPrefix + entityID
	}
	if id := identityPrefix + e.Platform + ":" + e.UniqueID; len(id) <= maxIdentityLen {
		return id
	}
	sum := sha256.Sum256([]byte(entities.DomainOf(entityID) + "\x00" + e.Platform + "\x00" + e.UniqueID))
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
