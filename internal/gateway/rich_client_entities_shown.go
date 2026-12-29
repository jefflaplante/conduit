package gateway

import (
	"sort"

	"conduit/internal/principal"
)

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
//   - commandableEntities: the entity nodes, and what a house node shows
//     (houseShown): the devices placed in the house and, for the owner,
//     the automations of its panel. Only these may be commanded
//     by a tap (anything else is answered not_shown).
//   - stateEntities: those plus the entities a metric, gauge or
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
	if p := client.TurnPrincipal(); !client.Owner {
		for _, id := range g.memberShown(client, p).entities {
			set.ids[id] = struct{}{}
		}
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
	for _, id := range g.houseShown(client) {
		set.ids[id] = struct{}{}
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
	if !client.Owner {
		m := g.memberShown(client, client.TurnPrincipal())
		group := func(nodes, sources []string) []string {
			set := map[string]struct{}{}
			for _, list := range [][]string{nodes, sources} {
				for _, id := range list {
					set[id] = struct{}{}
				}
			}
			ids := make([]string, 0, len(set))
			for id := range set {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			return ids
		}
		out.ordered = group(m.entities, m.sources)
		for _, id := range m.sparks {
			out.sparks[id] = struct{}{}
		}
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
	group(g.houseShown(client), nil, nil)
	return out
}

// memberEntities is what a member's client is shown of home devices: the
// entity nodes and `source` references of the member's home screen (own
// tiles and the owner's shared ones) and of the connection's active
// session, each kept only when the member is granted it now
// (memberEntityAllowed: grants, current tier and area, member active with
// home on). A member with nothing granted is shown nothing.
type memberEntities struct {
	entities, sources, sparks []string
}

func (g *Gateway) memberShown(client *Client, p principal.Principal) memberEntities {
	var out memberEntities
	allowed := g.memberEntityAllowed(p)
	if allowed == nil || g.surface == nil {
		return out
	}
	ents, srcs, sparks := map[string]struct{}{}, map[string]struct{}{}, map[string]struct{}{}
	add := func(into map[string]struct{}, ids []string) {
		for _, id := range ids {
			if allowed(id) {
				into[id] = struct{}{}
			}
		}
	}
	if client.MemberHomeCapable() {
		ids, refs := g.surface.MemberHomeRefs(p.ID, g.memberViewAllowed(p))
		add(ents, ids)
		add(srcs, refs.IDs)
		add(sparks, refs.SparkState)
		add(ents, g.houseShown(client))
	}
	if key := client.SessionKey(); key != "" {
		ids, _ := g.surface.Store().ShownEntities(key)
		refs := g.surface.Store().SourceRefs(key)
		add(ents, ids)
		add(srcs, refs.IDs)
		add(sparks, refs.SparkState)
	}
	out.entities, out.sources, out.sparks = sortedKeys(ents), sortedKeys(srcs), sortedKeys(sparks)
	return out
}

func sortedKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}
