package surface

import (
	"encoding/json"
	"fmt"
)

// The hub's side of home rules and the user's own placement: the rule
// list (kept through a HomeRulesPersister), re-evaluating the home screen
// when it changes, resets, the drag that reorders a page, and explaining
// where a tile's properties come from. Every change goes through
// evaluateTile (home_rules_eval.go) and the home store, so each op carries
// the next home revision.

// HomeRulesPersister is implemented by a HomePersister that can also keep
// the rule list. Rules are loaded before pages and tiles.
type HomeRulesPersister interface {
	LoadHomeRules() ([]HomeRule, error)
	SaveHomeRules(rules []HomeRule) error
}

// CheckStoredHomeRule checks a rule read from storage. Page references
// are not resolved: a rule naming a page that was removed is kept and
// matches nothing until a page with that id exists again.
func CheckStoredHomeRule(r HomeRule) (HomeRule, error) { return checkHomeRule(r, nil) }

// loadRulesLocked reads the saved rules. A rule that no longer checks out,
// a repeated id and anything past MaxHomeRules are left out; the
// persister reports them.
func (h *Hub) loadRulesLocked() error {
	rp, ok := h.home.persister.(HomeRulesPersister)
	if !ok {
		return nil
	}
	saved, err := rp.LoadHomeRules()
	if err != nil {
		return fmt.Errorf("surface: could not load the home rules: %w", err)
	}
	var rules []HomeRule
	for _, r := range saved {
		c, err := CheckStoredHomeRule(r)
		if err != nil || ruleIndex(rules, c.ID) >= 0 || len(rules) >= MaxHomeRules {
			continue
		}
		rules = append(rules, c)
	}
	h.home.rules = rules
	return nil
}

// storedLayoutLocked works out what clients are sent of a loaded tile:
// its effective size (the rules over its base) and its overridden list.
func (h *Hub) storedLayoutLocked(w *Widget, pages []Page) {
	w.Overrides = cloneOverrides(w.Overrides)
	w.Overridden = overriddenProps(w.Overrides)
	rp := mergeRules(h.home.rules, w.ID, effectivePage(w, pages), pages)
	setEffectiveSize(w, ruledSize(baseSize(w), rp, map[string]string{}))
}

// HomeRules returns the rules, in order.
func (h *Hub) HomeRules() ([]HomeRule, error) {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return nil, err
	}
	return append([]HomeRule(nil), h.home.rules...), nil
}

// SetHomeRule adds rule raw (JSON), or replaces the rule with its id. A
// new rule goes at position (1-based), or at the end when position is 0;
// a replaced one keeps its place unless position is given. The rule is
// checked first and refused with the reason. Every tile and page is then
// evaluated again and the ones that changed are sent. It returns the rule
// as stored and its position.
func (h *Hub) SetHomeRule(raw json.RawMessage, position int) (HomeRule, int, *Result, error) {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return HomeRule{}, 0, nil, err
	}
	r, err := ParseHomeRule(raw, h.pagesLocked())
	if err != nil {
		return HomeRule{}, 0, nil, err
	}
	rules, err := putRule(h.home.rules, r, position)
	if err != nil {
		return HomeRule{}, 0, nil, err
	}
	res := h.commitRulesLocked(rules)
	return r, ruleIndex(rules, r.ID) + 1, res, nil
}

// putRule returns list with r added at position (1-based; 0 is the end, or
// the place of the rule with its id, which it replaces).
func putRule(list []HomeRule, r HomeRule, position int) ([]HomeRule, error) {
	rules := append([]HomeRule(nil), list...)
	at := ruleIndex(rules, r.ID)
	if at < 0 && len(rules) >= MaxHomeRules {
		return nil, fmt.Errorf("surface: there are already %d home rules (the limit); remove one first", MaxHomeRules)
	}
	size := len(rules)
	if at < 0 {
		size++
	}
	if position < 0 || position > size {
		return nil, verr("position", "must be 1 to %d", size)
	}
	switch {
	case at >= 0 && position == 0:
		rules[at] = r
	default:
		if at >= 0 {
			rules = append(rules[:at], rules[at+1:]...)
		}
		to := len(rules)
		if position > 0 {
			to = position - 1
		}
		rules = append(rules[:to], append([]HomeRule{r}, rules[to:]...)...)
	}
	return rules, nil
}

// RemoveHomeRule removes the rule with id. Nothing moves back: each tile
// keeps the place the rule gave it as its own; a size the rule gave
// reverts to the tile's own.
func (h *Hub) RemoveHomeRule(id string) (*Result, error) {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return nil, err
	}
	at := ruleIndex(h.home.rules, id)
	if at < 0 {
		return nil, fmt.Errorf("surface: no home rule %q; the rules are %v", id, sortedRuleIDs(h.home.rules))
	}
	rules := append(append([]HomeRule(nil), h.home.rules[:at]...), h.home.rules[at+1:]...)
	return h.commitRulesLocked(rules), nil
}

// commitRulesLocked makes rules the rule list, saves it, evaluates every
// tile and page again, saves them and sends what changed: a put for each
// tile, then a home.pages op when a page's layout changed.
func (h *Hub) commitRulesLocked(rules []HomeRule) *Result {
	res := &Result{}
	h.home.rules = rules
	if rp, ok := h.home.persister.(HomeRulesPersister); ok {
		if err := rp.SaveHomeRules(rules); err != nil {
			res.Warnings = append(res.Warnings, "the rules are in effect but could not be saved, so they will be lost on restart: "+err.Error())
		}
	} else if h.home.persister != nil {
		res.Warnings = append(res.Warnings, "the gateway's home storage cannot keep rules, so they will be lost on restart")
	}
	before := h.homeWidgetsLocked()
	oldPages := h.pagesLocked()
	pages := h.evaluatePagesLocked(oldPages)
	pagesChanged := false
	for i := range pages {
		if !SamePageLayout(oldPages[i].Layout, pages[i].Layout) {
			pagesChanged = true
		}
	}
	if h.home.pages != nil {
		// The default page (no list saved) is evaluated when asked for.
		h.home.pages = pages
	}

	var tiles []*Widget
	saved := map[string]bool{}
	for _, w := range h.home.store.Snapshot(homeKey).Widgets {
		saved[w.ID] = true
		next := *w
		ev := evaluateTile(&next, w, tileWrite{}, rules, pages)
		if ev.ruleMoved {
			orders, _ := h.endSlotsLocked(effectivePage(&next, pages), map[string]bool{w.ID: true}, pages, 1)
			next.Order = orders[0]
		}
		if !sameTilePlace(&next, w, pages) {
			tiles = append(tiles, &next)
		}
	}
	// A built-in tile the client draws on its own gets a placement-only
	// entry when a rule gives it something.
	for _, id := range HomeBuiltInTiles {
		if saved[id] || len(mergeRules(rules, id, pages[0].ID, pages).source) == 0 {
			continue
		}
		next := &Widget{ID: id, Slot: HomeScope}
		evaluateTile(next, nil, tileWrite{}, rules, pages)
		if !sameTilePlace(next, &Widget{ID: id, Slot: HomeScope}, pages) {
			tiles = append(tiles, next)
		}
	}
	return h.finishPlacesLocked(res, before, tiles, pagesChanged)
}

// finishPlacesLocked stores each tile's new place as its own op, saves
// the home screen (with the pages when they changed) and sends the ops,
// a home.pages op last when pagesChanged.
func (h *Hub) finishPlacesLocked(res *Result, before map[string]*Widget, tiles []*Widget, pagesChanged bool) *Result {
	ops, warnings := h.placeAllLocked(tiles)
	res.Warnings = append(res.Warnings, warnings...)
	if pagesChanged {
		ops = append(ops, &Op{Op: OpHomePages, Rev: h.home.store.bumpRev(homeKey), Pages: h.pagesLocked()})
	}
	res.Rev = h.home.store.Snapshot(homeKey).Rev
	if len(ops) == 0 {
		res.Unchanged = true
		return res
	}
	// A page's effective layout is not saved (only its own base layout
	// is, and the rules), so the tiles are all there is to save.
	if h.home.persister != nil && len(ops) > 0 && !(pagesChanged && len(ops) == 1) {
		if err := h.home.persister.SaveHome(h.home.store.Snapshot(homeKey).Widgets); err != nil {
			res.Warnings = append(res.Warnings, "the change is shown but could not be saved, so it will be lost on restart: "+err.Error())
		}
	}
	for _, op := range ops {
		res.Delivered = h.emitLocked(op, before)
	}
	return res
}

// withOverridesLocked returns cur with the placement properties set gives
// recorded as the user's own and the tile evaluated again.
func (h *Hub) withOverridesLocked(cur *Widget, set PlaceValues, pages []Page) *Widget {
	prev := *cur
	ov := &TileOverrides{}
	if cur.Overrides != nil {
		*ov = *cur.Overrides
	}
	for _, p := range placementProps {
		if hasProp(set, p) {
			ov.Set = ov.Set.with(p, set)
		}
	}
	prev.Overrides = ov
	next := prev
	evaluateTile(&next, &prev, tileWrite{}, h.home.rules, pages)
	return &next
}

// ResetHome drops the user's own placement of one tile (widgetID) or of
// every tile on one page (page, a page id), so the rules and the tiles'
// base places apply again. Result.Unchanged is set when nothing was
// overridden.
func (h *Hub) ResetHome(widgetID, page string) (*Result, error) {
	if (widgetID == "") == (page == "") {
		return nil, verr("reset", "names either one tile or one page")
	}
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return nil, err
	}
	pages := h.pagesLocked()
	if page != "" {
		i, err := resolvePage(pages, page)
		if err != nil {
			return nil, err
		}
		page = pages[i].ID
	} else if _, ok := h.home.store.widget(homeKey, widgetID); !ok {
		return nil, fmt.Errorf("surface: no home tile %q", widgetID)
	}
	before := h.homeWidgetsLocked()
	var tiles []*Widget
	for _, w := range h.home.store.Snapshot(homeKey).Widgets {
		if w.Overrides == nil || (widgetID != "" && w.ID != widgetID) || (page != "" && effectivePage(w, pages) != page) {
			continue
		}
		prev := *w
		base := basePlacement(w)
		prev.Page, prev.Order, prev.Column, prev.Span = *base.Page, *base.Order, *base.Column, *base.Span
		prev.Overrides = nil
		next := prev
		ev := evaluateTile(&next, &prev, tileWrite{}, h.home.rules, pages)
		if ev.ruleMoved {
			orders, _ := h.endSlotsLocked(effectivePage(&next, pages), map[string]bool{w.ID: true}, pages, 1)
			next.Order = orders[0]
		}
		tiles = append(tiles, &next)
	}
	return h.finishPlacesLocked(&Result{}, before, tiles, false), nil
}

// MaxReorderIDs bounds the tile ids one reorder names.
const MaxReorderIDs = 64

// ReorderHome records a drag in a client that lays out tiles: widgetID
// was dropped on page (a page id), orderIDs are that page's tiles in the
// order the client now shows them, and column (1 to MaxHomeSpan, 0 for
// none) the column of a columns page it was dropped in. Each listed tile
// gets order 10, 20, 30, ... as the user's own; ids the gateway does not know and
// cannot place, and tiles on another page, are skipped. Result.Unchanged
// is set when nothing changed.
func (h *Hub) ReorderHome(widgetID, page string, orderIDs []string, column int) (*Result, error) {
	if !ValidID(widgetID) {
		return nil, verr("widget_id", "must match [A-Za-z0-9][A-Za-z0-9_.-]{0,63}")
	}
	if len(orderIDs) > MaxReorderIDs {
		return nil, verr("order_ids", "names %d tiles, at most %d", len(orderIDs), MaxReorderIDs)
	}
	if column < 0 || column > MaxHomeSpan {
		return nil, verr("column", "must be 1 to %d", MaxHomeSpan)
	}
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return nil, err
	}
	pages := h.pagesLocked()
	if pageIndex(pages, page) < 0 {
		return nil, verr("page", "%q is not a page id; %s", page, DescribePages(pages))
	}
	known := func(id string) (*Widget, bool) {
		if w, ok := h.home.store.widget(homeKey, id); ok {
			return w, true
		}
		if IsHomeBuiltIn(id) {
			return &Widget{ID: id, Slot: HomeScope}, true
		}
		return nil, false
	}
	if _, ok := known(widgetID); !ok {
		return nil, fmt.Errorf("surface: no home tile %q", widgetID)
	}

	// What the user chose for each tile, by id.
	chosen := map[string]PlaceValues{}
	var ids []string
	note := func(id string, set PlaceValues) {
		cur, ok := chosen[id]
		if !ok {
			ids = append(ids, id)
		}
		for _, p := range placementProps {
			if hasProp(set, p) {
				cur = cur.with(p, set)
			}
		}
		chosen[id] = cur
	}
	moved, _ := known(widgetID)
	if effectivePage(moved, pages) != page {
		to := page
		note(widgetID, PlaceValues{Page: &to})
	}
	if column > 0 {
		col := column
		note(widgetID, PlaceValues{Column: &col})
	}
	var listed []string
	seen := map[string]bool{}
	for _, id := range orderIDs {
		if seen[id] || !ValidID(id) {
			continue
		}
		seen[id] = true
		w, ok := known(id)
		if !ok || (id != widgetID && effectivePage(w, pages) != page) {
			continue
		}
		listed = append(listed, id)
	}
	// At most MaxReorderIDs tiles at step 10 stay well under MaxHomeOrder.
	for i, id := range listed {
		order := 10 * (i + 1)
		note(id, PlaceValues{Order: &order})
	}
	if c := chosen[widgetID]; hasProp(c, "page") && !hasProp(c, "order") {
		// Moved to another page without an order there: the end of it.
		orders, _ := h.endSlotsLocked(page, map[string]bool{widgetID: true}, pages, 1)
		note(widgetID, PlaceValues{Order: &orders[0]})
	}

	before := h.homeWidgetsLocked()
	var tiles []*Widget
	for _, id := range ids {
		cur, _ := known(id)
		next := h.withOverridesLocked(cur, chosen[id], pages)
		if prev, exists := before[id]; exists && sameTilePlace(next, prev, pages) {
			continue
		}
		tiles = append(tiles, next)
	}
	return h.finishPlacesLocked(&Result{}, before, tiles, false), nil
}

// ExplainHomeTile says where each of a home tile's properties comes from.
func (h *Hub) ExplainHomeTile(id string) (TileExplanation, error) {
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	if err := h.loadLocked(); err != nil {
		return TileExplanation{}, err
	}
	pages := h.pagesLocked()
	w, ok := h.home.store.widget(homeKey, id)
	if !ok {
		if !IsHomeBuiltIn(id) {
			return TileExplanation{}, fmt.Errorf("surface: no home tile %q", id)
		}
		w = &Widget{ID: id, Slot: HomeScope}
	}
	next := *w
	ev := evaluateTile(&next, w, tileWrite{}, h.home.rules, pages)
	return explain(&next, ev, pages), nil
}

// ExplainHomeRules evaluates tile against rules on pages, as the CLI does
// with what it reads from the database: where each property comes from.
func ExplainHomeRules(tile *Widget, rules []HomeRule, pages []Page) TileExplanation {
	if len(pages) == 0 {
		pages = []Page{DefaultHomePage}
	}
	next := *tile
	ev := evaluateTile(&next, tile, tileWrite{}, rules, pages)
	return explain(&next, ev, pages)
}
