package gateway

import "sort"

// Which entities a client is shown. The scenes a client is shown are the
// visible home tiles (for a home client) and the visible canvas and
// widgets of the ONE session the connection has open now (its active
// session; Aegis moves it with the thread on screen). Sessions it watched
// earlier, and hidden or dismissed tiles, do not count. A client that is
// not entities-capable is shown nothing.
//
// Two questions are asked of those scenes, and they have different
// answers (home contract v1.3, "source binding"):
//
//   - commandableEntities: the entity nodes. Only these may be commanded
//     by a tap (anything else is answered not_shown).
//   - stateEntities: the entity nodes plus the entities a metric, gauge or
//     spark references through `source`. State is pushed for all of them;
//     a source reference is display only and never makes an entity
//     commandable.
//
// The two answers have different types (commandSet, stateShown), so the
// command path cannot be handed the state set by mistake.

// commandSet is the set of entity ids a client may command. Its map is
// unexported and only commandableEntities fills it (from entity nodes), so
// a state set cannot be turned into a commandSet by assignment.
type commandSet struct {
	ids map[string]struct{}
}

func (s commandSet) has(id string) bool {
	_, ok := s.ids[id]
	return ok
}

// commandableEntities returns the entities on entity nodes of the scenes
// the client is shown. Source references are deliberately not consulted.
func (g *Gateway) commandableEntities(client *Client) commandSet {
	set := commandSet{ids: map[string]struct{}{}}
	if !client.EntitiesCapable() || g.surface == nil {
		return set
	}
	if client.HomeCapable() {
		ids, _ := g.surface.HomeShownEntities()
		for _, id := range ids {
			set.ids[id] = struct{}{}
		}
	}
	if key := client.SessionKey(); key != "" {
		ids, _ := g.surface.Store().ShownEntities(key)
		for _, id := range ids {
			set.ids[id] = struct{}{}
		}
	}
	return set
}

// stateShown is what a client is pushed state for.
type stateShown struct {
	// ordered: the home screen's ids, then the active session's that are
	// not on the home screen, each group sorted. An oversized snapshot is
	// cut in this order.
	ordered []string
	// sparks: the ids a visible spark is bound to by its state; their
	// snapshot entries carry history.
	sparks map[string]struct{}
}

// stateEntities returns the entities on entity nodes and in `source`
// references of the scenes the client is shown.
func (g *Gateway) stateEntities(client *Client) stateShown {
	out := stateShown{sparks: map[string]struct{}{}}
	if !client.EntitiesCapable() || g.surface == nil {
		return out
	}
	seen := map[string]struct{}{}
	group := func(nodes, sources, sparks []string) {
		var ids []string
		for _, list := range [][]string{nodes, sources} {
			for _, id := range list {
				if _, dup := seen[id]; !dup {
					seen[id] = struct{}{}
					ids = append(ids, id)
				}
			}
		}
		sort.Strings(ids)
		out.ordered = append(out.ordered, ids...)
		for _, id := range sparks {
			out.sparks[id] = struct{}{}
		}
	}
	if client.HomeCapable() {
		ids, _ := g.surface.HomeShownEntities()
		refs := g.surface.HomeSourceRefs()
		group(ids, refs.IDs, refs.SparkState)
	}
	if key := client.SessionKey(); key != "" {
		ids, _ := g.surface.Store().ShownEntities(key)
		refs := g.surface.Store().SourceRefs(key)
		group(ids, refs.IDs, refs.SparkState)
	}
	return out
}
