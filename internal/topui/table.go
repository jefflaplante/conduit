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
	// sort holds a number for a column that is not sorted by its text.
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
	l := m.lists[m.view]
	for i, c := range cols {
		k, end := bold(250), xs[i]+textWidth(c.title)
		if c.right {
			end = xs[i] + ws[i]
		}
		arrow := "▲"
		if l.desc() {
			arrow = "▼"
		}
		if c.title == l.by {
			k = bold(cWhite)
			g.put(y, min(end, g.w-1), arrow, k) // between the columns when there is no room in it
		}
		if c.right {
			g.right(y, end-1, c.title, k)
		} else {
			g.put(y, xs[i], c.title, k)
		}
		if c.title == l.by { // between the columns when there is no room in it
			g.put(y, min(end, g.w-1), arrow, k)
		}
	}
	y++
	h--
	if len(rows) == 0 {
		t := "Nothing here."
		if m.view == viewFailed {
			t = m.noFailures()
		}
		if m.view == viewSkills {
			t = "No skills yet. a adds one."
		}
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
var treeCol = [viewCount]int{viewTurns: 0, viewProcs: 7, viewModels: -1, viewPlugins: -1, viewServices: -1, viewJobs: -1, viewFiles: -1, viewAI: -1, viewFailed: -1, viewSkills: -1}

// smallFirst are the numbers whose low end is the interesting one; other
// numbers start with the highest, and texts with A.
var smallFirst = [viewCount]map[string]bool{
	viewProcs:  {"PID": true},
	viewJobs:   {"NEXT": true, "LAST": true},
	viewFiles:  {"CHANGED": true},
	viewSkills: {"CHANGED": true},
	viewFailed: {"LAST": true, "SINCE": true},
}

// desc reports whether the list runs from high to low.
func (l listState) desc() bool { return l.high != l.flip }

// cols are the current view's columns at this width, for a row's cells as
// they are drawn, and the place of each in the row as it is made.
func (m Model) cols() ([]col, []int) {
	var all []col
	switch m.view {
	case viewTurns:
		if m.wide() {
			all = turnCols
			break
		}
		return turnColsShort, []int{0, 3, 4, 7, 8, 9}
	case viewProcs:
		all = procCols
	case viewModels:
		all = modelCols
	case viewPlugins:
		all = pluginCols
	case viewServices:
		all = serviceCols
		if !m.wide() {
			all = all[:3]
		}
	case viewJobs:
		return m.jobCols()
	case viewFiles:
		return m.fileCols()
	case viewAI:
		return m.aiCols()
	case viewSkills:
		return m.skillCols()
	case viewFailed:
		return m.failureCols()
	}
	at := make([]int, len(all))
	for i := range at {
		at[i] = i
	}
	return all, at
}

// nextSort goes to the next column on the screen; after the last comes the
// list's own order. Most lists open with their liveliest figures sorted by
// themselves, so the first column is where it starts.
func (m *Model) nextSort(rows []row) {
	l := &m.lists[m.view]
	cols, at := m.cols()
	xs, ws := place(cols, m.w)
	seen := 0 // columns past the right edge are not offered
	for i, c := range cols {
		end := xs[i] + 1
		if c.right {
			end = xs[i] + ws[i]
		}
		if end < m.w {
			seen = i + 1
		}
	}
	cols = cols[:seen]
	next := 0
	for i, c := range cols {
		if c.title == l.by {
			next = i + 1
		}
	}
	l.by, l.col, l.high, l.flip = "", 0, false, false
	if next < len(cols) {
		l.by, l.col = cols[next].title, at[next]
		l.high = numeric(rows, l.by) && !smallFirst[m.view][l.by]
	}
}

func numeric(rows []row, by string) bool {
	for _, r := range rows {
		if _, ok := r.sort[by]; ok {
			return true
		}
	}
	return false
}

// order sorts one stretch of rows. What a column does not know comes last,
// whichever way it runs.
func (l listState) order(rs []row) {
	num, down := numeric(rs, l.by), l.desc()
	text := func(r row) string {
		if l.col < len(r.cells) {
			return strings.ToLower(r.cells[l.col].s)
		}
		return ""
	}
	sort.SliceStable(rs, func(i, j int) bool {
		if num {
			a, oka := rs[i].sort[l.by]
			b, okb := rs[j].sort[l.by]
			if oka != okb {
				return oka
			}
			if down {
				a, b = b, a
			}
			return a < b
		}
		a, b := text(rs[i]), text(rs[j])
		if (a == "") != (b == "") {
			return b == ""
		}
		if down {
			a, b = b, a
		}
		return a < b
	})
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
	case viewFiles:
		rs = m.fileRows()
	case viewAI:
		rs = m.aiRows()
	case viewSkills:
		rs = m.skillRows()
	case viewFailed:
		rs = m.failureRows()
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
	if l := m.lists[m.view]; l.by != "" {
		from := 0
		for i := 0; i <= len(rs); i++ { // each part between dividers by itself
			if i == len(rs) || rs[i].divider != "" {
				l.order(rs[from:i])
				from = i + 1
			} else {
				rs[i].indent = 0
			}
		}
	}
	// A divider with nothing under it goes.
	kept := rs[:0:0]
	for i, r := range rs {
		if r.divider == "" || i+1 < len(rs) && rs[i+1].divider == "" {
			kept = append(kept, r)
		}
	}
	rs = kept
	return rs
}
