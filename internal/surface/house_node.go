package surface

import "conduit/internal/house"

// The built-in "house" node: the owner's house with its home devices, in
// 3D or as a blueprint. The client fetches the plan from the gateway
// (GET /api/houses/<id>/plan) and the devices' places over its connection,
// so the scene holds the house's id and how to show it only.
//
// While it is visible, the devices placed in the house count as shown,
// like the ones on entity nodes (gateway/rich_client_entities_shown.go).
//
// Clients that declared house.v1 draw it. The others are sent a line of
// text (LegacyHouseOp). A member sees it on a tile the owner shares.

// DefaultHouse is the house of a node that names none.
const DefaultHouse = "home"

var houseNodeSpec = nodeSpec{props: map[string]propSpec{
	"house": str(false),
	"view":  enum("3d", "blueprint"),
	"floor": str(false),
}}

// validateHouse checks what the property specs cannot. Whether a plan is
// stored is not checked: it may be imported later.
func validateHouse(n Node, path string) error {
	for _, k := range []string{"house", "floor"} {
		if s, has := n[k].(string); has && !house.ValidID(s) {
			return verr(path+"."+k, "must be an id: 1 to 40 of a-z, 0-9, _ and -")
		}
	}
	return nil
}

func isHouse(n Node) bool { t, _ := n["type"].(string); return t == "house" }

// houseOf is the house a house node shows.
func houseOf(n Node) string {
	if id, _ := n["house"].(string); id != "" {
		return id
	}
	return DefaultHouse
}

// collectHouses adds the houses of the house nodes in the tree under n.
func collectHouses(n Node, into map[string]struct{}) {
	if n == nil {
		return
	}
	if isHouse(n) {
		into[houseOf(n)] = struct{}{}
	}
	kids, _ := n["children"].([]interface{})
	for _, k := range kids {
		if child, ok := k.(map[string]interface{}); ok {
			collectHouses(child, into)
		}
	}
}

// reindexHouses recomputes the houses on the visible nodes of st (the same
// rule as entity nodes). Caller holds s.mu.
func reindexHouses(st *sessionState) {
	next := map[string]struct{}{}
	if st.canvas != nil {
		collectHouses(st.canvas.Root, next)
	}
	for _, w := range st.widgets {
		if !w.Hidden && !w.Dismissed {
			collectHouses(w.Root, next)
		}
	}
	st.houses = next
}

// ShownHouses returns the houses on the visible nodes of the session's
// surface, sorted.
func (s *Store) ShownHouses(sessionKey string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.lookupLocked(sessionKey)
	if !ok {
		return nil
	}
	return sortedIDs(st.houses)
}

// HomeShownHouses is ShownHouses for the home screen.
func (h *Hub) HomeShownHouses() []string {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if h.loadLocked() != nil {
		return nil
	}
	return h.home.store.ShownHouses(homeKey)
}

// SharedHouses returns the houses on the home tiles the owner shares with
// the household's members. A house node a member's own scene or a plugin's
// tile holds opens nothing.
func (h *Hub) SharedHouses() []string {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if h.loadLocked() != nil {
		return nil
	}
	out := map[string]struct{}{}
	for _, w := range h.sharedTilesLocked(nil) {
		collectHouses(w.Root, out)
	}
	return sortedIDs(out)
}

// LegacyHouseOp returns op as a client without house.v1 is sent it: each
// house is a line of text. It is op itself when it holds none; the stored
// scene is never changed.
func LegacyHouseOp(op *Op) *Op {
	return rewriteOp(op, isHouse, func(n Node) {
		if !isHouse(n) {
			return
		}
		for k := range houseNodeSpec.props {
			delete(n, k)
		}
		n["type"], n["value"], n["style"] = "text", "The house view needs a newer version of this app.", "caption"
	})
}
