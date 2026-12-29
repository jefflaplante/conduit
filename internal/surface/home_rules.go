package surface

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"
)

// Home rules (docs/rich-client.md, "Tile sizes, page layouts and rules"):
// the owner's standing wishes about where home tiles go and how they are
// sized, set by the agent (Widget rule_set) and kept in gateway.db
// (home_rules, migration 32). They follow the window rules of tiling
// window managers:
//
//   - a tile rule has `match`, a list of matchers of which any may match,
//     each one all of {id glob, plugin, page}; `exclude` has the same
//     shape, and any exclude that matches keeps the rule off the tile;
//   - its `set` gives placement properties (page, order, column, span)
//     and size properties (width, max_width, max_height, compact);
//   - rules apply in list order: a later rule overrides a property an
//     earlier one set, and cannot unset it;
//   - a page rule {"page", "layout"} gives a page's layout.
//
// Precedence per placement property: a drag by the user (an override) >
// rule > what the plugin's view or the agent's put gave > what the tile
// had > the default. Per size property: rule > view or put > none; drags
// never touch size. One evaluation (home_rules_eval.go) applies this
// wherever a tile is written, reset or a rule changes.

const (
	// MaxHomeRules bounds the rule list.
	MaxHomeRules = 64
	// maxRuleMatchers bounds a rule's match and exclude lists.
	maxRuleMatchers = 16
)

// The placement and size property names, in the order they are listed.
var (
	placementProps = []string{"page", "order", "column", "span"}
	sizeProps      = []string{"width", "max_width", "max_height", "compact"}
)

// RuleMatcher picks tiles. Every key it has must match.
type RuleMatcher struct {
	// ID is a glob over the tile id: `*` any run, `?` one character.
	ID string `json:"id,omitempty"`
	// Plugin is a plugin's name: it matches the tiles plugin.<name>.*.
	Plugin string `json:"plugin,omitempty"`
	// Page is a page id: it matches the tiles on that page before the
	// rule is applied. Given as an id, number or name; stored as the id.
	Page string `json:"page,omitempty"`
}

// RuleSet is what a tile rule gives the tiles it matches. A nil or empty
// field gives nothing. Width "fill" and compact "show" are given values
// (they undo a put's fixed or hide), not the absence of one.
type RuleSet struct {
	Page      string `json:"page,omitempty"`
	Order     *int   `json:"order,omitempty"`
	Column    *int   `json:"column,omitempty"`
	Span      *int   `json:"span,omitempty"`
	Width     string `json:"width,omitempty"`
	MaxWidth  *int   `json:"max_width,omitempty"`
	MaxHeight *int   `json:"max_height,omitempty"`
	Compact   string `json:"compact,omitempty"`
}

// HomeRule is one rule: a tile rule (Match, Exclude, Set) or a page rule
// (Page, Layout).
type HomeRule struct {
	ID      string        `json:"id"`
	Match   []RuleMatcher `json:"match,omitempty"`
	Exclude []RuleMatcher `json:"exclude,omitempty"`
	Set     *RuleSet      `json:"set,omitempty"`
	Page    string        `json:"page,omitempty"`
	// Layout is the page rule's layout; {"kind":"grid"} keeps the page a
	// grid whatever its base layout says.
	Layout *PageLayout `json:"layout,omitempty"`
}

// IsPageRule reports whether r is a page rule.
func (r HomeRule) IsPageRule() bool { return r.Layout != nil }

// ParseHomeRule reads and checks a rule written by the agent. Page
// references (in matchers, set.page and a page rule's page) are resolved
// against pages and stored as page ids. Every refusal says why.
func ParseHomeRule(raw []byte, pages []Page) (HomeRule, error) {
	var r HomeRule
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimSpace(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&r); err != nil {
		return HomeRule{}, verr("rule", "is not a rule object: %v", err)
	}
	return checkHomeRule(r, pages)
}

// checkHomeRule validates r; with pages, page references are resolved
// and must exist. Without (a rule loaded from storage), they are only
// checked for shape, so a rule naming a page that was removed is kept and
// simply matches nothing.
func checkHomeRule(r HomeRule, pages []Page) (HomeRule, error) {
	r.ID = strings.TrimSpace(r.ID)
	if !ValidID(r.ID) {
		return HomeRule{}, verr("rule.id", "must match [A-Za-z0-9][A-Za-z0-9_.-]{0,63}")
	}
	resolve := func(where, ref string) (string, error) {
		if pages == nil {
			if !ValidPageID(ref) {
				return "", verr(where, "%q is not a page id", ref)
			}
			return ref, nil
		}
		i, err := resolvePage(pages, ref)
		if err != nil {
			var ve *ValidationError
			if errors.As(err, &ve) {
				return "", verr(where, "%s", ve.Msg)
			}
			return "", err
		}
		return pages[i].ID, nil
	}

	if r.Layout != nil || r.Page != "" {
		if len(r.Match) > 0 || len(r.Exclude) > 0 || r.Set != nil {
			return HomeRule{}, verr("rule", "is either a tile rule (match, exclude, set) or a page rule (page, layout), not both")
		}
		if r.Page == "" || r.Layout == nil {
			return HomeRule{}, verr("rule", "a page rule needs both page and layout")
		}
		id, err := resolve("rule.page", r.Page)
		if err != nil {
			return HomeRule{}, err
		}
		layout, err := CheckPageLayout(r.Layout)
		if err != nil {
			return HomeRule{}, err
		}
		if layout == nil {
			layout = &PageLayout{Kind: PageLayoutGrid}
		}
		return HomeRule{ID: r.ID, Page: id, Layout: layout}, nil
	}

	if n := len(r.Match); n < 1 || n > maxRuleMatchers {
		return HomeRule{}, verr("rule.match", "has %d matchers: a tile rule has 1 to %d", n, maxRuleMatchers)
	}
	if n := len(r.Exclude); n > maxRuleMatchers {
		return HomeRule{}, verr("rule.exclude", "has %d matchers, at most %d", n, maxRuleMatchers)
	}
	out := HomeRule{ID: r.ID}
	for _, list := range []struct {
		name string
		in   []RuleMatcher
		out  *[]RuleMatcher
	}{{"rule.match", r.Match, &out.Match}, {"rule.exclude", r.Exclude, &out.Exclude}} {
		for i, m := range list.in {
			where := fmt.Sprintf("%s[%d]", list.name, i)
			m.ID, m.Plugin, m.Page = strings.TrimSpace(m.ID), strings.TrimSpace(m.Plugin), strings.TrimSpace(m.Page)
			if m.ID == "" && m.Plugin == "" && m.Page == "" {
				return HomeRule{}, verr(where, "needs at least one of id, plugin, page")
			}
			if m.ID != "" {
				if _, err := path.Match(m.ID, ""); err != nil || len(m.ID) > 128 {
					return HomeRule{}, verr(where+".id", "%q is not a usable glob (* and ? only)", m.ID)
				}
			}
			if m.Plugin != "" && !ValidID(m.Plugin) {
				return HomeRule{}, verr(where+".plugin", "%q is not a plugin name", m.Plugin)
			}
			if m.Page != "" {
				id, err := resolve(where+".page", m.Page)
				if err != nil {
					return HomeRule{}, err
				}
				m.Page = id
			}
			*list.out = append(*list.out, m)
		}
	}
	if r.Set == nil {
		return HomeRule{}, verr("rule.set", "is required: say what the rule gives the tiles it matches")
	}
	set, err := checkRuleSet(*r.Set, resolve)
	if err != nil {
		return HomeRule{}, err
	}
	out.Set = &set
	return out, nil
}

func checkRuleSet(s RuleSet, resolve func(where, ref string) (string, error)) (RuleSet, error) {
	if s == (RuleSet{}) {
		return RuleSet{}, verr("rule.set", "is empty: give at least one of page, order, column, span, width, max_width, max_height, compact")
	}
	if s.Page = strings.TrimSpace(s.Page); s.Page != "" {
		id, err := resolve("rule.set.page", s.Page)
		if err != nil {
			return RuleSet{}, err
		}
		s.Page = id
	}
	between := func(name string, v *int, lo, hi int) error {
		if v != nil && (*v < lo || *v > hi) {
			return verr("rule.set."+name, "is %d: it must be %d to %d", *v, lo, hi)
		}
		return nil
	}
	limit := func(name string, v *int, least int) error {
		if v != nil && *v != 0 && (*v < least || *v > MaxTileLimit) {
			return verr("rule.set."+name, "is %d: it must be 0 (none) or %d to %d", *v, least, MaxTileLimit)
		}
		return nil
	}
	for _, err := range []error{
		between("order", s.Order, -MaxHomeOrder, MaxHomeOrder),
		between("column", s.Column, 1, MaxHomeSpan),
		between("span", s.Span, 1, MaxHomeSpan),
		limit("max_width", s.MaxWidth, MinTileMaxWidth),
		limit("max_height", s.MaxHeight, MinTileMaxHeight),
	} {
		if err != nil {
			return RuleSet{}, err
		}
	}
	if s.Width != "" {
		s.Width = strings.ToLower(strings.TrimSpace(s.Width))
		if s.Width != TileWidthFill && s.Width != TileWidthFixed {
			return RuleSet{}, verr("rule.set.width", "must be fill or fixed, not %q", s.Width)
		}
	}
	if s.Compact != "" {
		s.Compact = strings.ToLower(strings.TrimSpace(s.Compact))
		if s.Compact != TileCompactHide && s.Compact != TileCompactShow {
			return RuleSet{}, verr("rule.set.compact", "must be hide or show, not %q", s.Compact)
		}
	}
	return s, nil
}

// matches reports whether m picks the tile id, which is on page before
// the rule is applied.
func (m RuleMatcher) matches(id, page string) bool {
	if m.ID != "" {
		if ok, _ := path.Match(m.ID, id); !ok {
			return false
		}
	}
	if m.Plugin != "" {
		if plugin, _, ok := ParsePluginTileID(id); !ok || plugin != m.Plugin {
			return false
		}
	}
	if m.Page != "" && m.Page != page {
		return false
	}
	return true
}

// Applies reports whether tile rule r applies to the tile id on page.
func (r HomeRule) Applies(id, page string) bool {
	if r.IsPageRule() || r.Set == nil {
		return false
	}
	hit := false
	for _, m := range r.Match {
		if m.matches(id, page) {
			hit = true
			break
		}
	}
	if !hit {
		return false
	}
	for _, m := range r.Exclude {
		if m.matches(id, page) {
			return false
		}
	}
	return true
}

// ruleProps is what the rules give one tile: each property with the id of
// the last rule that set it.
type ruleProps struct {
	set    RuleSet
	source map[string]string // property -> rule id
}

// mergeRules lays every tile rule that applies to the tile id on page
// over the earlier ones, in list order. A rule's page that is not in
// pages (removed since) gives nothing.
func mergeRules(rules []HomeRule, id, page string, pages []Page) ruleProps {
	return mergeApplied(rules, pages, func(r HomeRule) bool { return r.Applies(id, page) })
}

func mergeApplied(rules []HomeRule, pages []Page, applies func(HomeRule) bool) ruleProps {
	out := ruleProps{source: map[string]string{}}
	for _, r := range rules {
		if !applies(r) {
			continue
		}
		s := r.Set
		if s.Page != "" && pageIndex(pages, s.Page) >= 0 {
			out.set.Page, out.source["page"] = s.Page, r.ID
		}
		if s.Order != nil {
			out.set.Order, out.source["order"] = s.Order, r.ID
		}
		if s.Column != nil {
			out.set.Column, out.source["column"] = s.Column, r.ID
		}
		if s.Span != nil {
			out.set.Span, out.source["span"] = s.Span, r.ID
		}
		if s.Width != "" {
			out.set.Width, out.source["width"] = s.Width, r.ID
		}
		if s.MaxWidth != nil {
			out.set.MaxWidth, out.source["max_width"] = s.MaxWidth, r.ID
		}
		if s.MaxHeight != nil {
			out.set.MaxHeight, out.source["max_height"] = s.MaxHeight, r.ID
		}
		if s.Compact != "" {
			out.set.Compact, out.source["compact"] = s.Compact, r.ID
		}
	}
	return out
}

// pageRuleLayout is the layout the last page rule for pageID gives, with
// that rule's id; nil when no rule names the page. A grid rule gives the
// grid layout, which the caller turns into nil.
func pageRuleLayout(rules []HomeRule, pageID string) (*PageLayout, string) {
	var out *PageLayout
	source := ""
	for _, r := range rules {
		if r.IsPageRule() && r.Page == pageID {
			out, source = r.Layout, r.ID
		}
	}
	return out, source
}

// ruleIndex is the position of the rule with id, or -1.
func ruleIndex(rules []HomeRule, id string) int {
	for i, r := range rules {
		if r.ID == id {
			return i
		}
	}
	return -1
}
