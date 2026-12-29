package surface

import "fmt"

// The hub's operations on home pages: the live page list, moving tiles
// between pages, and adding, renaming, reordering and removing pages.
// Every change goes through the home store, so each op the clients get
// carries the next home revision, in the order it is applied.

// HomePagesPersister is implemented by a HomePersister that can also keep
// the page list. LoadHomePages returns nil when no list was ever saved
// (the home screen then has DefaultHomePage only). SaveHomePages writes the
// list and every tile together, in one transaction, because a page change
// can move tiles.
type HomePagesPersister interface {
	LoadHomePages() ([]Page, error)
	SaveHomePages(pages []Page, widgets []*Widget) error
}

// pagesLocked returns a copy of the page list (never empty).
func (h *Hub) pagesLocked() []Page {
	if len(h.home.pages) == 0 {
		return h.evaluatePagesLocked([]Page{DefaultHomePage})
	}
	return append([]Page(nil), h.home.pages...)
}

// HomePages returns the home screen's pages, in order (never empty).
func (h *Hub) HomePages() ([]Page, error) {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return []Page{DefaultHomePage}, err
	}
	return h.pagesLocked(), nil
}

// effectivePage is the id of the page w is on.
func effectivePage(w *Widget, pages []Page) string {
	if w.Page != "" && pageIndex(pages, w.Page) >= 0 {
		return w.Page
	}
	return pages[0].ID
}

// Placement says where a home tile goes. Zero fields keep what the tile has.
type Placement struct {
	ID string
	// Page is a page reference (resolvePage: id, number or name); "" keeps
	// the tile's page.
	Page string
	// Order is the tile's position within its page. nil keeps it, except
	// that a tile moved to another page goes to the end of that page.
	Order *int
	// Span is the tile's width in columns (1 to MaxHomeSpan); 0 keeps it.
	Span int
	// ByUser marks a gesture in a client (surface_place): Page must be a
	// page id, Order and Span are not used, and the tile goes to the end of
	// the target page.
	ByUser bool
	// Column is the column of a columns page a member dropped the tile in
	// (PlaceMemberHome only; the owner's drops go through ReorderHome).
	Column int
}

// PlaceHome moves a home tile without changing its content. A built-in
// tile id that has no home widget gets a placement-only entry, which tells
// clients that understand pages where to draw their own tile. Any other
// unknown id is an error, as is an unknown page. Placing a tile where it
// already is changes nothing and sends nothing (Result.Unchanged).
func (h *Hub) PlaceHome(p Placement) (*Result, error) {
	if !ValidID(p.ID) {
		return nil, verr("id", "must match [A-Za-z0-9][A-Za-z0-9_.-]{0,63}")
	}
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return nil, err
	}
	pages := h.pagesLocked()
	cur, exists := h.home.store.widget(homeKey, p.ID)
	if !exists && !IsHomeBuiltIn(p.ID) {
		return nil, fmt.Errorf("surface: no home tile %q; place moves a saved home tile or one of the built-in tiles (%v)", p.ID, HomeBuiltInTiles)
	}
	if !exists {
		cur = &Widget{ID: p.ID, Slot: HomeScope}
	}
	from := effectivePage(cur, pages)
	to := from
	switch {
	case p.ByUser:
		if pageIndex(pages, p.Page) < 0 {
			return nil, verr("page", "%q is not a page id; %s", p.Page, DescribePages(pages))
		}
		to = p.Page
	case p.Page != "":
		i, err := resolvePage(pages, p.Page)
		if err != nil {
			return nil, err
		}
		to = pages[i].ID
	}
	// Tiles that must take explicit orders first, so the moved tile fits
	// after them without a tie (endSlotsLocked).
	var renumber []*Widget
	var next *Widget
	var warnings []string
	if p.ByUser {
		// A gesture in a client is the user's own choice: it overrides
		// rules and later puts (home_rules_eval.go) until it is reset.
		set := PlaceValues{}
		if to != from {
			var orders []int
			orders, renumber = h.endSlotsLocked(to, map[string]bool{p.ID: true}, pages, 1)
			set.Page, set.Order = &to, &orders[0]
		}
		next = cur
		if !set.IsZero() {
			next = h.withOverridesLocked(cur, set, pages)
		}
	} else {
		wr := tileWrite{from: "put"}
		if to != from {
			wr.given.Page = &to
		}
		switch {
		case p.Order != nil:
			if *p.Order < -MaxHomeOrder || *p.Order > MaxHomeOrder {
				return nil, verr("order", "must be between -1000 and 1000")
			}
			order := *p.Order
			wr.given.Order = &order
		case to != from:
			var orders []int
			orders, renumber = h.endSlotsLocked(to, map[string]bool{p.ID: true}, pages, 1)
			wr.given.Order = &orders[0]
		}
		if p.Span != 0 {
			if p.Span < 1 || p.Span > MaxHomeSpan {
				return nil, verr("span", "is %d: a home tile is 1 to %d columns wide", p.Span, MaxHomeSpan)
			}
			span := p.Span
			wr.given.Span = &span
		}
		c := *cur
		next = &c
		var prev *Widget
		if exists {
			prev = cur
		}
		ev := evaluateTile(next, prev, wr, h.home.rules, pages)
		warnings = ev.warnings
	}
	if exists && sameTilePlace(next, cur, pages) {
		return &Result{Rev: h.home.store.Snapshot(homeKey).Rev, Unchanged: true, Warnings: warnings}, nil
	}
	if !exists && sameTilePlace(next, &Widget{ID: p.ID, Slot: HomeScope}, pages) {
		// Nothing to record: a built-in tile with no placement is already
		// on the first page at the client's own position and width.
		return &Result{Rev: h.home.store.Snapshot(homeKey).Rev, Unchanged: true, Warnings: warnings}, nil
	}

	before := h.homeWidgetsLocked()
	res := &Result{Warnings: warnings}
	ops, more := h.placeAllLocked(renumber)
	res.Warnings = append(res.Warnings, more...)
	op, err := h.home.store.place(homeKey, next, true)
	if err != nil {
		if len(ops) == 0 {
			return nil, err
		}
		res.Warnings = append(res.Warnings, fmt.Sprintf("tile %s could not be moved: %v", next.ID, err))
	} else {
		ops = append(ops, op)
	}
	res.Rev = h.home.store.Snapshot(homeKey).Rev
	if h.home.persister != nil {
		if err := h.home.persister.SaveHome(h.home.store.Snapshot(homeKey).Widgets); err != nil {
			res.Warnings = append(res.Warnings, "the change is shown but could not be saved, so it will be lost on restart: "+err.Error())
		}
	}
	for _, op := range ops {
		res.Delivered = h.emitLocked(op, before)
	}
	return res, nil
}

// placeAllLocked stores each tile's new place as its own op and returns
// the ops, in order. A tile that cannot be stored becomes a warning.
func (h *Hub) placeAllLocked(tiles []*Widget) ([]*Op, []string) {
	var ops []*Op
	var warnings []string
	for _, w := range tiles {
		keepOverriddenPlace(w)
		op, err := h.home.store.place(homeKey, w, true)
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("tile %s could not be moved: %v", w.ID, err))
			continue
		}
		ops = append(ops, op)
	}
	return ops, warnings
}

// SetHomePage adds, renames or moves a page. With ref "" it adds a page
// called name (its id derived from the name), at position number (1-based)
// or at the end when number is 0. With ref it renames that page to name
// and/or moves it to position number. It returns the page as it now is.
func (h *Hub) SetHomePage(ref, name string, number int) (Page, *Result, error) {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return Page{}, nil, err
	}
	return h.setHomePageLocked(ref, name, number)
}

// setHomePageLocked is SetHomePage with the home lock held and the home
// screen loaded.
func (h *Hub) setHomePageLocked(ref, name string, number int) (Page, *Result, error) {
	old := h.pagesLocked()
	next, page, err := changedPages(old, ref, name, number)
	if err != nil {
		return Page{}, nil, err
	}
	if samePages(old, next) {
		return page, &Result{Rev: h.home.store.Snapshot(homeKey).Rev}, nil
	}
	return page, h.commitPagesLocked(old, next, ""), nil
}

// changedPages is the page list old with a page added (ref "") or the page
// ref names renamed or moved, and that page as it then is.
func changedPages(old []Page, ref, name string, number int) ([]Page, Page, error) {
	next := append([]Page(nil), old...)

	if ref == "" {
		if len(old) >= MaxHomePages {
			return nil, Page{}, fmt.Errorf("surface: the home screen already has %d pages (the limit); remove one first", MaxHomePages)
		}
		clean, err := checkPageName(name)
		if err != nil {
			return nil, Page{}, err
		}
		if err := nameConflict(old, clean, ""); err != nil {
			return nil, Page{}, err
		}
		if number < 0 || number > len(old)+1 {
			return nil, Page{}, verr("number", "must be 1 to %d", len(old)+1)
		}
		page := Page{ID: pageIDFromName(clean, func(id string) bool { return pageIndex(old, id) >= 0 }), Name: clean}
		at := len(next)
		if number > 0 {
			at = number - 1
		}
		next = append(next[:at], append([]Page{page}, next[at:]...)...)
		return next, page, nil
	}

	i, err := resolvePage(old, ref)
	if err != nil {
		return nil, Page{}, err
	}
	if name == "" && number == 0 {
		return nil, Page{}, verr("name", "or number is required to change page %q", old[i].Name)
	}
	if name != "" {
		clean, err := checkPageName(name)
		if err != nil {
			return nil, Page{}, err
		}
		if err := nameConflict(old, clean, old[i].ID); err != nil {
			return nil, Page{}, err
		}
		next[i].Name = clean
	}
	if number != 0 {
		if number < 1 || number > len(old) {
			return nil, Page{}, verr("number", "must be 1 to %d", len(old))
		}
		next = movePage(next, i, number-1)
	}
	return next, next[pageIndex(next, old[i].ID)], nil
}

// RemoveHomePage removes a page. Its tiles move to the end of the first
// remaining page, in their order. The last page cannot be removed. It
// returns the removed page and how many tiles moved.
func (h *Hub) RemoveHomePage(ref string) (Page, int, *Result, error) {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return Page{}, 0, nil, err
	}
	old := h.pagesLocked()
	i, err := resolvePage(old, ref)
	if err != nil {
		return Page{}, 0, nil, err
	}
	if len(old) == 1 {
		return Page{}, 0, nil, fmt.Errorf("surface: %q is the only page; the last page cannot be removed", old[i].Name)
	}
	removed := old[i]
	next := append(append([]Page(nil), old[:i]...), old[i+1:]...)
	moved := 0
	for _, w := range h.home.store.Snapshot(homeKey).Widgets {
		if effectivePage(w, old) == removed.ID {
			moved++
		}
	}
	return removed, moved, h.commitPagesLocked(old, next, removed.ID), nil
}

func samePages(a, b []Page) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].ID != b[i].ID || a[i].Name != b[i].Name || !SamePageLayout(a[i].Base, b[i].Base) || !SamePageLayout(a[i].Layout, b[i].Layout) {
			return false
		}
	}
	return true
}

// commitPagesLocked replaces the page list old with next (removed is the
// id of a page that is gone, or ""), keeps every tile on its page, saves,
// and sends the ops: first a widget.put for each tile whose place changed,
// then the home.pages op, so a client never holds a tile whose page it
// does not know.
//
// Tiles with no page recorded are on the first page. When the first page
// changes while the old first page stays (a page added or moved to
// position 1), every tile keeps its page:
//   - a saved tile with no page recorded gets the old first page recorded;
//     that is storage only and sends nothing, since its page did not change;
//   - each of the client's built-in tiles that has no home widget gets a
//     placement-only entry on the old first page, at the client's default
//     order, sent before home.pages.
//
// Tiles of a removed page, and when the removed page was the first, the
// built-in tiles that had no home widget, go to the end of the first
// remaining page in their order (effective order, then id).
func (h *Hub) commitPagesLocked(old, next []Page, removed string) *Result {
	oldFirst, newFirst := old[0].ID, next[0].ID
	firstChanged := oldFirst != newFirst
	before := h.homeWidgetsLocked()
	res := &Result{}

	saved := map[string]bool{}
	var movers, pinned []*Widget
	for _, w := range h.home.store.Snapshot(homeKey).Widgets {
		saved[w.ID] = true
		switch on := effectivePage(w, old); {
		case on == removed:
			movers = append(movers, w)
		case w.Page == "" && firstChanged:
			w.Page = on
			if _, err := h.home.store.place(homeKey, w, false); err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("tile %s could not be kept on its page: %v", w.ID, err))
			}
		}
	}
	if firstChanged {
		for _, id := range HomeBuiltInTiles {
			if saved[id] {
				continue
			}
			w := &Widget{ID: id, Slot: HomeScope}
			if removed == oldFirst {
				movers = append(movers, w)
				continue
			}
			w.Page, w.Order = oldFirst, DefaultHomeOrder(id)
			pinned = append(pinned, w)
		}
	}
	next = h.evaluatePagesLocked(next)
	h.home.pages = next

	ops, warnings := h.placeAllLocked(pinned)
	res.Warnings = append(res.Warnings, warnings...)
	if len(movers) > 0 {
		sortByHomeOrder(movers)
		moving := map[string]bool{}
		for _, w := range movers {
			moving[w.ID] = true
		}
		orders, renumber := h.endSlotsLocked(newFirst, moving, next, len(movers))
		for i, w := range movers {
			w.Page, w.Order = newFirst, orders[i]
			// The page the user chose is gone, and so is their order on it.
			forgetOverrides(w, "page", "order")
		}
		more, warnings := h.placeAllLocked(append(renumber, movers...))
		ops = append(ops, more...)
		res.Warnings = append(res.Warnings, warnings...)
	}
	ops = append(ops, &Op{Op: OpHomePages, Rev: h.home.store.bumpRev(homeKey), Pages: append([]Page(nil), next...)})
	res.Rev = ops[len(ops)-1].Rev

	if h.home.persister != nil {
		err := fmt.Errorf("the gateway's home storage cannot keep pages")
		if pp, ok := h.home.persister.(HomePagesPersister); ok {
			err = pp.SaveHomePages(next, h.home.store.Snapshot(homeKey).Widgets)
		}
		if err != nil {
			res.Warnings = append(res.Warnings, "the change is shown but could not be saved, so it will be lost on restart: "+err.Error())
		}
	}
	for _, op := range ops {
		res.Delivered = h.emitLocked(op, before)
	}
	return res
}

// homeWidgetsLocked indexes the current home tiles by id.
func (h *Hub) homeWidgetsLocked() map[string]*Widget {
	out := map[string]*Widget{}
	for _, w := range h.home.store.Snapshot(homeKey).Widgets {
		out[w.ID] = w
	}
	return out
}

// place stores w as it is, with no validation of its scene: the caller
// only changes where an existing tile is, or records a placement-only
// entry (no scene). The content timestamp is kept. With bump the store's
// revision advances and the widget.put op to send is returned; without,
// the change is storage only and the op returned is nil.
func (s *Store) place(sessionKey string, w *Widget, bump bool) (*Op, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.state(sessionKey)
	if _, exists := st.widgets[w.ID]; !exists && len(st.widgets) >= s.lim.MaxWidgets {
		return nil, fmt.Errorf("surface: %d widgets are already pinned (limit); remove one first", len(st.widgets))
	}
	stored := *w
	st.widgets[w.ID] = &stored
	s.reindexActions(st)
	if !bump {
		s.saveLocked(sessionKey, st)
		return nil, nil
	}
	st.rev++
	s.saveLocked(sessionKey, st)
	out := stored
	return &Op{Op: OpWidgetPut, Rev: st.rev, Widget: &out, Restated: true}, nil
}

// bumpRev advances the revision for an op that is not a widget change
// (home.pages) and returns it.
func (s *Store) bumpRev(sessionKey string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.state(sessionKey)
	st.rev++
	return st.rev
}
