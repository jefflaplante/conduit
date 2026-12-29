package surface

import (
	"fmt"
	"sort"
	"strings"
)

// Plugin tiles on a member's home screen (docs/plugins.md, "Members'
// tiles"): the views of a plugin the member has of their own, drawn by the
// gateway from that member's instance, and the sheets opened from them.
//
// They are kept apart from everything else by where they are: in a store of
// their own, under the member's principal. The owner's tile of the same
// view is in the owner's home store and the member's own tiles (written by
// their Widget tool) in theirs, so no op, look-up or delivery of one can
// reach another. They are never saved: after a restart they are drawn again
// from the plugin, and there is nothing to purge.
//
// The id a client is sent is plugin.<plugin>.<view>, as on the owner's
// home screen: a connection is only ever sent its own person's. Wherever
// tiles of several people meet (the row action queue), the tile goes by
// MemberTileKey, which carries the principal.

// maxMemberPluginTiles bounds one member's plugin tiles and open sheets.
const maxMemberPluginTiles = 96

func newMemberPluginStore(lim Limits) *Store {
	lim.MaxWidgets = maxMemberPluginTiles
	return NewStore(lim, maxMemberHomesCached)
}

// MemberTileKey names member pid's tile id among everybody's. ':' is in no
// tile id, so a key is never the owner's tile or another member's.
func MemberTileKey(pid, id string) string { return pid + ":" + id }

// SplitTileKey takes a key apart; pid is "" for the owner's tile.
func SplitTileKey(key string) (pid, id string) {
	if p, rest, ok := strings.Cut(key, ":"); ok {
		return p, rest
	}
	return "", key
}

// MemberPluginWidget returns one of member pid's plugin tiles or sheets.
func (h *Hub) MemberPluginWidget(pid, id string) (*Widget, bool) {
	key, err := memberKey(pid)
	if err != nil {
		return nil, false
	}
	return h.members.plugins.widget(key, id)
}

// PutMemberPluginTile stores a drawing of member pid's plugin tile or sheet.
// Nothing is delivered: the caller sends the home when its drawing is done.
func (h *Hub) PutMemberPluginTile(pid, plugin string, w *Widget) error {
	key, err := memberKey(pid)
	if err != nil {
		return err
	}
	if w == nil {
		return verr("widget", "is required")
	}
	c := *w
	c.Slot, c.UpdatedAt, c.Page = HomeScope, "", ""
	c.Dismissed, c.Hidden, c.Shared, c.SharedCopy = false, false, false, false
	c.Refresh, c.Fields = nil, nil
	c.Detail, c.Column = CleanWidgetDetail(c.Detail), CleanWidgetColumn(c.Column)
	c.setSize(c.Size)
	op := &Op{Op: OpWidgetPut, PluginDraw: plugin, BuiltinOnly: true, Widget: &c}
	if plugin == "" {
		return fmt.Errorf("surface: no plugin draws this tile")
	}
	if err := checkPluginTileOp(op); err != nil {
		return err
	}
	h.members.mu.Lock()
	defer h.members.mu.Unlock()
	if h.members.gate != nil {
		if err := h.members.gate(key); err != nil {
			return err
		}
	}
	_, err = h.members.plugins.Apply(key, op)
	return err
}

// setSize puts the size a view gave on the tile as clients are sent it.
func (w *Widget) setSize(s *TileSize) {
	w.Width, w.MaxWidth, w.MaxHeight, w.Compact = "", 0, 0, ""
	if s != nil {
		w.Width, w.MaxWidth, w.MaxHeight, w.Compact = s.Width, s.MaxWidth, s.MaxHeight, s.Compact
	}
}

// SetBaseSize gives a member's tile, loaded from storage, its size limits
// (nil for none).
func (w *Widget) SetBaseSize(s *TileSize) {
	w.Size = s
	w.setSize(s)
}

// RemoveMemberPluginTile takes one plugin tile or sheet off member pid's
// home. Nothing is delivered.
func (h *Hub) RemoveMemberPluginTile(pid, id string) {
	key, err := memberKey(pid)
	if err != nil {
		return
	}
	if plugin, _, ok := ParsePluginTileID(id); ok {
		h.members.mu.Lock()
		defer h.members.mu.Unlock()
		if _, there := h.members.plugins.widget(key, id); there {
			_, _ = h.members.plugins.Apply(key, &Op{Op: OpWidgetRemove, WidgetID: id, PluginDraw: plugin})
		}
	}
}

// DropMemberPluginTiles forgets all of member pid's plugin tiles.
func (h *Hub) DropMemberPluginTiles(pid string) {
	if key, err := memberKey(pid); err == nil {
		h.members.mu.Lock()
		h.members.plugins.Drop(key)
		h.members.mu.Unlock()
	}
}

// MemberPluginTiles lists the ids of member pid's plugin tiles, sheets left
// out.
func (h *Hub) MemberPluginTiles(pid string) []string {
	var ids []string
	for _, w := range h.memberPluginWidgets(pid) {
		ids = append(ids, w.ID)
	}
	return ids
}

// memberPluginWidgets are member pid's plugin tiles in order, no sheets.
func (h *Hub) memberPluginWidgets(pid string) []*Widget {
	key, err := memberKey(pid)
	if err != nil {
		return nil
	}
	var out []*Widget
	for _, w := range h.members.plugins.Snapshot(key).Widgets {
		if !IsPluginSheet(w.ID) {
			out = append(out, w)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].HomeOrder() < out[j].HomeOrder() })
	return out
}

// MemberPluginView is w, one of the member's plugin tiles or sheets, as
// their clients are sent it: a home device or camera they were not granted
// reads "Unavailable", and nothing publishes to MQTT.
func MemberPluginView(w *Widget, allowed func(string) bool) *Widget {
	c := *w
	c.Root = ViewForMember(w.Root, allowed)
	return &c
}

// memberTileStore is the store that holds member key's tile id: the plugin
// tiles for a plugin tile's id, else the member's own.
func (h *Hub) memberTileStore(id string) *Store {
	if IsPluginTile(id) {
		return h.members.plugins
	}
	return h.members.store
}

// MemberListAction is HomeListAction for a tile on member pid's own home:
// a plugin tile, a sheet, or a tile of their own.
func (h *Hub) MemberListAction(pid, widgetID, nodeID, itemID, actionID string, shown map[string]bool) (ListActionDecl, string) {
	key, err := memberKey(pid)
	if err != nil {
		return ListActionDecl{}, ItemCodeUnknownItem
	}
	w, ok := h.memberTileStore(widgetID).widget(key, widgetID)
	if !ok || w.Hidden || w.Dismissed || w.Root == nil {
		return ListActionDecl{}, ItemCodeUnknownItem
	}
	return ListAction(w.Root, nodeID, itemID, actionID, shown)
}

// CommitMemberListItem is CommitHomeListItem for a tile on member pid's own
// home. Nothing is delivered.
func (h *Hub) CommitMemberListItem(pid, widgetID, nodeID, itemID, effect string, flags map[string]bool) error {
	key, err := memberKey(pid)
	if err != nil {
		return err
	}
	h.members.mu.Lock()
	defer h.members.mu.Unlock()
	store := h.memberTileStore(widgetID)
	w, ok := store.widget(key, widgetID)
	if !ok || w.Root == nil {
		return nil
	}
	root, changed, err := applyListEffect(w.Root, nodeID, itemID, effect, flags)
	if err != nil || !changed {
		return err
	}
	w.Root = root
	_, err = store.place(key, w, false)
	return err
}

// dismissMemberPluginTile closes a plugin tile until its content changes,
// as the owner's is.
func (h *Hub) dismissMemberPluginTile(key, id string) (*Result, error) {
	h.members.mu.Lock()
	w, ok := h.members.plugins.widget(key, id)
	if !ok || IsPluginSheet(id) {
		h.members.mu.Unlock()
		return nil, fmt.Errorf("surface: no home tile %q", id)
	}
	w.Dismissed = true
	_, err := h.members.plugins.place(key, w, false)
	deliver := h.members.deliver
	h.members.mu.Unlock()
	if err != nil {
		return nil, err
	}
	res := &Result{}
	if deliver != nil {
		res.Delivered = deliver(key)
	}
	return res, nil
}

// MemberPluginMediaIDs returns the images on every member's plugin tiles
// and open sheets, which the media sweep keeps.
func (h *Hub) MemberPluginMediaIDs() []string {
	s := h.members.plugins
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for _, st := range s.sessions {
		for _, w := range st.widgets {
			ids = append(ids, MediaIDs(w.Root)...)
		}
	}
	return ids
}
