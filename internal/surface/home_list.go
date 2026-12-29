package surface

// Row actions on the home screen's lists (list_items.go): what the gateway
// needs of the hub to look an action up, write a finished local action
// into the stored tile, and tell clients a row's state.

// HomeListAction looks up an action as a row of a home tile's list offers
// it. shown are the row's flags as the overlay has them (nil: the tile's).
// code is empty when it is offered (see ListAction).
func (h *Hub) HomeListAction(widgetID, nodeID, itemID, actionID string, shown map[string]bool) (ListActionDecl, string) {
	w, ok := h.HomeWidget(widgetID)
	if !ok || w.PlacementOnly() || w.Hidden {
		return ListActionDecl{}, ItemCodeUnknownItem
	}
	return ListAction(w.Root, nodeID, itemID, actionID, shown)
}

// HomeListRow reports a row of a home tile's list as the tile has it.
func (h *Hub) HomeListRow(widgetID, nodeID, itemID string) ListRow {
	w, ok := h.HomeWidget(widgetID)
	if !ok {
		return ListRow{}
	}
	return ListRowOf(w.Root, nodeID, itemID)
}

// CommitHomeListItem writes a finished local action into the stored tile:
// a remove takes the row out, a set writes the flags. The tile is saved
// and keeps its content time, schedule and place. No widget.put is sent:
// clients are told with an item.state op that carries commit (the caller
// sends it). A tile, list or row that is gone is nothing to do.
func (h *Hub) CommitHomeListItem(widgetID, nodeID, itemID, effect string, flags map[string]bool) error {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return err
	}
	w, ok := h.home.store.widget(homeKey, widgetID)
	if !ok || w.PlacementOnly() {
		return nil
	}
	root, changed, err := applyListEffect(w.Root, nodeID, itemID, effect, flags)
	if err != nil || !changed {
		return err
	}
	w.Root = root
	if _, err := h.home.store.place(homeKey, w, false); err != nil {
		return err
	}
	if h.home.persister != nil {
		if err := h.home.persister.SaveHome(h.home.store.Snapshot(homeKey).Widgets); err != nil {
			return err
		}
	}
	if h.sharedLocked(w) && h.home.onShared != nil {
		h.home.onShared()
	}
	return nil
}

// EmitHomeItemState sends an item.state op for one row to the home
// clients and returns how many received it. state is called with the home
// lock held, so the state it reads is in step with the tiles sent before
// and after it; it must not call back into the hub's home methods.
func (h *Hub) EmitHomeItemState(widgetID, nodeID, itemID string, state func() ItemState) int {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if h.loadLocked() != nil || h.home.deliver == nil {
		return 0
	}
	st := state()
	st.WidgetID, st.NodeID, st.ItemID = "", "", ""
	op := &Op{
		Op: OpItemState, Rev: h.home.store.bumpRev(homeKey),
		WidgetID: widgetID, NodeID: nodeID, ItemID: itemID, State: &st,
	}
	return h.home.deliver(HomeChange{Paged: op, Legacy: op})
}
