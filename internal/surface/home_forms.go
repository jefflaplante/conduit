package surface

// Two forms of every home op. Clients that declared the pages capability
// (surface.home.pages.v1) are told each tile's page and the page list;
// every other home client gets exactly the frames it got before pages
// existed. Both forms share one revision sequence, so neither kind of
// client sees a gap: where an older client must not see an op (the page
// list changed, or a placement-only entry was added, moved or removed), it
// is sent a home snapshot at that op's revision instead.

// HomeChange is one applied home op in the form each kind of client takes.
type HomeChange struct {
	// Paged is for clients that understand pages: snapshots carry the page
	// list and every widget names its page.
	Paged *Op
	// Legacy is for the others: no page list, no page on widgets, no
	// placement-only entries, never a home.pages op.
	Legacy *Op
}

// emitLocked sends one applied op to the home clients and returns how many
// received it. before is the home screen as it was before the op.
func (h *Hub) emitLocked(op *Op, before map[string]*Widget) int {
	h.noteSharedLocked(op, before)
	if h.home.deliver == nil {
		return 0
	}
	return h.home.deliver(h.changeLocked(op, before))
}

// changeLocked builds both forms of op.
func (h *Hub) changeLocked(op *Op, before map[string]*Widget) HomeChange {
	pages := h.pagesLocked()
	ch := HomeChange{Paged: pagedOp(op, pages), Legacy: legacyOp(op)}
	hiddenFromLegacy := op.Op == OpHomePages ||
		(op.Op == OpWidgetPut && op.Widget.PlacementOnly()) ||
		(op.Op == OpWidgetRemove && before[op.WidgetID].PlacementOnly())
	if hiddenFromLegacy {
		snap := legacyOp(withoutSheets(h.home.store.Snapshot(homeKey)))
		snap.Rev = op.Rev
		ch.Legacy = snap
	}
	return ch
}

// HomeSnapshotFor returns the whole home screen as a snapshot op in the
// form a client takes: paged for clients that understand pages.
func (h *Hub) HomeSnapshotFor(paged bool) (*Op, error) {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		if paged {
			return &Op{Op: OpSnapshot, Pages: []Page{DefaultHomePage}}, err
		}
		return &Op{Op: OpSnapshot}, err
	}
	snap := withoutSheets(h.home.store.Snapshot(homeKey))
	if paged {
		return pagedOp(snap, h.pagesLocked()), nil
	}
	return legacyOp(snap), nil
}

// pagedOp is op with every widget naming its page and, for a snapshot, the
// page list.
func pagedOp(op *Op, pages []Page) *Op {
	out := *op
	switch op.Op {
	case OpSnapshot:
		out.Pages = append([]Page(nil), pages...)
		out.Widgets = make([]*Widget, 0, len(op.Widgets))
		for _, w := range op.Widgets {
			c := *w
			c.Page = effectivePage(w, pages)
			out.Widgets = append(out.Widgets, &c)
		}
		if len(out.Widgets) == 0 {
			out.Widgets = nil
		}
	case OpWidgetPut:
		if op.Widget != nil {
			c := *op.Widget
			c.Page = effectivePage(op.Widget, pages)
			out.Widget = &c
		}
	}
	return &out
}

// legacyOp is op as a client that does not know pages takes it: no page
// on widgets, no page list, and no placement-only entries in a snapshot.
func legacyOp(op *Op) *Op {
	out := *op
	out.Pages = nil
	switch op.Op {
	case OpSnapshot:
		out.Widgets = nil
		for _, w := range op.Widgets {
			if w.PlacementOnly() {
				continue
			}
			c := *w
			c.Page = ""
			out.Widgets = append(out.Widgets, &c)
		}
	case OpWidgetPut:
		if op.Widget != nil {
			c := *op.Widget
			c.Page = ""
			out.Widget = &c
		}
	}
	return &out
}
