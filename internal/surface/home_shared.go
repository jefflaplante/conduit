package surface

import (
	"fmt"
	"sort"
)

// Shared home tiles (multi-user design 6.4, phase 4). The owner can share
// one of their home tiles with the household: every member with a home
// then sees it (its buttons do nothing for them, devices granted to them
// work) beside their own tiles. The owner's tile is
// not copied: a member is sent a view of it (MemberHomeView) in which
// the tile id carries SharedTilePrefix, the page, refresh schedule and
// fields are gone, and every entity node or `source` binding is filtered
// to that member's grants (ViewForMember). The owner's own frames never
// carry the flag (Widget.Shared is json:"-").
//
// Sharing is decided by the owner only (the gateway checks who asks);
// refreshing turns keep running as the owner and keep the flag.

// SharedTilePrefix starts the id of a shared owner tile on a member's home
// screen. A member's own tile ids may not start with it, so the two never
// collide.
const SharedTilePrefix = "shared."

// ShareInfo describes a tile that was just shared, for the owner's
// warning: what the members will see that the owner may not expect.
type ShareInfo struct {
	// Refreshes: the tile has a refresh schedule, so a scheduled turn of
	// the owner keeps writing to what members see.
	Refreshes bool
	// Entities are the home devices the tile names (entity nodes and
	// `source` bindings), sorted. A member sees only the granted ones.
	Entities []string
	// Changed: the flag changed (false when the tile already was so).
	Changed bool
}

// SetSharedNotifier installs fn, called whenever an owner home change
// touches a shared tile (or sharing changes), so the gateway can send the
// members' home screens again. It is called with the home lock held: it
// must not call back into the hub, only schedule work.
func (h *Hub) SetSharedNotifier(fn func()) {
	h.home.mu.Lock()
	h.home.onShared = fn
	h.home.mu.Unlock()
}

// noteSharedLocked calls the shared notifier when op touched a tile that
// was or is shared.
func (h *Hub) noteSharedLocked(op *Op, before map[string]*Widget) {
	if h.home.onShared == nil || op == nil {
		return
	}
	touched := false
	switch op.Op {
	case OpWidgetPut:
		if op.Widget != nil {
			touched = h.sharedLocked(before[op.Widget.ID]) || h.sharedNowLocked(op.Widget.ID)
		}
	case OpWidgetPatch, OpWidgetRemove:
		touched = h.sharedLocked(before[op.WidgetID]) || h.sharedNowLocked(op.WidgetID)
	default: // clear, snapshot, home.pages: anything may have moved
		for _, w := range before {
			if h.sharedLocked(w) {
				touched = true
				break
			}
		}
	}
	if touched {
		h.home.onShared()
	}
}

func (h *Hub) sharedNowLocked(id string) bool {
	w, ok := h.home.store.widget(homeKey, id)
	return ok && h.sharedLocked(w)
}

// ShareHome shares owner tile id with the household's members, or stops
// sharing it. Only a tile with a scene can be shared (not a placement of
// a built-in tile, which has nothing to show). The change is saved; the
// owner's clients are sent nothing (their frames do not carry the flag).
func (h *Hub) ShareHome(id string, on bool) (*ShareInfo, error) {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return nil, err
	}
	w, ok := h.home.store.widget(homeKey, id)
	if !ok {
		return nil, fmt.Errorf("surface: no home tile %q", id)
	}
	if w.PlacementOnly() {
		return nil, fmt.Errorf("surface: home tile %q is a built-in tile with no content of its own and cannot be shared", id)
	}
	if on && IsPluginTile(id) {
		// A plugin's tile shows the owner's own data (a journal, a task
		// list): only the owner's config shares one (shared_plugin.go).
		return nil, fmt.Errorf("surface: home tile %q is drawn from a plugin and cannot be shared with members from here: the owner names it in the plugin's household_views in the config file", id)
	}
	if on && !ValidID(SharedTilePrefix+id) {
		return nil, fmt.Errorf("surface: home tile id %q is too long to share (at most %d characters)", id, 64-len(SharedTilePrefix))
	}
	info := &ShareInfo{Refreshes: w.Refresh != nil, Entities: TileEntityRefs(w.Root), Changed: w.Shared != on}
	if !info.Changed {
		return info, nil
	}
	w.Shared = on
	if _, err := h.home.store.place(homeKey, w, false); err != nil {
		return nil, err
	}
	if h.home.persister != nil {
		if err := h.home.persister.SaveHome(h.home.store.Snapshot(homeKey).Widgets); err != nil {
			return nil, fmt.Errorf("surface: the tile could not be saved: %w", err)
		}
	}
	if h.home.onShared != nil {
		h.home.onShared()
	}
	return info, nil
}

// TileEntityRefs returns the entity ids a scene names on entity nodes and
// in `source` bindings, sorted.
func TileEntityRefs(root Node) []string {
	ids := map[string]struct{}{}
	collectEntities(root, ids)
	collectSources(root, ids, map[string]struct{}{})
	return sortedIDs(ids)
}

// TileHouses returns the houses a scene's house nodes show, sorted.
func TileHouses(root Node) []string {
	ids := map[string]struct{}{}
	collectHouses(root, ids)
	return sortedIDs(ids)
}

// sharedTilesLocked returns copies of the owner's shared tiles that a
// member may be shown: neither hidden nor dismissed, sorted by home order.
// Plugin tiles are among them only when allowed(PluginTileGrant). Caller
// holds the home lock with the home screen loaded.
func (h *Hub) sharedTilesLocked(allowed func(string) bool) []*Widget {
	plugins := allowed != nil && allowed(PluginTileGrant)
	var out []*Widget
	for _, w := range h.home.store.Snapshot(homeKey).Widgets {
		if IsPluginTile(w.ID) && !plugins {
			continue
		}
		if h.sharedLocked(w) && !w.Hidden && !w.Dismissed && !w.PlacementOnly() && ValidID(SharedTilePrefix+w.ID) {
			out = append(out, w)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].HomeOrder() < out[j].HomeOrder() })
	return out
}

// SharedHomeMediaIDs returns the media ids on the owner's shared tiles:
// the only owner images a member may fetch. allowed is as for
// MemberHomeView; of a plugin's tile only the pictures in the member's
// copy count.
func (h *Hub) SharedHomeMediaIDs(allowed func(string) bool) []string {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if h.loadLocked() != nil {
		return nil
	}
	var ids []string
	for _, w := range h.sharedTilesLocked(allowed) {
		root := w.Root
		if IsPluginTile(w.ID) {
			root = PluginViewForMember(root, allowed)
		}
		ids = append(ids, MediaIDs(root)...)
	}
	return ids
}

// SharedHomeTiles lists the ids of the owner's shared tiles (for the
// owner's own listing).
func (h *Hub) SharedHomeTiles() []string {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if h.loadLocked() != nil {
		return nil
	}
	var ids []string
	for _, w := range h.home.store.Snapshot(homeKey).Widgets {
		if h.sharedLocked(w) {
			ids = append(ids, w.ID)
		}
	}
	return ids
}

// memberCopy is the view of shared owner tile w for a member whose
// granted entities allowed reports.
func memberCopy(w *Widget, allowed func(string) bool) *Widget {
	c := &Widget{
		ID: SharedTilePrefix + w.ID, Title: w.Title, Slot: HomeScope, Order: w.Order, Span: w.Span,
		UpdatedAt: w.UpdatedAt, SharedCopy: true,
	}
	if IsPluginTile(w.ID) {
		c.Detail, c.Root = w.Detail, PluginViewForMember(w.Root, allowed)
	} else {
		c.Root = ViewForMember(w.Root, allowed)
	}
	return c
}
