package surface

import (
	"fmt"
	"sort"
)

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
		return []Page{DefaultHomePage}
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

// DefaultHomeOrder is where a client sorts a home tile that has no stored
// order (Order 0): the built-in tiles at 10, 20, 30, 40 and 50 in the order
// of HomeBuiltInTiles, any other tile at MaxHomeOrder.
func DefaultHomeOrder(id string) int {
	for i, b := range HomeBuiltInTiles {
		if b == id {
			return (i + 1) * 10
		}
	}
	return MaxHomeOrder
}

// MaxHomeOrder is the highest order a home tile may have.
const MaxHomeOrder = 1000

// effectiveOrder is the order a client sorts w by.
func effectiveOrder(w *Widget) int {
	if w.Order != 0 {
		return w.Order
	}
	return DefaultHomeOrder(w.ID)
}

// endOfPageLocked is the order that puts a tile after every tile on pageID
// (the tiles in except are left out), counting a tile with no stored order
// at the position the client gives it (DefaultHomeOrder). On the first page
// the client's built-in tiles that have no home widget count too, since
// that is where the client draws them. The result is capped at
// MaxHomeOrder, so behind a tile with no stored order (other than a
// built-in one) a moved tile ties with it at MaxHomeOrder.
func (h *Hub) endOfPageLocked(pageID string, except map[string]bool, pages []Page) int {
	highest := 0
	saved := map[string]bool{}
	for _, w := range h.home.store.Snapshot(homeKey).Widgets {
		saved[w.ID] = true
		if !except[w.ID] && effectivePage(w, pages) == pageID {
			if o := effectiveOrder(w); o > highest {
				highest = o
			}
		}
	}
	if pageID == pages[0].ID {
		for _, id := range HomeBuiltInTiles {
			if !saved[id] && !except[id] {
				if o := DefaultHomeOrder(id); o > highest {
					highest = o
				}
			}
		}
	}
	if highest >= MaxHomeOrder {
		return MaxHomeOrder
	}
	return highest + 1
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
	next := &Widget{ID: p.ID, Slot: HomeScope}
	if exists {
		c := *cur
		next = &c
	}
	from := effectivePage(next, pages)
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
	if to != from {
		next.Page = to
	}
	switch {
	case p.ByUser:
		if to != from {
			next.Order = h.endOfPageLocked(to, map[string]bool{p.ID: true}, pages)
		}
	case p.Order != nil:
		if *p.Order < -1000 || *p.Order > 1000 {
			return nil, verr("order", "must be between -1000 and 1000")
		}
		next.Order = *p.Order
	case to != from:
		next.Order = h.endOfPageLocked(to, map[string]bool{p.ID: true}, pages)
	}
	if !p.ByUser && p.Span != 0 {
		if p.Span < 1 || p.Span > MaxHomeSpan {
			return nil, verr("span", "is %d: a home tile is 1 to %d columns wide", p.Span, MaxHomeSpan)
		}
		next.Span = p.Span
	}
	if exists && next.Page == cur.Page && next.Order == cur.Order && next.Span == cur.Span {
		return &Result{Rev: h.home.store.Snapshot(homeKey).Rev, Unchanged: true}, nil
	}
	if !exists && to == from && next.Order == 0 && next.Span == 0 {
		// Nothing to record: a built-in tile with no placement is already
		// on the first page at the client's own position and width.
		return &Result{Rev: h.home.store.Snapshot(homeKey).Rev, Unchanged: true}, nil
	}

	before := h.homeWidgetsLocked()
	op, err := h.home.store.place(homeKey, next, true)
	if err != nil {
		return nil, err
	}
	res := &Result{Rev: op.Rev}
	if h.home.persister != nil {
		if err := h.home.persister.SaveHome(h.home.store.Snapshot(homeKey).Widgets); err != nil {
			res.Warnings = append(res.Warnings, "the change is shown but could not be saved, so it will be lost on restart: "+err.Error())
		}
	}
	res.Delivered = h.emitLocked(op, before)
	return res, nil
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
	old := h.pagesLocked()
	next := append([]Page(nil), old...)

	if ref == "" {
		if len(old) >= MaxHomePages {
			return Page{}, nil, fmt.Errorf("surface: the home screen already has %d pages (the limit); remove one first", MaxHomePages)
		}
		clean, err := checkPageName(name)
		if err != nil {
			return Page{}, nil, err
		}
		if nameTaken(old, clean, "") {
			return Page{}, nil, verr("name", "%q is already a page name; %s", clean, DescribePages(old))
		}
		if number < 0 || number > len(old)+1 {
			return Page{}, nil, verr("number", "must be 1 to %d", len(old)+1)
		}
		page := Page{ID: pageIDFromName(clean, func(id string) bool { return pageIndex(old, id) >= 0 }), Name: clean}
		at := len(next)
		if number > 0 {
			at = number - 1
		}
		next = append(next[:at], append([]Page{page}, next[at:]...)...)
		res := h.commitPagesLocked(old, next, "")
		return page, res, nil
	}

	i, err := resolvePage(old, ref)
	if err != nil {
		return Page{}, nil, err
	}
	if name == "" && number == 0 {
		return Page{}, nil, verr("name", "or number is required to change page %q", old[i].Name)
	}
	if name != "" {
		clean, err := checkPageName(name)
		if err != nil {
			return Page{}, nil, err
		}
		if nameTaken(old, clean, old[i].ID) {
			return Page{}, nil, verr("name", "%q is already a page name; %s", clean, DescribePages(old))
		}
		next[i].Name = clean
	}
	if number != 0 {
		if number < 1 || number > len(old) {
			return Page{}, nil, verr("number", "must be 1 to %d", len(old))
		}
		next = movePage(next, i, number-1)
	}
	page := next[pageIndex(next, old[i].ID)]
	if samePages(old, next) {
		return page, &Result{Rev: h.home.store.Snapshot(homeKey).Rev}, nil
	}
	return page, h.commitPagesLocked(old, next, ""), nil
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
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// commitPagesLocked replaces the page list old with next (removed is the
// id of a page that is gone, or ""), keeps every tile on its page, saves,
// and sends the ops: first a widget.put for each tile that moved, then the
// home.pages op, so a client never holds a tile whose page it does not
// know.
//
// Tiles with no page recorded are on the first page. When the first page
// changes (a page added or moved to position 1), such tiles are recorded
// on the page they were on, so they do not follow the new first page;
// that is storage only and sends nothing, since their page did not change.
// Tiles of a removed page go to the end of the first remaining page.
func (h *Hub) commitPagesLocked(old, next []Page, removed string) *Result {
	oldFirst, newFirst := old[0].ID, next[0].ID
	before := h.homeWidgetsLocked()
	tiles := h.home.store.Snapshot(homeKey).Widgets
	var movers []*Widget
	for _, w := range tiles {
		switch on := effectivePage(w, old); {
		case on == removed:
			movers = append(movers, w)
		case w.Page == "" && oldFirst != newFirst:
			w.Page = on
			// The tile's place is unchanged: no revision, no op.
			if _, err := h.home.store.place(homeKey, w, false); err != nil {
				continue
			}
		}
	}
	h.home.pages = next

	res := &Result{}
	var ops []*Op
	if len(movers) > 0 {
		sort.SliceStable(movers, func(i, j int) bool {
			if movers[i].Order != movers[j].Order {
				return movers[i].Order < movers[j].Order
			}
			return movers[i].ID < movers[j].ID
		})
		moving := map[string]bool{}
		for _, w := range movers {
			moving[w.ID] = true
		}
		order := h.endOfPageLocked(newFirst, moving, next)
		for _, w := range movers {
			w.Page = newFirst
			w.Order = order
			if order < MaxHomeOrder {
				order++
			}
			op, err := h.home.store.place(homeKey, w, true)
			if err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("tile %s could not be moved: %v", w.ID, err))
				continue
			}
			ops = append(ops, op)
		}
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
	return &Op{Op: OpWidgetPut, Rev: st.rev, Widget: &out}, nil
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
