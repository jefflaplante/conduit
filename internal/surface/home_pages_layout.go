package surface

import "fmt"

// The hub's side of page layouts (page_layout.go): the effective layout
// of every page, and setting a page's base layout.

// evaluatePagesLocked returns pages with each page's effective layout
// worked out from its base layout and the page rules.
func (h *Hub) evaluatePagesLocked(pages []Page) []Page {
	out := make([]Page, len(pages))
	for i, p := range pages {
		out[i] = pageLaidOut(p, h.home.rules)
	}
	return out
}

// pageLaidOut is p with its effective layout: the last page rule's for it,
// else its own.
func pageLaidOut(p Page, rules []HomeRule) Page {
	p.Layout = p.Base
	if l, _ := pageRuleLayout(rules, p.ID); l != nil {
		p.Layout = l
		if l.Kind == PageLayoutGrid {
			p.Layout = nil
		}
	}
	return p
}

// SetHomePageLayout sets the base layout of the page ref names (id,
// number or name); nil is the grid. The layout is checked
// (CheckPageLayout) and refused with the reason when it cannot be used.
// Clients are sent a home.pages op when the page's effective layout
// changes; Result.Unchanged is set when the base layout was already this.
func (h *Hub) SetHomePageLayout(ref string, layout *PageLayout) (Page, *Result, error) {
	clean, err := CheckPageLayout(layout)
	if err != nil {
		return Page{}, nil, err
	}
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return Page{}, nil, err
	}
	old := h.pagesLocked()
	i, err := resolvePage(old, ref)
	if err != nil {
		return Page{}, nil, err
	}
	if SamePageLayout(old[i].Base, clean) {
		return old[i], &Result{Rev: h.home.store.Snapshot(homeKey).Rev, Unchanged: true}, nil
	}
	next := append([]Page(nil), old...)
	next[i].Base = clean
	res := h.commitPageLayoutsLocked(old, next)
	return h.pagesLocked()[i], res, nil
}

// commitPageLayoutsLocked replaces the page list old with next, which
// differs from it in base layouts only: it works out the effective
// layouts, saves, and sends a home.pages op when one of them changed.
func (h *Hub) commitPageLayoutsLocked(old, next []Page) *Result {
	next = h.evaluatePagesLocked(next)
	h.home.pages = next
	res := &Result{Rev: h.home.store.Snapshot(homeKey).Rev}
	if h.home.persister != nil {
		err := fmt.Errorf("the gateway's home storage cannot keep pages")
		if pp, ok := h.home.persister.(HomePagesPersister); ok {
			err = pp.SaveHomePages(next, h.home.store.Snapshot(homeKey).Widgets)
		}
		if err != nil {
			res.Warnings = append(res.Warnings, "the change is shown but could not be saved, so it will be lost on restart: "+err.Error())
		}
	}
	changed := false
	for i := range next {
		if !SamePageLayout(old[i].Layout, next[i].Layout) {
			changed = true
		}
	}
	if !changed {
		return res
	}
	before := h.homeWidgetsLocked()
	op := &Op{Op: OpHomePages, Rev: h.home.store.bumpRev(homeKey), Pages: append([]Page(nil), next...)}
	res.Rev = op.Rev
	res.Delivered = h.emitLocked(op, before)
	return res
}
