package ha

import (
	"sort"
	"strings"

	"conduit/internal/entities"
)

// Reasons an id is or is not taken.
const (
	reasonEligible = iota
	reasonInvalid
	reasonDisabled
	reasonHidden
	reasonCategory
	reasonExcluded
	reasonUnresolved
	reasonZigbee
	reasonNoState
	reasonKind
)

// classify decides, in this order: invalid id, disabled_by, hidden_by,
// entity_category config (or diagnostic unless include_diagnostic), an
// exclude pattern, a button that is no door or a switch of the access
// system (doors.go), unresolved (fail closed: no registry entry while the
// entity registry is incomplete, or while a registry change is pending
// for an id not already taken; or a device missing from an incomplete
// device registry), a zigbee2mqtt device while zigbee2mqtt is the Zigbee
// command path, no state. Caller holds s.mu.
func (s *Source) classify(id string) int {
	if !entities.ValidID(id) {
		return reasonInvalid
	}
	e, hasE := s.entries[id]
	switch {
	case hasE && e.DisabledBy != "":
		return reasonDisabled
	case hasE && e.HiddenBy != "":
		return reasonHidden
	case hasE && (e.EntityCategory == "config" || e.EntityCategory == "diagnostic" && !s.cfg.IncludeDiagnostic):
		return reasonCategory
	case excluded(s.cfg.Exclude, id):
		return reasonExcluded
	case refusedKind(id, e, hasE):
		return reasonKind
	}
	if !hasE {
		_, wasTaken := s.taken[id]
		if s.entriesIncomplete || !wasTaken && (len(s.pending) > 0 || s.pendingAll != 0) {
			return reasonUnresolved
		}
	} else if e.DeviceID != "" {
		d, ok := s.devices[e.DeviceID]
		if !ok && s.devicesIncomplete {
			return reasonUnresolved
		}
		if ok && d.zigbee && s.cfg.zigbeeViaZ2M() {
			return reasonZigbee
		}
	}
	if s.views[id] == nil {
		return reasonNoState
	}
	return reasonEligible
}

// classifyAll returns the eligible ids in take order and the counts.
// Caller holds s.mu (and may hold tmu for reading).
func (s *Source) classifyAll() ([]string, Stats) {
	st := Stats{OtherDomain: s.ignored, Untracked: s.untracked}
	ids := make(map[string]struct{}, len(s.views)+len(s.entries))
	for id := range s.views {
		ids[id] = struct{}{}
	}
	for id := range s.entries {
		ids[id] = struct{}{}
	}
	var elig []string
	for id := range ids {
		switch s.classify(id) {
		case reasonEligible:
			elig = append(elig, id)
		case reasonInvalid:
			st.InvalidID++
		case reasonDisabled:
			st.Disabled++
		case reasonHidden:
			st.Hidden++
		case reasonCategory:
			st.Category++
		case reasonExcluded:
			st.Excluded++
		case reasonUnresolved:
			st.Unresolved++
		case reasonZigbee:
			st.Zigbee++
		case reasonNoState:
			st.NoState++
		case reasonKind:
			st.OtherKind++
		}
	}
	sort.Slice(elig, func(i, j int) bool { return s.less(elig[i], elig[j]) })
	if len(elig) > s.max {
		st.OverLimit = len(elig) - s.max
		elig = elig[:s.max]
	}
	st.Taken = len(elig)
	return elig, st
}

// selectAll recomputes which entities are taken (the first max_entities
// eligible ids sorted by domain, controllable domains first, then id, so
// the same input takes the same entities) and writes them all to the
// registry, removing the ones no longer taken and any of extra (ids the
// caller already dropped from s.taken) that are not taken now. Caller
// holds s.mu.
func (s *Source) selectAll(extra ...string) error { return s.reselect(nil, extra...) }

// reselect is selectAll that first runs clear (pending-mark changes)
// inside the same tmu critical section that swaps s.taken, so Execute
// observes the marks and the targets change together.
func (s *Source) reselect(clear func(), extra ...string) error {
	s.tmu.Lock()
	if clear != nil {
		clear()
	}
	s.reselections++
	elig, st := s.classifyAll()
	s.overLimit = st.OverLimit
	s.last = ""
	if len(elig) > 0 {
		s.last = elig[len(elig)-1]
	}
	old := s.taken
	s.taken = make(map[string]target, len(elig))
	for _, id := range elig {
		s.taken[id] = s.newTarget(id)
	}
	var remove []string
	for id := range old {
		if _, ok := s.taken[id]; !ok {
			remove = append(remove, id)
		}
	}
	for _, id := range extra {
		if _, ok := s.taken[id]; !ok {
			if _, dup := old[id]; !dup {
				remove = append(remove, id)
			}
		}
	}
	up := make([]entities.Entity, 0, len(elig))
	for _, id := range elig {
		up = append(up, s.entity(id, s.taken[id].identity))
	}
	s.tmu.Unlock()
	sort.Strings(remove)
	return s.reg.Apply(s.name, up, remove)
}

// newTarget builds the Execute view of an id. Caller holds s.mu.
func (s *Source) newTarget(id string) target {
	e, hasE := s.entries[id]
	v := s.views[id]
	return target{identity: identity(id, e, hasE), domain: entities.DomainOf(id), available: v.ok, spec: v.spec, caps: v.caps}
}

// publishAll rewrites every taken entity (after a change of liveness,
// unit or pending registry marks). Caller holds s.mu.
func (s *Source) publishAll() error {
	s.tmu.RLock()
	ids := make([]string, 0, len(s.taken))
	for id := range s.taken {
		ids = append(ids, id)
	}
	s.tmu.RUnlock()
	return s.publish(ids)
}

// publish rewrites the taken entities among ids. Caller holds s.mu.
func (s *Source) publish(ids []string) error {
	sort.Strings(ids)
	s.tmu.RLock()
	up := make([]entities.Entity, 0, len(ids))
	for _, id := range ids {
		if t, ok := s.taken[id]; ok {
			up = append(up, s.entity(id, t.identity))
		}
	}
	s.tmu.RUnlock()
	if len(up) == 0 {
		return nil
	}
	return s.reg.Apply(s.name, up, nil)
}

// entity builds the registry view of a taken id. Caller holds s.mu and
// tmu (read or write).
func (s *Source) entity(id, ident string) entities.Entity {
	v := s.views[id]
	e, hasE := s.entries[id]
	var dev deviceInfo
	if hasE && e.DeviceID != "" {
		dev = s.devices[e.DeviceID]
	}
	area, areaID := "", ""
	if e.AreaID != "" {
		area, areaID = s.areas[e.AreaID], e.AreaID
	}
	if area == "" && dev.area != "" {
		area, areaID = s.areas[dev.area], dev.area
	}
	if area == "" {
		areaID = "" // an id the area registry does not list
	}
	attrs := make(map[string]any, len(v.attrs)+1)
	for k, x := range v.attrs {
		attrs[k] = x
	}
	if entities.DomainOf(id) == entities.DomainClimate && s.unit != "" {
		attrs["unit"] = s.unit
	}
	name, state := displayName(id, v.friendly, e, dev.name), v.state
	if entities.DomainOf(id) == entities.DomainButton {
		name, state = doorName(id, v.friendly, e, dev.name), s.doorState(id)
	}
	caps := append([]string(nil), v.caps...)
	if hasE && isDoorLock(e) {
		caps = []string{entities.CapUnlock}
		if door := s.doorState(id); door != entities.StateUnknown {
			attrs["door"] = door
		}
	}
	return entities.Entity{
		ID: id, Name: name, Area: area, AreaID: areaID, Device: dev.name, State: state, PartOf: s.sensorDoor[id],
		DeviceClass: v.class, OnSecurityDevice: hasE && e.DeviceID != "" && s.securityDevices[e.DeviceID],
		Attributes: attrs, Capabilities: caps, Available: s.live && v.ok,
		Controllable: s.caller != nil && v.spec.settable && s.wsUp && !s.pendingLocked(id), Identity: ident,
	}
}

// displayName prefers the registry name (set only by a user's rename in
// HA, so it is an explicit override), then HA's composed full name (the
// friendly_name attribute; HA builds it from the registry name, so the two
// normally agree, and differ only for customize/YAML overrides), then
// "<device name> <original_name>" (current HA keeps only the entity's own
// part, e.g. "Lock", in original_name), then the entity id.
func displayName(id, friendly string, e RegistryEntry, device string) string {
	if n := entities.CleanName(e.Name); n != "" {
		return n
	}
	if friendly != "" {
		return friendly
	}
	var parts []string
	if device != "" {
		parts = append(parts, device)
	}
	if o := entities.CleanName(e.OriginalName); o != "" && !strings.EqualFold(o, device) {
		parts = append(parts, o)
	}
	if n := entities.CleanName(strings.Join(parts, " ")); n != "" {
		return n
	}
	return id
}

// less orders ids the way they are taken: by domain rank, then id, so
// the tracking bound cuts the same entities the max_entities cap would.
func (s *Source) less(a, b string) bool {
	ra, rb := s.rank(a), s.rank(b)
	if ra != rb {
		return ra < rb
	}
	return a < b
}

func (s *Source) rank(id string) int {
	if r, ok := s.domains[entities.DomainOf(id)]; ok {
		return r
	}
	return len(Domains)
}

func (s *Source) sortedEntries(in []RegistryEntry) []RegistryEntry {
	out := append([]RegistryEntry(nil), in...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].EntityID < out[j].EntityID })
	return out
}

// sortedStates orders a dump for the tracking bound; for a repeated id the
// later one wins (the sort is stable and it overwrites).
func (s *Source) sortedStates(in []StateEvent) []StateEvent {
	out := append([]StateEvent(nil), in...)
	sort.SliceStable(out, func(i, j int) bool { return s.less(out[i].EntityID, out[j].EntityID) })
	return out
}
