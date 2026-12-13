package surface

import (
	"conduit/internal/entities"
)

// The `source` binding: a metric, gauge or spark shows a live reading of a
// home entity instead of (or before falling back to) a value written into
// the scene:
//
//	{"type": "metric", "label": "Flow", "source": {"entity": "sensor.water_flow"}}
//	{"type": "gauge", "label": "Hallway", "min": 10, "max": 30,
//	 "source": {"entity": "climate.hallway", "attribute": "temperature"}}
//	{"type": "spark", "label": "Power", "source": {"entity": "sensor.desk_plug_power"}}
//
// `entity` names the entity (same id rule as the entity node); `attribute`
// names one of its attributes, and without it the node shows the entity's
// state. With a source the node's own value property (sourceValue in the
// spec) is optional; when present it is the fallback the client shows until
// live data arrives or while the entity is unavailable.
//
// A source is display only. Entities referenced this way are pushed to the
// client in entity_state, but they never count as shown for commands: only
// an entity node on a visible scene makes an entity commandable. The store
// therefore keeps them apart (sessionState.entities for entity nodes,
// sessionState.sources for source references) and answers for them through
// different methods and types (ShownEntities vs SourceRefs). Only the
// built-in metric, gauge and spark take a source; a client-declared node
// cannot (reservedProp), so a client's own node can never pull device
// state.

// MaxSourceAttributeLen bounds source.attribute. It is the longest
// attribute key the entity registry keeps, and the charset below is the
// one the registry allows in keys, so any attribute an entity can carry
// can be named and nothing else can.
const MaxSourceAttributeLen = 40

// sourceProp is the `source` property of metric, gauge and spark.
var sourceProp = propSpec{kind: kindSource}

// MinSigDigits and MaxSigDigits bound `sig_digits`. Fifteen is the most
// decimal digits a float64 reading carries exactly.
const (
	MinSigDigits = 1
	MaxSigDigits = 15
)

// sigDigitsProp is the `sig_digits` property of metric, gauge, spark and
// entity: the number of significant digits the client rounds a numeric
// value to when it draws it, for live readings with noisy precision
// (17.4375 shown as "17.4" at 3). The gateway only validates it: readings
// reach the client as they are in entity_state, and the scene's own value
// is stored as written. Without it nothing is rounded.
var sigDigitsProp = intRng(MinSigDigits, MaxSigDigits)

// validSourceAttribute reports whether s is usable as source.attribute:
// 1 to MaxSourceAttributeLen characters of a-z, 0-9 and _.
func validSourceAttribute(s string) bool {
	if s == "" || len(s) > MaxSourceAttributeLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

// validateSource checks a `source` object: entity required, attribute
// optional, nothing else.
func validateSource(val interface{}, path string) error {
	obj, ok := val.(map[string]interface{})
	if !ok {
		return verr(path, `must be an object {"entity": "sensor.water_flow", "attribute": optional}`)
	}
	for k, v := range obj {
		switch k {
		case "entity":
			if err := validateEntityRef(v, path+".entity"); err != nil {
				return err
			}
		case "attribute":
			s, ok := v.(string)
			if !ok || !validSourceAttribute(s) {
				return verr(path+".attribute", "must be an attribute name: 1 to %d characters of a-z, 0-9 and _", MaxSourceAttributeLen)
			}
		default:
			return verr(path+"."+k, "unknown field (allowed: attribute, entity)")
		}
	}
	if _, ok := obj["entity"]; !ok {
		return verr(path+".entity", "is required")
	}
	return nil
}

// sourceOf returns a validated node's source: the entity id, the
// attribute ("" for the state) and whether the node has one.
func sourceOf(n Node) (entity, attribute string, ok bool) {
	t, _ := n["type"].(string)
	spec, builtin := specs[t]
	if !builtin || spec.sourceValue == "" {
		return "", "", false
	}
	src, _ := n["source"].(map[string]interface{})
	if src == nil {
		return "", "", false
	}
	entity, _ = src["entity"].(string)
	if !entities.ValidID(entity) {
		return "", "", false
	}
	attribute, _ = src["attribute"].(string)
	return entity, attribute, true
}

// collectSources adds the entity ids that nodes under n reference through
// `source` to into, and those of sparks bound to the state (no attribute)
// to sparks as well.
func collectSources(n Node, into, sparks map[string]struct{}) {
	if n == nil {
		return
	}
	if id, attr, ok := sourceOf(n); ok {
		into[id] = struct{}{}
		if t, _ := n["type"].(string); t == "spark" && attr == "" {
			sparks[id] = struct{}{}
		}
	}
	kids, _ := n["children"].([]interface{})
	for _, k := range kids {
		if child, ok := k.(map[string]interface{}); ok {
			collectSources(child, into, sparks)
		}
	}
}

// reindexSources recomputes the source references of the visible nodes
// of st (the canvas, and widgets neither hidden nor dismissed: the same
// rule as entity nodes). Caller holds s.mu.
func reindexSources(st *sessionState) {
	ids, sparks := map[string]struct{}{}, map[string]struct{}{}
	if st.canvas != nil {
		collectSources(st.canvas.Root, ids, sparks)
	}
	for _, w := range st.widgets {
		if !w.Hidden && !w.Dismissed {
			collectSources(w.Root, ids, sparks)
		}
	}
	st.sources, st.sparkState = ids, sparks
}

// SourceRefs are the entities a scene references through `source`. They
// are shown for state only and never for commands; ShownEntities is the
// list of entities a client may command.
type SourceRefs struct {
	// IDs are every entity referenced by a source on a visible node,
	// sorted. An id may also be on an entity node.
	IDs []string
	// SparkState are the ids among IDs that a visible spark is bound to
	// by its state (no attribute), sorted: those get history.
	SparkState []string
}

// SourceRefs returns the source references of the visible nodes of the
// session's surface. A session the store does not hold has none.
func (s *Store) SourceRefs(sessionKey string) SourceRefs {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.lookupLocked(sessionKey)
	if !ok {
		return SourceRefs{}
	}
	return SourceRefs{IDs: sortedIDs(st.sources), SparkState: sortedIDs(st.sparkState)}
}

// CachedSourceRefs is SourceRefs for a periodic caller: it answers only
// for a session the store already holds in memory and reports none for
// any other. It never loads from the persister, adds a session, evicts
// one or touches its last use, so polling it cannot churn the store or
// hit the database.
func (s *Store) CachedSourceRefs(sessionKey string) SourceRefs {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.sessions[sessionKey]
	if !ok {
		return SourceRefs{}
	}
	return SourceRefs{IDs: sortedIDs(st.sources), SparkState: sortedIDs(st.sparkState)}
}

// HomeCachedSourceRefs is CachedSourceRefs for the home screen: none until
// the saved home screen has been loaded, and it never tries to load it.
func (h *Hub) HomeCachedSourceRefs() SourceRefs {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if !h.home.loaded {
		return SourceRefs{}
	}
	return h.home.store.CachedSourceRefs(homeKey)
}

// HomeSourceRefs is SourceRefs for the home screen (tiles neither hidden
// nor dismissed). While the saved home screen cannot be loaded it
// reports none.
func (h *Hub) HomeSourceRefs() SourceRefs {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if h.loadLocked() != nil {
		return SourceRefs{}
	}
	return h.home.store.SourceRefs(homeKey)
}
