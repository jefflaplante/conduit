package surface

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
)

// Page layouts, home rules, tile sizes and refresh schedules on a member's
// home screen. The words are the owner's (page_layout.go, home_rules.go,
// tile_size.go, home.go); what differs is where they are applied. The
// owner's rules are worked into each tile when something is written. A
// member's are part of their MemberLayout and laid over the tiles whenever
// their home is shown, because most of those tiles (the shared ones, their
// plugins') are not theirs to write: a rule changes what this member sees
// and nothing else, and removing it puts everything back.
//
// Per property: the member's own drag > a rule > the agent's place > what
// the tile was put or drawn with. Sizes: a rule > what it was put with.

// MemberRefreshCheck says whether member pid may have a refresh on the
// schedule cron beside others tiles that refresh already.
type MemberRefreshCheck func(pid, cron string, others int) error

// SetMemberHomeExtras installs who may have what this file adds: extras is
// asked before a member's page layouts, rules, sizes or refresh schedules
// change (a guest may not have them), refresh before a schedule is set.
// With nil, everybody with a home may.
func (h *Hub) SetMemberHomeExtras(extras func(pid string) error, refresh MemberRefreshCheck) {
	h.members.mu.Lock()
	h.members.extras, h.members.refreshCheck = extras, refresh
	h.members.mu.Unlock()
}

func (h *Hub) extrasLocked(key string) error {
	if h.members.extras == nil {
		return nil
	}
	return h.members.extras(key)
}

// basePage is the page tile w is on before the rules: where it was moved
// to, else where it was put.
func (l *MemberLayout) basePage(w *Widget) string {
	for _, id := range []string{l.Places[w.ID].Page, w.Page} {
		if id != "" && pageIndex(l.Pages, id) >= 0 {
			return id
		}
	}
	return l.main()
}

// ruled is what the rules give tile w, and the page it is on with them.
// pinned: the member dragged it to its page. A rule that matches on a page
// applies to the tiles that were there before the rules and to those the
// rules bring there.
func (l *MemberLayout) ruled(w *Widget, pinned bool) (ruleProps, string) {
	before := l.basePage(w)
	if len(l.Rules) == 0 {
		return ruleProps{}, before
	}
	rp := mergeRules(l.Rules, w.ID, before, l.Pages)
	if pinned || rp.set.Page == "" || rp.set.Page == before {
		return rp, before
	}
	page, source := rp.set.Page, rp.source["page"]
	rp = mergeApplied(l.Rules, l.Pages, func(r HomeRule) bool { return r.Applies(w.ID, before) || r.Applies(w.ID, page) })
	rp.set.Page, rp.source["page"] = page, source
	return rp, page
}

// arrange returns w as it is shown when its place is p: page, order,
// column, width and size limits. sources, when not nil, is told where each
// comes from.
func (l *MemberLayout) arrange(w *Widget, p MemberPlace, sources map[string]string) *Widget {
	if sources == nil {
		sources = map[string]string{}
	}
	c := *w
	rp, page := l.ruled(w, p.ByUser)
	own := keptFrom(w.ID)
	if w.SharedCopy {
		own = "shared tile"
	}
	from := func(prop string, pinned, ruled, placed, given bool) {
		switch {
		case pinned:
			sources[prop] = "override"
		case ruled:
			sources[prop] = "rule " + rp.source[prop]
		case placed:
			sources[prop] = "place"
		case given:
			sources[prop] = own
		default:
			sources[prop] = "default"
		}
	}

	c.Page = page
	from("page", p.ByUser, rp.set.Page != "", p.Page != "", w.Page != "")

	pinned := (p.ByUser || p.OrderByUser) && p.Order != 0
	switch {
	case !pinned && rp.set.Order != nil:
		c.Order = *rp.set.Order
	case !pinned && page != l.basePage(w):
		c.Order = MaxHomeOrder // moved by a rule: after what is there
	case p.Order != 0:
		c.Order = p.Order
	}
	moved := page != l.basePage(w)
	from("order", pinned, rp.set.Order != nil, p.Order != 0 && !moved, w.Order != 0 && !moved)

	switch {
	case p.Column != 0:
		c.Column = p.Column
	case rp.set.Column != nil:
		c.Column = *rp.set.Column
	}
	from("column", p.Column != 0, rp.set.Column != nil, false, w.Column != 0)

	switch {
	case rp.set.Span != nil:
		c.Span = *rp.set.Span
	case p.Span != 0:
		c.Span = p.Span
	}
	from("span", false, rp.set.Span != nil, p.Span != 0, w.Span != 0)

	size := w.EffectiveSize()
	for prop, given := range map[string]bool{"width": size.Width != "", "max_width": size.MaxWidth != 0, "max_height": size.MaxHeight != 0, "compact": size.Compact != ""} {
		from(prop, false, false, false, given)
	}
	setEffectiveSize(&c, ruledSize(size, rp, sources))

	c.Overrides, c.Overridden = nil, nil
	if p.ByUser {
		c.Overridden = append(c.Overridden, "page")
	}
	if p.ByUser || p.OrderByUser {
		c.Overridden = append(c.Overridden, "order")
	}
	if p.Column != 0 {
		c.Overridden = append(c.Overridden, "column")
	}
	return &c
}

// unpinned is p without what the member chose by hand.
func (p MemberPlace) unpinned() MemberPlace {
	if p.ByUser {
		p.Page = ""
	}
	if p.ByUser || p.OrderByUser {
		p.Order = 0
	}
	p.Column, p.ByUser, p.OrderByUser = 0, false, false
	return p
}

// shownPages is the page list with each page's layout: its own (Base) and,
// after the page rules, the one it is drawn with (Layout).
func (l *MemberLayout) shownPages() []Page {
	out := make([]Page, len(l.Pages))
	for i, p := range l.Pages {
		out[i] = pageLaidOut(Page{ID: p.ID, Name: p.Name, Base: l.Layouts[p.ID]}, l.Rules)
	}
	return out
}

// cleanArrangement drops what a stored layout holds that this version
// cannot use.
func (l *MemberLayout) cleanArrangement() {
	for id, p := range l.Layouts {
		c, err := CheckPageLayout(p)
		if err != nil || c == nil || pageIndex(l.Pages, id) < 0 {
			delete(l.Layouts, id)
			continue
		}
		l.Layouts[id] = c
	}
	var rules []HomeRule
	for _, r := range l.Rules {
		c, err := CheckStoredHomeRule(r)
		if err != nil || ruleIndex(rules, c.ID) >= 0 || len(rules) >= MaxHomeRules {
			continue
		}
		rules = append(rules, c)
	}
	l.Rules = rules
}

func sameArrangement(a, b *MemberLayout) bool {
	if len(a.Layouts) != len(b.Layouts) || len(a.Rules) != len(b.Rules) {
		return false
	}
	for id, p := range a.Layouts {
		if !SamePageLayout(p, b.Layouts[id]) {
			return false
		}
	}
	return len(a.Rules) == 0 || reflect.DeepEqual(a.Rules, b.Rules)
}

// changeArrangement is changeMemberLayout for what a guest may not have.
func (h *Hub) changeArrangement(pid string, change func(l *MemberLayout) error) (*Result, error) {
	return h.changeMemberLayout(pid, func(key string, l *MemberLayout, _ []*Widget) (bool, error) {
		if err := h.extrasLocked(key); err != nil {
			return false, err
		}
		before := l.clone()
		if err := change(l); err != nil {
			return false, err
		}
		return !sameLayout(before, l), nil
	})
}

// SetMemberPageLayout sets how the page ref names is laid out on member
// pid's home; nil is the grid.
func (h *Hub) SetMemberPageLayout(pid, ref string, layout *PageLayout) (Page, *Result, error) {
	clean, err := CheckPageLayout(layout)
	if err != nil {
		return Page{}, nil, err
	}
	var page Page
	res, err := h.changeArrangement(pid, func(l *MemberLayout) error {
		i, err := resolvePage(l.Pages, ref)
		if err != nil {
			return err
		}
		if id := l.Pages[i].ID; clean == nil {
			delete(l.Layouts, id)
		} else {
			l.Layouts[id] = clean
		}
		page = l.shownPages()[i]
		return nil
	})
	return page, res, err
}

// MemberHomeRules returns member pid's rules, in order.
func (h *Hub) MemberHomeRules(pid string) ([]HomeRule, error) {
	key, err := memberKey(pid)
	if err != nil {
		return nil, err
	}
	h.members.mu.Lock()
	defer h.members.mu.Unlock()
	l, err := h.memberLayoutLocked(key)
	return append([]HomeRule(nil), l.Rules...), err
}

// SetMemberHomeRule is SetHomeRule for member pid's home.
func (h *Hub) SetMemberHomeRule(pid string, raw json.RawMessage, position int) (HomeRule, int, *Result, error) {
	var (
		rule HomeRule
		at   int
	)
	res, err := h.changeArrangement(pid, func(l *MemberLayout) error {
		r, err := ParseHomeRule(raw, l.Pages)
		if err != nil {
			return err
		}
		rules, err := putRule(l.Rules, r, position)
		if err != nil {
			return err
		}
		l.Rules, rule, at = rules, r, ruleIndex(rules, r.ID)+1
		return nil
	})
	return rule, at, res, err
}

// RemoveMemberHomeRule removes one of member pid's rules. What it moved or
// sized is as it was without it.
func (h *Hub) RemoveMemberHomeRule(pid, id string) (*Result, error) {
	return h.changeArrangement(pid, func(l *MemberLayout) error {
		at := ruleIndex(l.Rules, id)
		if at < 0 {
			return fmt.Errorf("surface: no home rule %q; the rules are %v", id, sortedRuleIDs(l.Rules))
		}
		l.Rules = append(append([]HomeRule(nil), l.Rules[:at]...), l.Rules[at+1:]...)
		return nil
	})
}

// ExplainMemberTile says where each property of a tile member pid is shown
// comes from.
func (h *Hub) ExplainMemberTile(pid, id string) (TileExplanation, error) {
	key, err := memberKey(pid)
	if err != nil {
		return TileExplanation{}, err
	}
	w := findTile(h.memberTiles(key), id)
	if w == nil {
		return TileExplanation{}, errNoMemberTile(id)
	}
	h.members.mu.Lock()
	l, err := h.memberLayoutLocked(key)
	h.members.mu.Unlock()
	if err != nil {
		return TileExplanation{}, err
	}
	ev := tileEval{sources: map[string]string{}}
	shown := l.arrange(w, l.Places[id], ev.sources)
	ev.base = placementOf(l.arrange(w, l.Places[id].unpinned(), nil))
	return explain(shown, ev, l.Pages), nil
}

// ruleHolds is the warning for a move that a rule outranks: asked is what
// the agent's put or place named.
func (l *MemberLayout) ruleHolds(w *Widget, asked PlaceValues) string {
	src := map[string]string{}
	shown := placementOf(l.arrange(w, l.Places[w.ID], src))
	var held []string
	for _, p := range placementProps {
		want, given := asked.get(p)
		if is, _ := shown.get(p); given && is != want && strings.HasPrefix(src[p], "rule ") {
			held = append(held, fmt.Sprintf("%s stays %s by the home rule %s", p, is, strings.TrimPrefix(src[p], "rule ")))
		}
	}
	return strings.Join(held, ", ")
}

// memberRefreshLocked works out the refresh schedule of a put of member
// key's own tile w: absent keeps prev's, "off" ends it.
func (h *Hub) memberRefreshLocked(key string, w, prev *Widget) (*Refresh, error) {
	var had *Refresh
	if prev != nil {
		had = prev.Refresh
	}
	if w.Refresh == nil {
		return had, nil
	}
	r, _, err := checkRefresh(w.Refresh, had, w.ID)
	if err != nil || r == nil {
		return nil, err
	}
	if had != nil && *had == *r && !prev.Hidden {
		return r, nil
	}
	others := 0
	for _, t := range h.members.store.Snapshot(key).Widgets {
		if t.ID != w.ID && scheduled(t) {
			others++
		}
	}
	return r, h.mayRefreshLocked(key, w.ID, r, others)
}

func (h *Hub) mayRefreshLocked(key, id string, r *Refresh, others int) error {
	if err := h.extrasLocked(key); err != nil {
		return err
	}
	if h.members.refreshCheck == nil {
		return nil
	}
	cron, err := RefreshSchedule(r.Every, id)
	if err != nil {
		return err
	}
	return h.members.refreshCheck(key, cron, others)
}

// MemberRefreshes returns member pid's own tiles that keep themselves
// current. Hidden ones do not.
func (h *Hub) MemberRefreshes(pid string) []*Widget {
	key, err := memberKey(pid)
	if err != nil {
		return nil
	}
	var out []*Widget
	for _, w := range h.members.store.Snapshot(key).Widgets {
		if scheduled(w) {
			out = append(out, w)
		}
	}
	return out
}

// checkRefresh is the refresh a put gives tile id as it is stored, with its
// cron expression: nil for "off"; without instructions it keeps had's.
func checkRefresh(in, had *Refresh, id string) (*Refresh, string, error) {
	if strings.EqualFold(strings.TrimSpace(in.Every), RefreshOff) {
		return nil, "", nil
	}
	r := Refresh{Every: strings.TrimSpace(in.Every), Instructions: strings.TrimSpace(in.Instructions)}
	if r.Instructions == "" && had != nil {
		r.Instructions = had.Instructions
	}
	if r.Instructions == "" {
		return nil, "", verr("widget.refresh.instructions", "is required: say what to fetch and how to show it")
	}
	if n := len([]rune(r.Instructions)); n > maxRefreshInstructions {
		return nil, "", verr("widget.refresh.instructions", "is %d characters, limit is %d", n, maxRefreshInstructions)
	}
	cron, err := RefreshSchedule(r.Every, id)
	return &r, cron, err
}
