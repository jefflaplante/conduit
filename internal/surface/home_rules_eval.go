package surface

import (
	"fmt"
	"sort"
	"strconv"
)

// Where a home tile goes and how it is sized: the one evaluation every
// write of a home tile passes through (a put, a plugin's draw, a place, a
// drag, a reset, a rule change). Per placement property P:
//
//	base(P)      = rule(P) ?? what this write gave ?? the tile's base ?? default
//	effective(P) = override(P) ?? base(P)
//
// and per size property S: effective(S) = rule(S) ?? base size(S) ?? none.
//
// The stored page, order, column and span are the effective values, so an
// older binary and a client that knows nothing of rules see the tiles
// where they are drawn. A tile the user placed by hand keeps the base
// values under its overrides (TileOverrides.Was), so a reset can bring
// them back.

// PlaceValues are a tile's placement properties; nil is not given.
type PlaceValues struct {
	Page   *string `json:"page,omitempty"`
	Order  *int    `json:"order,omitempty"`
	Column *int    `json:"column,omitempty"`
	Span   *int    `json:"span,omitempty"`
}

// TileOverrides are the placement properties the user set by hand (Set)
// and the base value of each at the time, kept current by every later
// write (Was).
type TileOverrides struct {
	Set PlaceValues `json:"set"`
	Was PlaceValues `json:"was"`
}

// get returns property p of v as a string and whether it is given.
func (v PlaceValues) get(p string) (string, bool) {
	switch p {
	case "page":
		if v.Page != nil {
			return *v.Page, true
		}
	case "order":
		if v.Order != nil {
			return strconv.Itoa(*v.Order), true
		}
	case "column":
		if v.Column != nil {
			return strconv.Itoa(*v.Column), true
		}
	case "span":
		if v.Span != nil {
			return strconv.Itoa(*v.Span), true
		}
	}
	return "", false
}

// with returns v with property p set from o's.
func (v PlaceValues) with(p string, o PlaceValues) PlaceValues {
	switch p {
	case "page":
		v.Page = o.Page
	case "order":
		v.Order = o.Order
	case "column":
		v.Column = o.Column
	case "span":
		v.Span = o.Span
	}
	return v
}

// without returns v with property p not given.
func (v PlaceValues) without(p string) PlaceValues { return v.with(p, PlaceValues{}) }

// IsZero reports whether no property is given.
func (v PlaceValues) IsZero() bool {
	return v.Page == nil && v.Order == nil && v.Column == nil && v.Span == nil
}

func valuesOf(page string, order, column, span int) PlaceValues {
	return PlaceValues{Page: &page, Order: &order, Column: &column, Span: &span}
}

// placementOf is w's effective placement.
func placementOf(w *Widget) PlaceValues { return valuesOf(w.Page, w.Order, w.Column, w.Span) }

// basePlacement is w's base placement: its overridden properties' Was
// values, and its effective values for the others.
func basePlacement(w *Widget) PlaceValues {
	out := placementOf(w)
	if w.Overrides == nil {
		return out
	}
	for _, p := range placementProps {
		if _, set := w.Overrides.Set.get(p); set {
			if _, was := w.Overrides.Was.get(p); was {
				out = out.with(p, w.Overrides.Was)
			}
		}
	}
	return out
}

// overriddenProps lists the properties o sets, in placementProps order.
func overriddenProps(o *TileOverrides) []string {
	if o == nil {
		return nil
	}
	var out []string
	for _, p := range placementProps {
		if _, ok := o.Set.get(p); ok {
			out = append(out, p)
		}
	}
	return out
}

// cloneOverrides copies o, so a change to the copy cannot reach a stored
// tile (nil for none).
func cloneOverrides(o *TileOverrides) *TileOverrides {
	if o == nil || o.Set.IsZero() {
		return nil
	}
	c := *o
	return &c
}

// forgetOverrides drops the user's choice of the properties props on w,
// keeping w's effective values (a page they chose was removed).
func forgetOverrides(w *Widget, props ...string) {
	ov := cloneOverrides(w.Overrides)
	if ov == nil {
		return
	}
	for _, p := range props {
		ov.Set, ov.Was = ov.Set.without(p), ov.Was.without(p)
	}
	w.Overrides = cloneOverrides(ov)
	w.Overridden = overriddenProps(w.Overrides)
}

// keepOverriddenPlace makes the user's own choices on w agree with where
// w now is, after the gateway moved it (a page renumbered, a page
// removed): an overridden property takes the tile's current value, so the
// next evaluation does not move it back.
func keepOverriddenPlace(w *Widget) {
	ov := cloneOverrides(w.Overrides)
	if ov == nil {
		return
	}
	cur := placementOf(w)
	for _, p := range placementProps {
		if hasProp(ov.Set, p) {
			ov.Set = ov.Set.with(p, cur)
		}
	}
	w.Overrides = ov
}

// tileWrite is what one write says about a tile's place and size.
type tileWrite struct {
	given PlaceValues
	// from names the writer for an explanation: "put" (the agent's put
	// or place) or "view" (a plugin's draw); "" when the write gives no placement (a restated change, a reset, a
	// rule change).
	from string
	// size is laid over the tile's base size; nil keeps it.
	size *SizeInput
}

// tileEval is what evaluateTile found out besides the tile itself.
type tileEval struct {
	// sources names where each property's effective value came from:
	// "override", "rule <id>", "put", "view" or "default".
	sources map[string]string
	// base is the base placement (before overrides).
	base     PlaceValues
	warnings []string
	// ruleMoved is set when a rule moved the tile to another page and
	// nothing gives its order there: the caller puts it at the end of the
	// page.
	ruleMoved bool
}

// evaluateTile works out w's effective placement and size, its overrides
// and its overridden list. w holds the content being stored; prev is the
// tile as stored (nil for a new tile).
func evaluateTile(w, prev *Widget, wr tileWrite, rules []HomeRule, pages []Page) tileEval {
	ev := tileEval{sources: map[string]string{}}
	kept := valuesOf("", 0, 0, 0)
	if prev != nil {
		kept = basePlacement(prev)
	}
	// The page the tile is on before this evaluation, for rules that
	// match on it.
	before := &Widget{}
	switch {
	case prev != nil:
		before.Page = prev.Page
	case wr.given.Page != nil:
		before.Page = *wr.given.Page
	}
	pageBefore := effectivePage(before, pages)

	rp := mergeRules(rules, w.ID, pageBefore, pages)
	ruled := PlaceValues{}
	if rp.set.Page != "" {
		page := rp.set.Page
		ruled.Page = &page
	}
	ruled.Order, ruled.Column, ruled.Span = rp.set.Order, rp.set.Column, rp.set.Span

	for _, p := range placementProps {
		v, isZero := "", true
		switch {
		case hasProp(ruled, p):
			ev.base = ev.base.with(p, ruled)
			ev.sources[p] = "rule " + rp.source[p]
		case hasProp(wr.given, p) && wr.from != "":
			ev.base = ev.base.with(p, wr.given)
			ev.sources[p] = wr.from
		default:
			// What the tile had came from an earlier put (or a plugin's
			// view), or is the default.
			ev.base = ev.base.with(p, kept)
			v, _ = kept.get(p)
			isZero = v == "" || v == "0"
			ev.sources[p] = keptFrom(w.ID)
			if isZero {
				ev.sources[p] = "default"
			}
		}
	}

	// The user's overrides win; a page they chose that is gone is dropped.
	var ov *TileOverrides
	if prev != nil {
		ov = cloneOverrides(prev.Overrides)
	}
	if ov != nil && ov.Set.Page != nil && *ov.Set.Page != "" && pageIndex(pages, *ov.Set.Page) < 0 {
		ov.Set, ov.Was = ov.Set.without("page"), ov.Was.without("page")
		ov = cloneOverrides(ov)
	}
	eff := ev.base
	if ov != nil {
		for _, p := range placementProps {
			set, ok := ov.Set.get(p)
			if !ok {
				continue
			}
			ov.Was = ov.Was.with(p, ev.base)
			eff = eff.with(p, ov.Set)
			if given, ok := wr.given.get(p); ok && wr.from != "" && wr.from != "view" {
				if given != set && !(p == "page" && samePage(pages, given, set)) {
					ev.warnings = append(ev.warnings, fmt.Sprintf("the user placed this tile by hand; `reset` it to let this apply (%s stays %s; your %s %s is kept as its default)", p, set, p, given))
				}
			}
			ev.sources[p] = "override"
		}
	}
	w.Page, w.Order, w.Column, w.Span = *eff.Page, *eff.Order, CleanWidgetColumn(*eff.Column), *eff.Span
	w.Overrides = ov
	w.Overridden = overriddenProps(ov)

	if ev.sources["order"] != "override" && hasProp(ruled, "page") && !hasProp(ruled, "order") && !(hasProp(wr.given, "order") && wr.from != "") &&
		effectivePage(w, pages) != pageBefore {
		ev.ruleMoved = true
	}

	// Size: the write's over the base it had, then the rules over that.
	base := TileSize{}
	if prev != nil {
		base = baseSize(prev)
	}
	size, warnings := MergeSize(base, wr.size)
	ev.warnings = append(ev.warnings, warnings...)
	setBaseSize(w, size)
	baseFrom := keptFrom(w.ID)
	for _, p := range sizeProps {
		ev.sources[p] = "default"
	}
	if size.Width != "" {
		ev.sources["width"] = baseFrom
	}
	if size.MaxWidth != 0 {
		ev.sources["max_width"] = baseFrom
	}
	if size.MaxHeight != 0 {
		ev.sources["max_height"] = baseFrom
	}
	if size.Compact != "" {
		ev.sources["compact"] = baseFrom
	}
	setEffectiveSize(w, ruledSize(size, rp, ev.sources))
	return ev
}

// keptFrom names where a tile's own values come from: a plugin's view
// for a plugin tile, the agent's put for any other.
func keptFrom(id string) string {
	if IsPluginTile(id) {
		return "view"
	}
	return "put"
}

func hasProp(v PlaceValues, p string) bool {
	_, ok := v.get(p)
	return ok
}

// samePage reports whether two page references are the same page ("" is
// the first page).
func samePage(pages []Page, a, b string) bool {
	return effectivePage(&Widget{Page: a}, pages) == effectivePage(&Widget{Page: b}, pages)
}

// ruledSize lays the rules' size properties over base and notes their
// sources.
func ruledSize(base TileSize, rp ruleProps, sources map[string]string) TileSize {
	out := base
	if w := rp.set.Width; w != "" {
		out.Width = ""
		if w == TileWidthFixed {
			out.Width = TileWidthFixed
		}
		sources["width"] = "rule " + rp.source["width"]
	}
	if rp.set.MaxWidth != nil {
		out.MaxWidth = *rp.set.MaxWidth
		sources["max_width"] = "rule " + rp.source["max_width"]
	}
	if rp.set.MaxHeight != nil {
		out.MaxHeight = *rp.set.MaxHeight
		sources["max_height"] = "rule " + rp.source["max_height"]
	}
	if c := rp.set.Compact; c != "" {
		out.Compact = ""
		if c == TileCompactHide {
			out.Compact = TileCompactHide
		}
		sources["compact"] = "rule " + rp.source["compact"]
	}
	return out
}

// sameTilePlace reports whether two stored versions of a tile are placed
// and sized alike and carry the same overrides.
func sameTilePlace(a, b *Widget, pages []Page) bool {
	if a == nil || b == nil {
		return a == b
	}
	if effectivePage(a, pages) != effectivePage(b, pages) || a.Order != b.Order || a.Column != b.Column || a.Span != b.Span ||
		a.EffectiveSize() != b.EffectiveSize() || baseSize(a) != baseSize(b) {
		return false
	}
	return sameOverrides(a.Overrides, b.Overrides)
}

func sameOverrides(a, b *TileOverrides) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	for _, p := range placementProps {
		x, xok := a.Set.get(p)
		y, yok := b.Set.get(p)
		if x != y || xok != yok {
			return false
		}
		x, xok = a.Was.get(p)
		y, yok = b.Was.get(p)
		if x != y || xok != yok {
			return false
		}
	}
	return true
}

// TileExplanation says where each of a tile's properties comes from.
type TileExplanation struct {
	ID    string        `json:"id"`
	Props []PropSources `json:"props"`
}

// PropSources is one property of a tile: its effective value and source,
// and for an overridden one, the base value the user's choice hides.
type PropSources struct {
	Prop   string `json:"prop"`
	Value  string `json:"value"`
	Source string `json:"source"`
	Base   string `json:"base,omitempty"`
}

// explain renders an evaluation of w.
func explain(w *Widget, ev tileEval, pages []Page) TileExplanation {
	out := TileExplanation{ID: w.ID}
	for _, p := range placementProps {
		v, _ := placementOf(w).get(p)
		if p == "page" {
			v = effectivePage(w, pages)
		}
		ps := PropSources{Prop: p, Value: v, Source: ev.sources[p]}
		if ev.sources[p] == "override" {
			ps.Base, _ = ev.base.get(p)
			if p == "page" {
				ps.Base = effectivePage(&Widget{Page: ps.Base}, pages)
			}
		}
		out.Props = append(out.Props, ps)
	}
	s := w.EffectiveSize()
	for _, p := range sizeProps {
		v := ""
		switch p {
		case "width":
			v = s.Width
			if v == "" {
				v = TileWidthFill
			}
		case "max_width":
			v = strconv.Itoa(s.MaxWidth)
		case "max_height":
			v = strconv.Itoa(s.MaxHeight)
		case "compact":
			v = s.Compact
			if v == "" {
				v = TileCompactShow
			}
		}
		out.Props = append(out.Props, PropSources{Prop: p, Value: v, Source: ev.sources[p]})
	}
	return out
}

// sortedRuleIDs lists rule ids, for messages.
func sortedRuleIDs(rules []HomeRule) []string {
	out := make([]string, len(rules))
	for i, r := range rules {
		out[i] = r.ID
	}
	sort.Strings(out)
	return out
}
