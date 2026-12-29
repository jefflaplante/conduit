package surface

import (
	"fmt"
	"strings"
	"sync"

	"conduit/internal/principal"
)

// Household members' own home screens (multi-user design 7, phase 4).
// Each member with home on has a home screen of their own, separate from
// the owner's: one Store keyed by the member's principal id, saved by the
// gateway in surface_home_widgets with that principal (MemberHomePersister
// is a plain Persister: the store loads a member's tiles on first use and
// writes them after every op, so an evicted member's home is read again,
// never lost).
//
// A member's home is simpler than the owner's: pages
// (home_member_pages.go), page layouts, rules, tile sizes and refresh
// schedules (home_member_layout.go) and saved views (views_member.go) of
// their own. Scenes are validated against the built-in node types only. The owner's shared
// tiles are added to what a member is shown (MemberHomeView), read-only;
// a member's own tile ids may not start with SharedTilePrefix.
//
// Delivery is always a whole snapshot (MemberHomeDeliverer): a member's
// home mixes the member's tiles with views of the owner's, which change
// independently, and it is small.

// maxMemberHomesCached bounds the member homes kept in memory; others are
// read again from the persister when next used.
const maxMemberHomesCached = 64

// MemberHomeDeliverer sends member principalID's home screen to their
// clients and returns how many were sent it. It is called with no hub lock
// held and may call back into the hub.
type MemberHomeDeliverer func(principalID string) int

type memberHomes struct {
	mu      sync.Mutex // serializes ops, so deliveries follow the store's order
	store   *Store
	plugins *Store // plugin tiles (home_member_plugins.go)
	deliver MemberHomeDeliverer
	noted   func(pid string, op *Op) // SetMemberHomeOpNotifier
	// gate, when set, is asked before every write: the member may still
	// have a home (the gateway checks its registry).
	gate func(pid string) error
	// extras and refreshCheck: SetMemberHomeExtras.
	extras       func(pid string) error
	refreshCheck MemberRefreshCheck
	// layouts are the pages and places (home_member_pages.go).
	layouts    map[string]*MemberLayout
	layoutDisk MemberLayoutPersister
	sees       func(pid string) func(string) bool
	views      memberViews // views_member.go
}

// SetMemberHomeGate installs the check every write to a member's home
// passes first (the member may act and has home on).
func (h *Hub) SetMemberHomeGate(fn func(pid string) error) {
	h.members.mu.Lock()
	h.members.gate = fn
	h.members.mu.Unlock()
}

// SetMemberHomePersister installs the storage behind members' homes.
func (h *Hub) SetMemberHomePersister(p Persister) { h.members.store.SetPersister(p) }

// SetMemberHomeDeliverer installs the delivery of members' homes.
func (h *Hub) SetMemberHomeDeliverer(d MemberHomeDeliverer) {
	h.members.mu.Lock()
	h.members.deliver = d
	h.members.mu.Unlock()
}

// memberKey checks that pid is a member principal: a member home can never
// be the owner's or the system's.
func memberKey(pid string) (string, error) {
	if _, err := principal.Member(pid); err != nil {
		return "", fmt.Errorf("surface: %q has no member home", pid)
	}
	return pid, nil
}

// ApplyMemberHome validates, applies, saves and delivers one op on member
// pid's own home screen: widget put, patch, remove or clear.
func (h *Hub) ApplyMemberHome(pid string, op *Op) (*Result, error) {
	key, err := memberKey(pid)
	if err != nil {
		return nil, err
	}
	if op == nil {
		return nil, fmt.Errorf("surface: nil op")
	}
	switch op.Op {
	case OpWidgetPut, OpWidgetPatch, OpWidgetRemove, OpWidgetClear:
	default:
		return nil, fmt.Errorf("surface: %q does not apply to the home screen", op.Op)
	}
	if op.Op != OpWidgetPut && strings.HasPrefix(op.WidgetID, SharedTilePrefix) {
		return nil, verr("widget_id", "%q is a tile the owner shares with you: it is read-only", op.WidgetID)
	}
	h.members.mu.Lock()
	res, err := h.applyMemberLocked(key, op)
	deliver, noted := h.members.deliver, h.members.noted
	h.members.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if noted != nil {
		noted(key, op)
	}
	if deliver != nil {
		res.Delivered = deliver(key)
	}
	return res, nil
}

// applyMemberLocked is ApplyMemberHome with members.mu held; nobody is told.
func (h *Hub) applyMemberLocked(key string, op *Op) (*Result, error) {
	op.BuiltinOnly = true
	if h.members.gate != nil {
		if err := h.members.gate(key); err != nil {
			return nil, err
		}
	}
	res := &Result{}
	var gone []string
	switch op.Op {
	case OpWidgetPut:
		if op.Widget == nil {
			return nil, verr("widget", "is required")
		}
		given := *op.Widget
		was, _ := h.members.store.widget(key, given.ID)
		warnings, err := h.memberPutLocked(key, op, &given)
		if err != nil {
			return nil, err
		}
		res.Warnings = warnings
		stats, err := h.members.store.Apply(key, op)
		if err != nil {
			return nil, err
		}
		if stats != nil {
			res.Nodes, res.Actions = stats.Nodes, stats.Actions
		}
		res.Rev = op.Rev
		w, err := h.notePutLocked(key, &given, was)
		if err != nil {
			w = err.Error()
		}
		if w != "" {
			res.Warnings = append(res.Warnings, w)
		}
		return res, nil
	case OpWidgetRemove:
		gone = []string{op.WidgetID}
	case OpWidgetClear:
		for _, w := range h.members.store.Snapshot(key).Widgets {
			gone = append(gone, w.ID)
		}
	}
	stats, err := h.members.store.Apply(key, op)
	if err != nil {
		return nil, err
	}
	if w, ok := h.members.store.widget(key, op.WidgetID); ok && w.Dismissed && op.Op == OpWidgetPatch {
		w.Dismissed = false // a change shows it again
		if _, err := h.members.store.place(key, w, false); err != nil {
			return nil, err
		}
	}
	if len(gone) > 0 {
		h.forgetPlacesLocked(key, gone)
	}
	res.Rev = op.Rev
	if stats != nil {
		res.Nodes, res.Actions = stats.Nodes, stats.Actions
	}
	return res, nil
}

// SetMemberHomeOpNotifier installs a callback told each op applied to a
// member's own tiles, before the home is sent. Called with no lock held.
func (h *Hub) SetMemberHomeOpNotifier(f func(pid string, op *Op)) {
	h.members.mu.Lock()
	h.members.noted = f
	h.members.mu.Unlock()
}

// memberPutLocked checks and completes a put on a member's home. given is
// the put as asked for, with its page reference made a page id. It
// returns what was changed about a size.
func (h *Hub) memberPutLocked(key string, op *Op, given *Widget) ([]string, error) {
	w := *op.Widget
	switch {
	case strings.HasPrefix(w.ID, SharedTilePrefix):
		return nil, verr("widget.id", "must not start with %q (reserved for tiles the owner shares)", SharedTilePrefix)
	case IsPluginTile(w.ID):
		return nil, verr("widget.id", "must not start with %q (the gateway draws those from your plugins)", PluginTilePrefix)
	case w.Span < 0 || w.Span > MaxHomeSpan:
		return nil, verr("widget.span", "is %d: a home tile is 1 to %d columns wide", w.Span, MaxHomeSpan)
	}
	prev, _ := h.members.store.widget(key, w.ID)
	if prev != nil {
		if w.Order == 0 {
			w.Order = prev.Order
		}
		if w.Span == 0 {
			w.Span = prev.Span
		}
	}
	if w.Page != "" {
		l, err := h.memberLayoutLocked(key)
		if err != nil {
			return nil, err
		}
		i, err := resolvePage(l.Pages, w.Page)
		if err != nil {
			return nil, err
		}
		w.Page = l.Pages[i].ID
		given.Page = w.Page
	} else if prev != nil {
		w.Page = prev.Page
	}
	fields, err := tileFieldsFor(w.Fields, prev, w.Root)
	if err != nil {
		return nil, err
	}
	w.Fields = fields
	if !op.Size.Empty() {
		if err := h.extrasLocked(key); err != nil {
			return nil, err
		}
	}
	size, warnings := MergeSize(baseSize(prev), op.Size)
	setBaseSize(&w, size)
	setEffectiveSize(&w, size)
	if w.Refresh, err = h.memberRefreshLocked(key, &w, prev); err != nil {
		return nil, err
	}
	w.Slot, w.UpdatedAt = HomeScope, ""
	w.Dismissed, w.Shared, w.SharedCopy = false, false, false
	w.Overridden = nil
	op.Widget = &w
	return warnings, nil
}

// MemberHomeWidget returns one of member pid's own tiles.
func (h *Hub) MemberHomeWidget(pid, id string) (*Widget, bool) {
	key, err := memberKey(pid)
	if err != nil {
		return nil, false
	}
	return h.members.store.widget(key, id)
}

// MemberHomeHasAction reports whether actionID is on one of member pid's
// own tiles. Actions on shared tiles do not count: they are read-only.
func (h *Hub) MemberHomeHasAction(pid, actionID string) bool {
	key, err := memberKey(pid)
	if err != nil {
		return false
	}
	return h.members.store.HasAction(key, actionID) || h.members.plugins.HasAction(key, actionID)
}

// DismissMemberHome closes one of member pid's own tiles on their behalf.
// One that refreshes is kept out of sight until its next change, as on the
// owner's home; any other is removed. A shared tile cannot be
// dismissed at the gateway: the client hides it locally.
func (h *Hub) DismissMemberHome(pid, id string) (*Result, error) {
	if key, err := memberKey(pid); err == nil && IsPluginTile(id) {
		if _, ok := h.members.plugins.widget(key, id); ok {
			return h.dismissMemberPluginTile(key, id)
		}
	}
	w, ok := h.MemberHomeWidget(pid, id)
	if !ok {
		return nil, fmt.Errorf("surface: no home tile %q", id)
	}
	if scheduled(w) {
		return h.hideMemberTile(pid, id)
	}
	return h.ApplyMemberHome(pid, &Op{Op: OpWidgetRemove, WidgetID: id})
}

// hideMemberTile marks a tile that refreshes as closed.
func (h *Hub) hideMemberTile(pid, id string) (*Result, error) {
	h.members.mu.Lock()
	err := func() error {
		if h.members.gate != nil {
			if err := h.members.gate(pid); err != nil {
				return err
			}
		}
		w, ok := h.members.store.widget(pid, id)
		if !ok {
			return errNoMemberTile(id)
		}
		w.Dismissed = true
		_, err := h.members.store.place(pid, w, false)
		return err
	}()
	deliver := h.members.deliver
	h.members.mu.Unlock()
	if err != nil {
		return nil, err
	}
	res := &Result{}
	if deliver != nil {
		res.Delivered = deliver(pid)
	}
	return res, nil
}

// CheckMemberHome ticks or unticks a checklist item on one of member
// pid's own tiles.
func (h *Hub) CheckMemberHome(pid, widgetID, itemID string, done bool) (*Result, bool, error) {
	w, ok := h.MemberHomeWidget(pid, widgetID)
	if !ok {
		return nil, false, fmt.Errorf("surface: no home tile %q", widgetID)
	}
	root, err := deepCloneNode(w.Root)
	if err != nil {
		return nil, false, err
	}
	found, changed := setChecked(root, itemID, done, 0)
	if !found {
		return nil, false, fmt.Errorf("surface: tile %q has no checklist item %q", widgetID, itemID)
	}
	if !changed {
		return &Result{}, false, nil
	}
	next := Widget{ID: w.ID, Title: w.Title, Hidden: w.Hidden, Root: root} // its place is kept
	res, err := h.ApplyMemberHome(pid, &Op{Op: OpWidgetPut, Widget: &next})
	return res, err == nil, err
}

// MemberHomeView is member pid's home screen as one snapshot op: their own
// tiles, their plugin tiles, then the owner's shared tiles as the member may see them
// (memberCopy: entity nodes filtered by allowed, which may be nil to
// refuse every entity; it is also asked CameraGrant and PluginTileGrant), with the member's pages and each
// tile's page. Rev is left 0 for the caller to set.
func (h *Hub) MemberHomeView(pid string, allowed func(entity string) bool) (*Op, error) {
	key, err := memberKey(pid)
	if err != nil {
		return nil, err
	}
	op, err := h.memberHomeRaw(key, allowed)
	shown := op.Widgets[:0]
	for _, w := range op.Widgets {
		if !w.Dismissed {
			shown = append(shown, w)
		}
	}
	op.Widgets = shown
	h.layMemberHome(key, op)
	return op, err
}

// memberHomeRaw is MemberHomeView before the member's layout, with the
// member's own tiles that they closed until the next refresh.
func (h *Hub) memberHomeRaw(key string, allowed func(entity string) bool) (*Op, error) {
	own := h.members.store.Snapshot(key).Widgets
	h.home.mu.Lock()
	loadErr := h.loadLocked()
	var shared []*Widget
	if loadErr == nil {
		for _, w := range h.sharedTilesLocked(allowed) {
			shared = append(shared, memberCopy(w, allowed))
		}
	}
	h.home.mu.Unlock()
	op := &Op{Op: OpSnapshot}
	drawn := map[string]bool{}
	for _, w := range h.memberPluginWidgets(key) {
		drawn[w.ID] = true
		if !w.Dismissed {
			op.Widgets = append(op.Widgets, MemberPluginView(w, allowed))
		}
	}
	for _, w := range own {
		if drawn[w.ID] {
			continue // written before plugin.* was the gateway's
		}
		c := *w
		c.Refresh, c.Fields = nil, nil
		op.Widgets = append(op.Widgets, &c)
	}
	op.Widgets = append(op.Widgets, shared...)
	return op, loadErr
}

// MemberHomeRefs returns what member pid's home screen names, as allowed
// lets them see it: the entity ids on entity nodes (commandable) and the
// `source` references (state only) of visible tiles, own and shared. The
// ids of own tiles are returned as the member's scenes name them; the
// caller still filters them by grants.
func (h *Hub) MemberHomeRefs(pid string, allowed func(entity string) bool) (entityIDs []string, refs SourceRefs) {
	view, err := h.MemberHomeView(pid, allowed)
	if err != nil && view == nil {
		return nil, SourceRefs{}
	}
	ents, srcs, sparks := map[string]struct{}{}, map[string]struct{}{}, map[string]struct{}{}
	for _, w := range view.Widgets {
		if w.Hidden || w.Dismissed {
			continue
		}
		collectEntities(w.Root, ents)
		collectSources(w.Root, srcs, sparks)
	}
	return sortedIDs(ents), SourceRefs{IDs: sortedIDs(srcs), SparkState: sortedIDs(sparks)}
}

// MemberHomeMediaIDs returns the media ids on member pid's own tiles.
func (h *Hub) MemberHomeMediaIDs(pid string) []string {
	key, err := memberKey(pid)
	if err != nil {
		return nil
	}
	var ids []string
	for _, w := range h.members.store.Snapshot(key).Widgets {
		ids = append(ids, MediaIDs(w.Root)...)
	}
	return ids
}
