package surface

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// Page layouts (docs/rich-client.md, "Tile sizes, page layouts and
// rules"). A home page may say how clients that declared
// surface.layout.v1 arrange its tiles instead of the plain grid:
//
//   - master: one tile (hero, or the page's first tile) takes ratio of
//     the width on side, the others stack beside it in order;
//   - columns: 2 to 4 columns of the given width fractions; a tile goes
//     in its `column`, else in the column with the fewest tiles so far.
//
// The layout the agent (Widget page_layout) or a plugin entry
// (page_layout) gives is the page's base layout, saved in
// surface_home_pages.layout (migration 31). A page rule (home_rules.go)
// takes precedence over it; the result is Page.Layout, which only layout
// clients are sent. nil, and {"kind":"grid"}, is the grid.

const (
	PageLayoutGrid    = "grid"
	PageLayoutMaster  = "master"
	PageLayoutColumns = "columns"

	LayoutSideLeading  = "leading"
	LayoutSideTrailing = "trailing"

	// DefaultMasterRatio is the hero's share of the width when a master
	// layout gives none; MinMasterRatio and MaxMasterRatio bound it.
	DefaultMasterRatio = 0.6
	MinMasterRatio     = 0.5
	MaxMasterRatio     = 0.75

	// A columns layout has MinLayoutColumns to MaxLayoutColumns columns,
	// each at least MinColumnWidth of the page, together 0.9 to 1.1 of it
	// before they are scaled to exactly 1.
	MinLayoutColumns = 2
	MaxLayoutColumns = 4
	MinColumnWidth   = 0.1
)

// PageLayout is how a page's tiles are arranged.
type PageLayout struct {
	Kind   string    `json:"kind"`
	Side   string    `json:"side,omitempty"`
	Ratio  float64   `json:"ratio,omitempty"`
	Hero   string    `json:"hero,omitempty"`
	Widths []float64 `json:"widths,omitempty"`
}

// CheckPageLayout returns l as it is stored and sent, or why it cannot be
// used. The grid (nil, an empty kind or "grid") is nil. A master layout
// gets its default side and ratio, and a ratio out of range is clamped;
// a columns layout's widths are scaled to add up to exactly 1.
func CheckPageLayout(l *PageLayout) (*PageLayout, error) {
	if l == nil {
		return nil, nil
	}
	kind := strings.ToLower(strings.TrimSpace(l.Kind))
	switch kind {
	case "", PageLayoutGrid:
		if l.Side != "" || l.Ratio != 0 || l.Hero != "" || len(l.Widths) > 0 {
			return nil, verr("layout", "the grid takes no side, ratio, hero or widths")
		}
		return nil, nil

	case PageLayoutMaster:
		if len(l.Widths) > 0 {
			return nil, verr("layout.widths", "are for a columns layout, not master")
		}
		out := &PageLayout{Kind: PageLayoutMaster, Side: LayoutSideLeading, Ratio: DefaultMasterRatio}
		switch side := strings.ToLower(strings.TrimSpace(l.Side)); side {
		case "", LayoutSideLeading:
		case LayoutSideTrailing:
			out.Side = side
		default:
			return nil, verr("layout.side", "must be leading or trailing, not %q", l.Side)
		}
		if l.Ratio != 0 {
			if math.IsNaN(l.Ratio) || math.IsInf(l.Ratio, 0) {
				return nil, verr("layout.ratio", "must be a number from %.2f to %.2f", MinMasterRatio, MaxMasterRatio)
			}
			out.Ratio = math.Min(MaxMasterRatio, math.Max(MinMasterRatio, l.Ratio))
		}
		if hero := strings.TrimSpace(l.Hero); hero != "" {
			if !ValidID(hero) {
				return nil, verr("layout.hero", "%q is not a tile id", l.Hero)
			}
			out.Hero = hero
		}
		return out, nil

	case PageLayoutColumns:
		if l.Side != "" || l.Ratio != 0 || l.Hero != "" {
			return nil, verr("layout", "side, ratio and hero are for a master layout, not columns")
		}
		n := len(l.Widths)
		if n < MinLayoutColumns || n > MaxLayoutColumns {
			return nil, verr("layout.widths", "has %d columns: a columns layout has %d to %d", n, MinLayoutColumns, MaxLayoutColumns)
		}
		sum := 0.0
		for i, w := range l.Widths {
			if math.IsNaN(w) || w < MinColumnWidth {
				return nil, verr(fmt.Sprintf("layout.widths[%d]", i), "is %v: each column is at least %.1f of the page", w, MinColumnWidth)
			}
			sum += w
		}
		if sum < 0.9 || sum > 1.1 {
			return nil, verr("layout.widths", "add up to %.2f: they are fractions of the page and must add up to 1", sum)
		}
		out := &PageLayout{Kind: PageLayoutColumns, Widths: make([]float64, n)}
		for i, w := range l.Widths {
			out.Widths[i] = math.Round(w/sum*10000) / 10000
		}
		return out, nil
	}
	return nil, verr("layout.kind", "must be grid, master or columns, not %q", l.Kind)
}

// ParsePageLayout reads a layout from JSON (an object, or null for the
// grid) and checks it. Unknown keys are refused, so a misspelt one is not
// silently ignored.
func ParsePageLayout(raw []byte) (*PageLayout, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var l PageLayout
	if err := dec.Decode(&l); err != nil {
		return nil, verr("layout", "is not a layout object: %v", err)
	}
	return CheckPageLayout(&l)
}

// EncodePageLayout is a base layout as saved: "" for the grid.
func EncodePageLayout(l *PageLayout) string {
	if l == nil {
		return ""
	}
	raw, err := json.Marshal(l)
	if err != nil {
		return ""
	}
	return string(raw)
}

// DecodePageLayout reads a saved layout ("" is the grid). A value that
// cannot be used is an error; the caller drops it and the page is a grid.
func DecodePageLayout(raw string) (*PageLayout, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	return ParsePageLayout([]byte(raw))
}

// SamePageLayout reports whether two layouts are the same.
func SamePageLayout(a, b *PageLayout) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Kind != b.Kind || a.Side != b.Side || a.Ratio != b.Ratio || a.Hero != b.Hero || len(a.Widths) != len(b.Widths) {
		return false
	}
	for i := range a.Widths {
		if a.Widths[i] != b.Widths[i] {
			return false
		}
	}
	return true
}

// DescribePageLayout is a layout in a few words, for tool results.
func DescribePageLayout(l *PageLayout) string {
	switch {
	case l == nil:
		return "grid"
	case l.Kind == PageLayoutMaster:
		hero := "the first tile"
		if l.Hero != "" {
			hero = l.Hero
		}
		return fmt.Sprintf("master (%s at %.2f of the width on the %s side)", hero, l.Ratio, l.Side)
	case l.Kind == PageLayoutColumns:
		parts := make([]string, len(l.Widths))
		for i, w := range l.Widths {
			parts[i] = fmt.Sprintf("%.2f", w)
		}
		return "columns (" + strings.Join(parts, ", ") + ")"
	}
	return l.Kind
}
