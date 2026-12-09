package ha

import (
	"sort"

	"conduit/internal/entities"
)

// selectAll decides which entities are taken, rebuilds them and writes
// them to the registry, removing the ones no longer taken. Caller holds
// s.mu.
//
// An id is skipped, in this order, for: an invalid id, disabled_by,
// hidden_by, entity_category config (or diagnostic unless
// include_diagnostic), an exclude pattern, a zigbee2mqtt device while
// zigbee2mqtt is the Zigbee command path, or no state. The eligible rest
// is sorted by domain (Domains order: controllable domains first) and id,
// and the first max_entities are taken, so the same input always takes
// the same entities.
func (s *Source) selectAll() error {
	stats := Stats{OtherDomain: s.ignored, Untracked: s.untracked}
	ids := make(map[string]struct{}, len(s.views)+len(s.entries))
	for id := range s.views {
		ids[id] = struct{}{}
	}
	for id := range s.entries {
		ids[id] = struct{}{}
	}
	var elig []string
	for id := range ids {
		e, hasE := s.entries[id]
		switch {
		case !entities.ValidID(id):
			stats.InvalidID++
		case hasE && e.DisabledBy != "":
			stats.Disabled++
		case hasE && e.HiddenBy != "":
			stats.Hidden++
		case hasE && (e.EntityCategory == "config" || e.EntityCategory == "diagnostic" && !s.cfg.IncludeDiagnostic):
			stats.Category++
		case excluded(s.cfg.Exclude, id):
			stats.Excluded++
		case hasE && s.cfg.zigbeeViaZ2M() && e.DeviceID != "" && s.devices[e.DeviceID].zigbee:
			stats.Zigbee++
		case s.views[id] == nil:
			stats.NoState++
		default:
			elig = append(elig, id)
		}
	}
	sort.Slice(elig, func(i, j int) bool { return s.less(elig[i], elig[j]) })
	if len(elig) > s.max {
		stats.OverLimit = len(elig) - s.max
		elig = elig[:s.max]
	}
	stats.Taken = len(elig)

	taken := make(map[string]target, len(elig))
	up := make([]entities.Entity, 0, len(elig))
	for _, id := range elig {
		e, hasE := s.entries[id]
		ident := identity(id, e, hasE)
		v := s.views[id]
		taken[id] = target{identity: ident, domain: entities.DomainOf(id), available: v.ok, spec: v.spec, caps: v.caps}
		up = append(up, s.entity(id, ident))
	}
	var remove []string
	s.tmu.Lock()
	for id := range s.taken {
		if _, ok := taken[id]; !ok {
			remove = append(remove, id)
		}
	}
	s.taken = taken
	s.tmu.Unlock()
	sort.Strings(remove)
	s.stats = stats
	return s.reg.Apply(s.name, up, remove)
}

// publishAll rewrites every taken entity (after a change of liveness or
// unit). Caller holds s.mu.
func (s *Source) publishAll() error {
	s.tmu.RLock()
	ids := make([]string, 0, len(s.taken))
	idents := make(map[string]string, len(s.taken))
	for id, t := range s.taken {
		ids = append(ids, id)
		idents[id] = t.identity
	}
	s.tmu.RUnlock()
	sort.Strings(ids)
	up := make([]entities.Entity, 0, len(ids))
	for _, id := range ids {
		up = append(up, s.entity(id, idents[id]))
	}
	return s.reg.Apply(s.name, up, nil)
}

// entity builds the registry view of a taken id. Caller holds s.mu.
func (s *Source) entity(id, ident string) entities.Entity {
	v := s.views[id]
	e, hasE := s.entries[id]
	var dev deviceInfo
	if hasE && e.DeviceID != "" {
		dev = s.devices[e.DeviceID]
	}
	name := entities.CleanName(e.Name)
	if name == "" {
		name = entities.CleanName(e.OriginalName)
	}
	if name == "" {
		name = v.friendly
	}
	area := ""
	if e.AreaID != "" {
		area = s.areas[e.AreaID]
	}
	if area == "" && dev.area != "" {
		area = s.areas[dev.area]
	}
	attrs := make(map[string]any, len(v.attrs)+1)
	for k, x := range v.attrs {
		attrs[k] = x
	}
	domain := entities.DomainOf(id)
	if domain == entities.DomainClimate && s.unit != "" {
		attrs["unit"] = s.unit
	}
	return entities.Entity{
		ID: id, Name: name, Area: area, Device: dev.name, State: v.state, Attributes: attrs,
		Capabilities: append([]string(nil), v.caps...), Available: s.live && v.ok,
		Controllable: s.caller != nil && v.spec.settable, Identity: ident,
	}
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
	sort.SliceStable(out, func(i, j int) bool { return s.less(out[i].EntityID, out[j].EntityID) })
	return out
}

// sortedStates orders a dump for the tracking bound; for a repeated id the
// later one wins (the sort is stable and it overwrites).
func (s *Source) sortedStates(in []StateEvent) []StateEvent {
	out := append([]StateEvent(nil), in...)
	sort.SliceStable(out, func(i, j int) bool { return s.less(out[i].EntityID, out[j].EntityID) })
	return out
}

func sortStrings(s []string) { sort.Strings(s) }
