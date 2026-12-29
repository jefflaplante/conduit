package surface

import (
	"sort"

	"conduit/internal/entities"
)

// The entity node shows one home device (a light, a lock, a sensor) and,
// where the device allows it, controls it:
//
//	{"type": "entity", "entity": "light.kitchen_ceiling", "label": "Ceiling", "show": "auto"}
//
// The node names the device only. Its state, and whether and how it can be
// controlled, come from the gateway's entity registry in entity_state
// frames, and a tap reaches the device through entity_command
// (gateway/rich_client_entities*.go), never through a turn. An id the
// gateway does not know is still a valid scene: the device may appear
// later, and the client shows it as unavailable until then.

// EntityShowModes are the values of an entity node's "show": how the
// client draws it. auto lets the client pick from the entity's
// capabilities.
var EntityShowModes = []string{"auto", "toggle", "slider", "value", "buttons"}

// EntityIcons are the names an entity node can carry as its "icon": the
// picture the client draws in place of the one it picks from the device's
// kind. A closed list like ListIcons, and separate from it: these are
// things in a home. The client owns the artwork, and still colours it by
// the device's state.
var EntityIcons = []string{
	"bulb", "pendant", "plug", "cup", "tv", "speaker", "sofa", "bed", "car", "garage",
	"door", "lock", "shield", "thermo", "fan", "blinds", "drop", "bolt", "washer", "tree",
	"gauge", "sparkles", "play",
}

// EntityStyles are the values of an entity node's "style": how much room
// the device takes. rows is a full row, dense one short line, tile a
// square for a wall display, pill a chip; auto lets the client pick rows,
// dense or pill from the room the node gets (never tile).
var EntityStyles = []string{"auto", "rows", "dense", "tile", "pill"}

// EntityControlSets are the values of an entity node's "control": which
// set of controls a full row draws. default is the row-as-slider, the
// thermostat drag scale and the cover's icon buttons; classic is the bar
// under the row, the − / + stepper and the OPEN / STOP / CLOSE chips.
var EntityControlSets = []string{"default", "classic"}

// entityNodeSpec is the built-in "entity" node (listed in specs).
var entityNodeSpec = nodeSpec{props: map[string]propSpec{
	"entity":  {kind: kindEntity, required: true},
	"label":   str(false),
	"show":    enum(EntityShowModes...),
	"icon":    enum(EntityIcons...),
	"style":   enum(EntityStyles...),
	"control": enum(EntityControlSets...),
	// Rounds a sensor's numeric state on screen (source_binding.go).
	"sig_digits": sigDigitsProp,
}}

// validateEntityRef checks an entity node's "entity" property against the
// wire contract: ^[a-z_]+\.[a-z0-9_]+$, at most 96 characters.
func validateEntityRef(val interface{}, path string) error {
	s, ok := val.(string)
	if !ok {
		return verr(path, "must be a string entity id such as \"light.kitchen_ceiling\"")
	}
	if !entities.ValidID(s) {
		return verr(path, "must be an entity id: domain.object in lower case (a-z and _ before the dot; a-z, 0-9 and _ after it), at most %d characters", entities.MaxIDLength)
	}
	return nil
}

// collectEntities adds the entity ids of the entity nodes in the tree under
// n, at any depth (inside stacks, panels, grids and template slots).
func collectEntities(n Node, into map[string]struct{}) {
	if n == nil {
		return
	}
	if t, _ := n["type"].(string); t == "entity" {
		if id, _ := n["entity"].(string); entities.ValidID(id) {
			into[id] = struct{}{}
		}
	}
	kids, _ := n["children"].([]interface{})
	for _, k := range kids {
		if child, ok := k.(map[string]interface{}); ok {
			collectEntities(child, into)
		}
	}
}

// reindexEntities recomputes which entity ids are on the nodes the user
// can see on st: the canvas and the widgets that are neither hidden nor
// dismissed (the same rule as ActionMQTT). When the set changes, st gets a
// new generation from the store-wide counter, so a generation is never
// reused for a different set, even after the session is evicted and
// loaded again. Caller holds s.mu.
func (s *Store) reindexEntities(st *sessionState) {
	next := map[string]struct{}{}
	if st.canvas != nil {
		collectEntities(st.canvas.Root, next)
	}
	for _, w := range st.widgets {
		if !w.Hidden && !w.Dismissed {
			collectEntities(w.Root, next)
		}
	}
	reindexSources(st)
	reindexHouses(st)
	if sameIDSet(st.entities, next) {
		return
	}
	s.entityGen++
	st.entities, st.entityGen = next, s.entityGen
}

func sameIDSet(a, b map[string]struct{}) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

// ShownEntities returns the entity ids on the visible nodes of the
// session's surface (canvas, and widgets neither hidden nor dismissed),
// sorted, and the generation of that set. The generation changes exactly
// when the set does (and when the session is loaded again after being
// evicted), so a caller that remembers it can tell after any op whether
// the set may have changed without comparing ids. A session with nothing
// on it has no ids and generation 0.
func (s *Store) ShownEntities(sessionKey string) (ids []string, gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.lookupLocked(sessionKey)
	if !ok {
		return nil, 0
	}
	return sortedIDs(st.entities), st.entityGen
}

func sortedIDs(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

// HomeShownEntities is ShownEntities for the home screen: the entity ids
// on home tiles that are neither hidden nor dismissed. While the saved
// home screen cannot be loaded it reports none.
func (h *Hub) HomeShownEntities() (ids []string, gen uint64) {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if h.loadLocked() != nil {
		return nil, 0
	}
	return h.home.store.ShownEntities(homeKey)
}
