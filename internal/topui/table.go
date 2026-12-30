package topui

import (
	"sort"
	"strings"
)

// col is a table's column. A flex column shares what room is left by its
// weight; w is then its least width.
type col struct {
	title string
	w     int
	right bool
	flex  int
}

// row is a line of a list.
type row struct {
	id string
	// divider is a heading between rows; it cannot be chosen.
	divider string
	// indent draws the row under the one above.
	indent int
	last   bool
	cells  []part
	// sort holds a number for each sortable column.
	sort map[string]float64
	dim  bool
	// turn is what x stops here.
	turn string
	find string
}

// place gives each column its first cell and width.
func place(cols []col, w int) (xs, ws []int) {
	used, flex := 1, 0
	for _, c := range cols {
		used += c.w + 2
		flex += c.flex
	}
	spare := max(w-used+1, 0)
	x := 1
	for _, c := range cols {
		cw := c.w
		if c.flex > 0 {
			cw += spare * c.flex / flex
		}
		xs, ws = append(xs, x), append(ws, cw)
		x += cw + 2
	}
	return xs, ws
}

// list draws a table of rows into the lines y to y+h-1.
func (m Model) list(g *grid, y, h int, cols []col, rows []row) {
	xs, ws := place(cols, g.w)
	g.fill(y, 0, g.w, bgHead)
	sorted := ""
	if n := m.lists[m.view].sort; n > 0 && n <= len(sorts[m.view]) {
		sorted = sorts[m.view][n-1]
	}
	for i, c := range cols {
		k := bold(250)
		if c.title == sorted {
			k = bold(cWhite)
		}
		if c.right {
			g.right(y, xs[i]+ws[i]-1, c.title, k)
		} else {
			g.put(y, xs[i], c.title, k)
		}
	}
	y++
	h--
	if len(rows) == 0 {
		t := "Nothing here."
		if m.filter != "" {
			t = "Nothing matches “" + m.filter + "”."
		}
		g.put(y, 1, t, fg(cMuted))
		return
	}
	_, at, ok := pick(rows, m.lists[m.view])
	first := 0
	if len(rows) > h {
		first = min(max(at-h+1, 0), len(rows)-h)
	}
	for i := first; i < len(rows) && i < first+h; i++ {
		r := rows[i]
		ly := y + i - first
		if r.divider != "" {
			x := g.put(ly, 1, r.divider, bold(cMuted))
			g.rule(ly, x+1)
			continue
		}
		on := ok && i == at
		if on {
			g.fill(ly, 0, g.w, bgSel)
		}
		for c, p := range r.cells {
			if c >= len(cols) {
				break
			}
			x, w := xs[c], ws[c]
			if c == treeCol[m.view] && r.indent > 0 {
				lead := strings.Repeat("   ", r.indent-1) + "└─ "
				if !r.last {
					lead = strings.Repeat("   ", r.indent-1) + "├─ "
				}
				g.put(ly, x, lead, fg(cMuted))
				x += len([]rune(lead))
				w -= len([]rune(lead))
			}
			k := p.k
			if on {
				k.fg = cWhite
			} else if r.dim && k.fg != cCrit {
				k.fg = cMuted
			}
			if cols[c].right {
				g.right(ly, x+w-1, cut(p.s, w), k)
			} else {
				g.put(ly, x, cut(p.s, w), k)
			}
		}
	}
	if len(rows) > h && first+h < len(rows) {
		t := " ↓ " + plural(len(rows)-first-h, "more row", "more rows") + " "
		g.right(y+h-1, g.w-2, t, fg(cMuted).on(bgBar))
	}
}

// treeCol is the column that shows a row's place in the tree.
var treeCol = [viewCount]int{viewTurns: 0, viewProcs: 7, viewModels: -1, viewPlugins: -1, viewServices: -1, viewJobs: -1}

// sorts are the columns s goes through; none is the list's own order.
var sorts = [viewCount][]string{
	viewTurns:   {"TOK/S", "OUT", "CTX", "TIME"},
	viewProcs:   {"CPU%", "RSS", "TIME"},
	viewModels:  {"NOW", "CALLS", "OUT 1H", "ERR"},
	viewPlugins: {"RUNS", "P95", "ERR"},
	viewJobs:    {"TOOK", "RUNS", "FAIL"},
}

// rows are the current view's rows, filtered and sorted.
func (m Model) rows() []row {
	var rs []row
	switch m.view {
	case viewTurns:
		rs = m.turnRows()
	case viewProcs:
		rs = m.procRows()
	case viewModels:
		rs = m.modelRows()
	case viewPlugins:
		rs = m.pluginRows()
	case viewServices:
		rs = m.serviceRows()
	case viewJobs:
		rs = m.jobRows()
	}
	if f := strings.ToLower(strings.TrimSpace(m.filter)); f != "" {
		kept := rs[:0:0]
		for _, r := range rs {
			if r.divider != "" || strings.Contains(strings.ToLower(r.find), f) {
				r.indent = 0
				kept = append(kept, r)
			}
		}
		rs = kept
	}
	if n := m.lists[m.view].sort; n > 0 && n <= len(sorts[m.view]) {
		by := sorts[m.view][n-1]
		end := len(rs)
		for i, r := range rs { // what stands below a divider keeps its order
			if r.divider != "" {
				end = i
				break
			}
		}
		for i := range rs[:end] {
			rs[i].indent = 0
		}
		sort.SliceStable(rs[:end], func(i, j int) bool { return rs[i].sort[by] > rs[j].sort[by] })
	}
	// A divider with nothing under it goes.
	if n := len(rs); n > 0 && rs[n-1].divider != "" {
		rs = rs[:n-1]
	}
	return rs
}
