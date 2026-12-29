package surface

import (
	"fmt"
	"sort"
	"strings"
)

// Pages of a member's home screen, and where its tiles go. A member's home
// holds tiles from three places (their own, their plugins', the owner's
// shared ones) and only their own tiles are theirs to write, so the
// arrangement is kept beside the tiles: one MemberLayout per member with
// the page list and a place for each tile that was moved. It is laid over
// the tiles when the home is shown (MemberHomeView), so moving a shared
// tile changes nothing for the owner or for another member.
//
// A tile nobody moved is where it was put (its own Page and Order), and one
// with no page is on the member's main page, whatever number that page has.

// MemberPlace is where a member's tile goes. Zero fields keep the tile's own.
type MemberPlace struct {
	Page  string `json:"page,omitempty"`
	Order int    `json:"order,omitempty"`
	Span  int    `json:"span,omitempty"`
	// ByUser: the member dragged it there, so a later put that names a
	// page or an order does not move it. A place or a reset does.
	ByUser bool `json:"by_user,omitempty"`
	// OrderByUser: only the order is their choice (they arranged the page
	// the tile was on). Column is always theirs.
	OrderByUser bool `json:"order_by_user,omitempty"`
	Column      int  `json:"column,omitempty"`
}

// MemberLayout is how one member's home is arranged.
type MemberLayout struct {
	Pages []Page `json:"pages,omitempty"`
	// Main is the page of tiles that name none; "" is the first page.
	Main   string                 `json:"main,omitempty"`
	Places map[string]MemberPlace `json:"places,omitempty"`
	// Layouts (by page id) and Rules: home_member_layout.go.
	Layouts map[string]*PageLayout `json:"layouts,omitempty"`
	Rules   []HomeRule             `json:"rules,omitempty"`
}

// MemberLayoutPersister keeps members' layouts. LoadMemberLayout returns
// nil for a member who never changed theirs.
type MemberLayoutPersister interface {
	LoadMemberLayout(pid string) (*MemberLayout, error)
	SaveMemberLayout(pid string, l *MemberLayout) error
}

// maxMemberPlaces bounds the places one member's layout keeps. Beyond it
// the places of tiles that are gone are dropped.
const maxMemberPlaces = 256

// SetMemberLayoutPersister installs the storage behind members' layouts.
func (h *Hub) SetMemberLayoutPersister(p MemberLayoutPersister) {
	h.members.mu.Lock()
	h.members.layouts, h.members.layoutDisk = nil, p
	h.members.mu.Unlock()
}

// SetMemberSees installs the look-up of what a member may be shown (the
// allowed function MemberHomeView takes), so a tile they may not see is
// also one they cannot name. Called with no hub lock held.
func (h *Hub) SetMemberSees(fn func(pid string) func(string) bool) {
	h.members.mu.Lock()
	h.members.sees = fn
	h.members.mu.Unlock()
}

func (l *MemberLayout) main() string {
	if l.Main != "" && pageIndex(l.Pages, l.Main) >= 0 {
		return l.Main
	}
	return l.Pages[0].ID
}

// page is the page tile w is on.
func (l *MemberLayout) page(w *Widget) string {
	_, page := l.ruled(w, l.Places[w.ID].ByUser)
	return page
}

// lay returns w as it is shown under l.
func (l *MemberLayout) lay(w *Widget) *Widget { return l.arrange(w, l.Places[w.ID], nil) }

func (l *MemberLayout) clone() *MemberLayout {
	c := &MemberLayout{Pages: append([]Page(nil), l.Pages...), Main: l.Main, Places: map[string]MemberPlace{},
		Layouts: map[string]*PageLayout{}, Rules: append([]HomeRule(nil), l.Rules...)}
	for id, p := range l.Places {
		c.Places[id] = p
	}
	for id, p := range l.Layouts {
		c.Layouts[id] = p // never changed in place
	}
	return c
}

// set keeps place p for tile id; an empty one is forgotten.
func (l *MemberLayout) set(id string, p MemberPlace) {
	if p == (MemberPlace{}) {
		delete(l.Places, id)
		return
	}
	l.Places[id] = p
}

// memberLayoutLocked returns member key's layout: the live one, not to be
// changed (clone it, then commitLayoutLocked). A failed read is an error
// and is tried again next time. Caller holds members.mu.
func (h *Hub) memberLayoutLocked(key string) (*MemberLayout, error) {
	if l, ok := h.members.layouts[key]; ok {
		return l, nil
	}
	l := (&MemberLayout{}).clone()
	if h.members.layoutDisk != nil {
		saved, err := h.members.layoutDisk.LoadMemberLayout(key)
		if err != nil {
			return &MemberLayout{Pages: []Page{DefaultHomePage}}, fmt.Errorf("surface: could not load the home pages: %w", err)
		}
		if saved != nil {
			l = saved.clone()
		}
	}
	l.Pages = sanitizePages(l.Pages)
	for id, p := range l.Places {
		if !ValidID(id) || p.Order < -MaxHomeOrder || p.Order > MaxHomeOrder || p.Span < 0 || p.Span > MaxHomeSpan || p.Column < 0 || p.Column > MaxHomeSpan {
			delete(l.Places, id)
		}
	}
	l.cleanArrangement()
	if h.members.layouts == nil || len(h.members.layouts) >= maxMemberHomesCached {
		h.members.layouts = map[string]*MemberLayout{}
	}
	h.members.layouts[key] = l
	return l, nil
}

// commitLayoutLocked makes l member key's layout and saves it. The answer
// is a warning when it could not be saved.
func (h *Hub) commitLayoutLocked(key string, l *MemberLayout) string {
	h.members.layouts[key] = l
	if h.members.layoutDisk == nil {
		return ""
	}
	if err := h.members.layoutDisk.SaveMemberLayout(key, l); err != nil {
		return "the change is shown but could not be saved, so it will be lost on restart: " + err.Error()
	}
	return ""
}

// MemberHomePages returns member pid's pages, in order (never empty).
func (h *Hub) MemberHomePages(pid string) ([]Page, error) {
	key, err := memberKey(pid)
	if err != nil {
		return nil, err
	}
	h.members.mu.Lock()
	defer h.members.mu.Unlock()
	l, err := h.memberLayoutLocked(key)
	return l.shownPages(), err
}

// memberTiles are the tiles member key is shown, as they are stored.
// Called with no lock held.
func (h *Hub) memberTiles(key string) []*Widget {
	h.members.mu.Lock()
	sees := h.members.sees
	h.members.mu.Unlock()
	var allowed func(string) bool
	if sees != nil {
		allowed = sees(key)
	}
	op, _ := h.memberHomeRaw(key, allowed)
	return op.Widgets
}

// changeMemberLayout runs change on a copy of member pid's layout with the
// tiles they are shown, and, when it reports a change, keeps and delivers
// the result.
func (h *Hub) changeMemberLayout(pid string, change func(key string, l *MemberLayout, tiles []*Widget) (bool, error)) (*Result, error) {
	key, err := memberKey(pid)
	if err != nil {
		return nil, err
	}
	tiles := h.memberTiles(key)
	h.members.mu.Lock()
	res, err := h.changeLayoutLocked(key, tiles, change)
	deliver := h.members.deliver
	h.members.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if !res.Unchanged && deliver != nil {
		res.Delivered = deliver(key)
	}
	return res, nil
}

func (h *Hub) changeLayoutLocked(key string, tiles []*Widget, change func(string, *MemberLayout, []*Widget) (bool, error)) (*Result, error) {
	if h.members.gate != nil {
		if err := h.members.gate(key); err != nil {
			return nil, err
		}
	}
	cur, err := h.memberLayoutLocked(key)
	if err != nil {
		return nil, err
	}
	next := cur.clone()
	changed, err := change(key, next, tiles)
	if err != nil {
		return nil, err
	}
	if !changed {
		return &Result{Unchanged: true}, nil
	}
	if len(next.Places) > maxMemberPlaces {
		there := map[string]bool{}
		for _, w := range tiles {
			there[w.ID] = true
		}
		for id := range next.Places {
			if !there[id] {
				delete(next.Places, id)
			}
		}
	}
	res := &Result{Rev: h.members.store.Snapshot(key).Rev}
	if w := h.commitLayoutLocked(key, next); w != "" {
		res.Warnings = append(res.Warnings, w)
	}
	return res, nil
}

// onPage are the tiles on page id as shown, in order, without except.
func (l *MemberLayout) onPage(tiles []*Widget, id, except string) []*Widget {
	var out []*Widget
	for _, w := range tiles {
		if w.ID != except && l.page(w) == id {
			out = append(out, l.lay(w))
		}
	}
	sortByHomeOrder(out)
	return out
}

// append puts tile id at the end of page. When the numbers run out (a tile
// with no order sorts last of all) the page is numbered afresh.
func (l *MemberLayout) append(tiles []*Widget, id, page string, byUser bool) {
	rest := l.onPage(tiles, page, id)
	last := 0
	if len(rest) > 0 {
		last = max(0, rest[len(rest)-1].HomeOrder())
	}
	if last >= MaxHomeOrder {
		ids := make([]string, len(rest))
		for i, w := range rest {
			ids[i] = w.ID
		}
		last = l.number(ids, len(ids)+1)
	}
	p := l.Places[id]
	p.Page, p.Order, p.ByUser, p.OrderByUser, p.Column = page, last+1, byUser, false, 0
	l.set(id, p)
}

// number gives the tiles orders in steps that leave room for total of
// them, and returns the last one given.
func (l *MemberLayout) number(ids []string, total int) int {
	step := max(1, min(10, (MaxHomeOrder-1)/max(1, total)))
	for i, id := range ids {
		p := l.Places[id]
		p.Order = step * (i + 1)
		l.set(id, p)
	}
	return step * len(ids)
}

func findTile(tiles []*Widget, id string) *Widget {
	for _, w := range tiles {
		if w.ID == id {
			return w
		}
	}
	return nil
}

func errNoMemberTile(id string) error { return fmt.Errorf("surface: no home tile %q", id) }

// PlaceMemberHome moves one of the tiles member pid is shown: their own, a
// plugin's or a shared one. orderIDs, from a drag, is the page's tiles in
// their new order.
func (h *Hub) PlaceMemberHome(pid string, p Placement, orderIDs []string) (*Result, error) {
	if !ValidID(p.ID) {
		return nil, verr("id", "must match [A-Za-z0-9][A-Za-z0-9_.-]{0,63}")
	}
	if len(orderIDs) > MaxReorderIDs {
		return nil, verr("order_ids", "names %d tiles, at most %d", len(orderIDs), MaxReorderIDs)
	}
	if p.Span < 0 || p.Span > MaxHomeSpan {
		return nil, verr("span", "is %d: a home tile is 1 to %d columns wide", p.Span, MaxHomeSpan)
	}
	if p.Order != nil && (*p.Order < -MaxHomeOrder || *p.Order > MaxHomeOrder) {
		return nil, verr("order", "must be between -1000 and 1000")
	}
	if p.Column < 0 || p.Column > MaxHomeSpan {
		return nil, verr("column", "must be 1 to %d", MaxHomeSpan)
	}
	held := ""
	res, err := h.changeMemberLayout(pid, func(_ string, l *MemberLayout, tiles []*Widget) (bool, error) {
		w := findTile(tiles, p.ID)
		if w == nil {
			return false, errNoMemberTile(p.ID)
		}
		from, to := l.page(w), l.page(w)
		switch {
		case p.ByUser:
			if pageIndex(l.Pages, p.Page) < 0 {
				return false, verr("page", "%q is not a page id; %s", p.Page, DescribePages(l.Pages))
			}
			to = p.Page
		case p.Page != "":
			i, err := resolvePage(l.Pages, p.Page)
			if err != nil {
				return false, err
			}
			to = l.Pages[i].ID
		}
		before := l.clone()
		if to != from {
			l.append(tiles, p.ID, to, p.ByUser)
		}
		place := l.Places[p.ID]
		if p.Order != nil {
			place.Order = *p.Order
			if place.Order == 0 {
				place.Order = 1 // 0 is "no order", which sorts last
			}
		}
		if p.Span != 0 {
			place.Span = p.Span
		}
		if !p.ByUser {
			place.ByUser, place.OrderByUser = false, false
		}
		if p.Column != 0 {
			place.Column = p.Column
		}
		l.set(p.ID, place)
		if len(orderIDs) > 0 {
			l.reorder(tiles, to, orderIDs)
		}
		if !p.ByUser {
			asked := PlaceValues{Order: p.Order}
			if p.Page != "" {
				asked.Page = &to
			}
			if p.Span != 0 {
				asked.Span = &p.Span
			}
			held = l.ruleHolds(w, asked)
		}
		return !sameLayout(before, l), nil
	})
	if err == nil && held != "" {
		res.Warnings = append(res.Warnings, held)
	}
	return res, err
}

// reorder puts the named tiles of page first, in that order, as the
// member's own choice, and the rest of the page after them. Which page
// they are on is not part of that choice.
func (l *MemberLayout) reorder(tiles []*Widget, page string, orderIDs []string) {
	rest := map[string]bool{}
	var ids []string
	on := l.onPage(tiles, page, "")
	for _, w := range on {
		rest[w.ID] = true
	}
	for _, id := range orderIDs {
		if rest[id] {
			delete(rest, id)
			ids = append(ids, id)
		}
	}
	named := len(ids)
	for _, w := range on {
		if rest[w.ID] {
			ids = append(ids, w.ID)
		}
	}
	l.number(ids, len(ids))
	for _, id := range ids[:named] {
		p := l.Places[id]
		p.OrderByUser = !p.ByUser
		l.set(id, p)
	}
}

func sameLayout(a, b *MemberLayout) bool {
	if !samePages(a.Pages, b.Pages) || a.Main != b.Main || len(a.Places) != len(b.Places) {
		return false
	}
	for id, p := range a.Places {
		if b.Places[id] != p {
			return false
		}
	}
	return sameArrangement(a, b)
}

// ResetMemberHome forgets where a tile, or every tile now on page, was
// moved to: each goes back to where it was put.
func (h *Hub) ResetMemberHome(pid, id, page string) (*Result, error) {
	return h.changeMemberLayout(pid, func(_ string, l *MemberLayout, tiles []*Widget) (bool, error) {
		var ids []string
		if id != "" {
			if findTile(tiles, id) == nil {
				return false, errNoMemberTile(id)
			}
			ids = []string{id}
		} else {
			i, err := resolvePage(l.Pages, page)
			if err != nil {
				return false, err
			}
			for _, w := range l.onPage(tiles, l.Pages[i].ID, "") {
				ids = append(ids, w.ID)
			}
		}
		n := len(l.Places)
		for _, id := range ids {
			delete(l.Places, id)
		}
		return len(l.Places) != n, nil
	})
}

// SetMemberHomePage adds, renames or moves a page of member pid's home, as
// SetHomePage does for the owner's. A tile stays on its page.
func (h *Hub) SetMemberHomePage(pid, ref, name string, number int) (Page, *Result, error) {
	var page Page
	res, err := h.changeMemberLayout(pid, func(_ string, l *MemberLayout, _ []*Widget) (bool, error) {
		next, p, err := changedPages(l.Pages, ref, name, number)
		if err != nil {
			return false, err
		}
		l.Main = l.main() // tiles that name no page stay on it
		same := samePages(l.Pages, next)
		l.Pages, page = next, p
		return !same, nil
	})
	return page, res, err
}

// RemoveMemberHomePage removes a page of member pid's home; its tiles go
// to the end of the first page that is left.
func (h *Hub) RemoveMemberHomePage(pid, ref string) (Page, int, *Result, error) {
	var removed Page
	moved := 0
	res, err := h.changeMemberLayout(pid, func(key string, l *MemberLayout, tiles []*Widget) (bool, error) {
		i, err := resolvePage(l.Pages, ref)
		if err != nil {
			return false, err
		}
		if len(l.Pages) == 1 {
			return false, fmt.Errorf("surface: %q is the only page; the last page cannot be removed", l.Pages[i].Name)
		}
		removed = l.Pages[i]
		movers := l.onPage(tiles, removed.ID, "")
		main := l.main()
		l.Pages = append(append([]Page(nil), l.Pages[:i]...), l.Pages[i+1:]...)
		l.Main = main
		if main == removed.ID {
			l.Main = l.Pages[0].ID
		}
		moved = len(movers)
		delete(l.Layouts, removed.ID)
		// The tiles' own page is forgotten too, or a later page with the
		// same id would take them back.
		for _, w := range h.members.store.Snapshot(key).Widgets {
			if w.Page == removed.ID {
				w.Page = ""
				if _, err := h.members.store.place(key, w, false); err != nil {
					return false, err
				}
			}
		}
		for id, p := range l.Places {
			if p.Page == removed.ID {
				p.Page, p.ByUser, p.OrderByUser, p.Column = "", false, false, 0
				l.set(id, p)
			}
		}
		moving := map[string]bool{}
		for _, w := range movers {
			moving[w.ID] = true
		}
		var stay []*Widget
		for _, w := range tiles {
			if !moving[w.ID] {
				stay = append(stay, w)
			}
		}
		for _, w := range movers {
			c := *w
			c.Page = ""
			stay = append(stay, &c)
			l.append(stay, w.ID, l.Pages[0].ID, false)
		}
		return true, nil
	})
	return removed, moved, res, err
}

// notePutLocked lets a put of one of the member's own tiles say where the
// tile goes, unless the member dragged it somewhere. It returns a warning
// when they did, or when a home rule outranks the put. was is the tile as
// it was before the put (nil: a new one).
func (h *Hub) notePutLocked(key string, given, was *Widget) (string, error) {
	cur, err := h.memberLayoutLocked(key)
	if err != nil {
		return "", err
	}
	if given.Page == "" && given.Order == 0 && given.Span == 0 {
		return "", nil
	}
	holds := func(l *MemberLayout) string {
		w, ok := h.members.store.widget(key, given.ID)
		if !ok || len(l.Rules) == 0 {
			return ""
		}
		var asked PlaceValues
		if given.Page != "" {
			asked.Page = &given.Page
		}
		if given.Order != 0 {
			asked.Order = &given.Order
		}
		if given.Span != 0 {
			asked.Span = &given.Span
		}
		return l.ruleHolds(w, asked)
	}
	p, ok := cur.Places[given.ID]
	if !ok {
		return holds(cur), nil
	}
	if was == nil {
		was = &Widget{ID: given.ID}
	}
	next := cur.clone()
	warning := ""
	if given.Span != 0 {
		p.Span = 0
	}
	switch {
	case !p.ByUser:
		if given.Page != "" && cur.page(was) != given.Page {
			p.OrderByUser, p.Column = false, 0 // chosen on another page
		}
		if given.Page != "" {
			p.Page = ""
		}
		if (given.Page != "" || given.Order != 0) && !p.OrderByUser {
			p.Order = 0
		}
	case given.Page != "" && cur.page(was) != given.Page:
		warning = "the user moved this tile by hand, so it stays where they put it; use place to move it"
	}
	next.set(given.ID, p)
	return joinWarnings(warning, holds(next), h.commitLayoutLocked(key, next)), nil
}

func joinWarnings(w ...string) string {
	var out []string
	for _, s := range w {
		if s != "" {
			out = append(out, s)
		}
	}
	return strings.Join(out, ". ")
}

// forgetPlacesLocked drops the places of tiles member key removed.
func (h *Hub) forgetPlacesLocked(key string, ids []string) {
	cur, err := h.memberLayoutLocked(key)
	if err != nil {
		return
	}
	next := cur.clone()
	for _, id := range ids {
		delete(next.Places, id)
	}
	if len(next.Places) != len(cur.Places) {
		_ = h.commitLayoutLocked(key, next)
	}
}

// layMemberHome arranges the tiles of op as member key's layout says and
// puts the page list on it.
func (h *Hub) layMemberHome(key string, op *Op) {
	h.members.mu.Lock()
	l, _ := h.memberLayoutLocked(key) // unreadable: one page, nothing moved
	h.members.mu.Unlock()
	for i, w := range op.Widgets {
		op.Widgets[i] = l.lay(w)
	}
	op.Pages = l.shownPages()
}

// WithoutPages is a home op as a client that does not know pages is sent
// it.
func WithoutPages(op *Op) *Op { return legacyOp(op) }

// memberOwnOnPage are member key's own tiles on page id that a page view
// can keep, in order.
func memberOwnOnPage(l *MemberLayout, own []*Widget, id string) []*Widget {
	var out []*Widget
	for _, w := range own {
		if l.page(w) == id && !w.PlacementOnly() && !w.Hidden && !IsPluginTile(w.ID) {
			out = append(out, l.lay(w))
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	sortByHomeOrder(out)
	return out
}

// MemberHomeListing is member pid's home as they see it, for the agent's
// list: MemberHomeView with SetMemberSees' look-up.
func (h *Hub) MemberHomeListing(pid string) (*Op, error) {
	key, err := memberKey(pid)
	if err != nil {
		return nil, err
	}
	h.members.mu.Lock()
	sees := h.members.sees
	h.members.mu.Unlock()
	var allowed func(string) bool
	if sees != nil {
		allowed = sees(key)
	}
	return h.MemberHomeView(key, allowed)
}
