package ha

import (
	"encoding/json"
	"sort"
	"strings"

	"conduit/internal/entities"
)

// What starts an automation and what it acts on, for a client that draws
// the two as lines through the house. The transport hands over what
// ParseAutomation read from an automation's configuration: ids only. The
// configuration itself (templates, messages, notification texts) is never
// kept, logged or passed on.

// Bounds on relations.
const (
	MaxAutomations  = 300
	maxRefs         = 64 // per side of one automation
	maxConfigDepth  = 24
	maxTargetsShown = 64
)

// Ref names something in an automation: an entity (by entity id or
// registry id), a device or an area. Domain narrows a device or an area to
// the domain of the service called on it ("" = none).
type Ref struct {
	Entity, Device, Area, Domain string
}

// AutomationRefs is what one automation names.
type AutomationRefs struct {
	Triggers, Targets []Ref
}

// Relation is one automation with the entities that start it and the ones
// it acts on, resolved against the entities the source takes.
type Relation struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Triggers []string `json:"triggers"`
	Targets  []string `json:"targets"`
}

// ParseAutomation reads the refs out of an automation's configuration, in
// HA's current (triggers, actions) and older (trigger, action) spelling.
// Conditions are left out: they neither start it nor are acted on. Values
// that are templates are skipped.
func ParseAutomation(config json.RawMessage) AutomationRefs {
	var c map[string]any
	if json.Unmarshal(config, &c) != nil {
		return AutomationRefs{}
	}
	var out AutomationRefs
	for _, k := range []string{"triggers", "trigger"} {
		collectTriggers(c[k], &out.Triggers, 0)
	}
	for _, k := range []string{"actions", "action"} {
		collectTargets(c[k], &out.Targets, 0)
	}
	return out
}

func addRef(into *[]Ref, r Ref) {
	if len(*into) >= maxRefs {
		return
	}
	for _, have := range *into {
		if have == r {
			return
		}
	}
	*into = append(*into, r)
}

// eachID calls f for every id in a value that may be one string (HA also
// takes a comma separated one) or a list. Templates are no ids.
func eachID(v any, f func(string)) {
	switch x := v.(type) {
	case string:
		for _, p := range strings.Split(x, ",") {
			if p = strings.TrimSpace(p); p != "" && len(p) <= entities.MaxIDLength && !strings.ContainsAny(p, "{}% ") {
				f(p)
			}
		}
	case []any:
		for _, it := range x {
			if s, ok := it.(string); ok {
				eachID(s, f)
			}
		}
	}
}

func addIDs(m map[string]any, domain string, into *[]Ref) {
	eachID(m["entity_id"], func(id string) { addRef(into, Ref{Entity: id}) })
	if m["entity_id"] != nil {
		return // a device beside an entity only says where the entity is
	}
	eachID(m["device_id"], func(id string) { addRef(into, Ref{Device: id, Domain: domain}) })
	eachID(m["area_id"], func(id string) { addRef(into, Ref{Area: id, Domain: domain}) })
}

func collectTriggers(v any, into *[]Ref, depth int) {
	if depth > maxConfigDepth {
		return
	}
	switch x := v.(type) {
	case []any:
		for _, it := range x {
			collectTriggers(it, into, depth+1)
		}
	case map[string]any:
		domain, _ := x["domain"].(string) // a device trigger's
		addIDs(x, domain, into)
		if t, ok := x["target"].(map[string]any); ok {
			addIDs(t, "", into)
		}
		collectTriggers(x["triggers"], into, depth+1) // a list in the list
	}
}

func collectTargets(v any, into *[]Ref, depth int) {
	if depth > maxConfigDepth {
		return
	}
	switch x := v.(type) {
	case []any:
		for _, it := range x {
			collectTargets(it, into, depth+1)
		}
	case map[string]any:
		if _, is := x["condition"]; is {
			return
		}
		service, _ := x["action"].(string)
		if service == "" {
			service, _ = x["service"].(string)
		}
		domain, name, isService := strings.Cut(service, ".")
		deviceDomain, isDevice := x["domain"].(string)
		switch {
		case isService:
			if domain == entities.DomainScript && name != "turn_on" && name != "turn_off" && name != "toggle" && name != "reload" {
				// script.goodnight is a call of that script.
				addRef(into, Ref{Entity: service})
			}
			if domain == "homeassistant" {
				domain = ""
			}
			addIDs(x, domain, into)
			for _, k := range []string{"target", "data", "service_data"} {
				if t, ok := x[k].(map[string]any); ok {
					addIDs(t, domain, into)
				}
			}
		case isDevice:
			addIDs(x, deviceDomain, into)
		}
		if s, ok := x["scene"].(string); ok {
			addRef(into, Ref{Entity: s})
		}
		// The steps inside a step; never its conditions (if, while, until)
		// nor what it waits for.
		for _, k := range []string{"sequence", "then", "else", "default", "choose", "parallel", "repeat"} {
			collectTargets(x[k], into, depth+1)
		}
	}
}

// Automations returns the ids of the automations the source takes, sorted,
// at most MaxAutomations.
func (s *Source) Automations() []string {
	s.tmu.RLock()
	defer s.tmu.RUnlock()
	var out []string
	for id, t := range s.taken {
		if t.domain == entities.DomainAutomation {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	if len(out) > MaxAutomations {
		out = out[:MaxAutomations]
	}
	return out
}

// SetRelations replaces what is known of every automation; empty when HA
// does not tell (the token may not read configurations).
func (s *Source) SetRelations(refs map[string]AutomationRefs) {
	s.relMu.Lock()
	s.relations = refs
	f := s.onRelations
	s.relMu.Unlock()
	if f != nil {
		f()
	}
}

// OnRelations sets the function called after every SetRelations.
func (s *Source) OnRelations(f func()) {
	s.relMu.Lock()
	s.onRelations = f
	s.relMu.Unlock()
}

// Relations resolves the automations' refs against the entities the source
// takes now: an id it does not take is left out, and an automation that
// names none keeps empty lists. Sorted by id.
func (s *Source) Relations() []Relation {
	ids := s.Automations()
	s.relMu.Lock()
	refs := s.relations
	s.relMu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.tmu.RLock()
	defer s.tmu.RUnlock()
	byRegistry, byDevice, byArea := map[string]string{}, map[string][]string{}, map[string][]string{}
	for id := range s.taken {
		e := s.entries[id]
		if e.RegistryID != "" {
			byRegistry[e.RegistryID] = id
		}
		area := e.AreaID
		if e.DeviceID != "" {
			byDevice[e.DeviceID] = append(byDevice[e.DeviceID], id)
			if area == "" {
				area = s.devices[e.DeviceID].area
			}
		}
		if area != "" {
			byArea[area] = append(byArea[area], id)
		}
	}
	resolve := func(list []Ref) []string {
		set := map[string]struct{}{}
		add := func(id, domain string) {
			if _, ok := s.taken[id]; ok && (domain == "" || entities.DomainOf(id) == domain) {
				set[id] = struct{}{}
			}
		}
		for _, r := range list {
			switch {
			case r.Entity != "":
				if id, ok := byRegistry[r.Entity]; ok {
					add(id, "")
				} else {
					add(r.Entity, "")
				}
			case r.Device != "":
				for _, id := range byDevice[r.Device] {
					add(id, r.Domain)
				}
			case r.Area != "" && r.Domain != "":
				for _, id := range byArea[r.Area] {
					add(id, r.Domain)
				}
			}
		}
		out := make([]string, 0, len(set))
		for id := range set {
			out = append(out, id)
		}
		sort.Strings(out)
		if len(out) > maxTargetsShown {
			out = out[:maxTargetsShown]
		}
		return out
	}
	out := make([]Relation, 0, len(ids))
	for _, id := range ids {
		r := refs[id]
		name := id
		if e, ok := s.reg.Get(id); ok && e.Name != "" {
			name = e.Name
		}
		out = append(out, Relation{ID: id, Name: name, Triggers: resolve(r.Triggers), Targets: resolve(r.Targets)})
	}
	return out
}
