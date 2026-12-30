package topui

import (
	"strings"
	"unicode"

	"github.com/charmbracelet/lipgloss"
)

// Colours of the 256-colour palette, those of the chat screen
// (internal/tui/styles.go). 0 is "the terminal's own" for a background.
const (
	cText  uint8 = 252
	cMuted uint8 = 245
	cRule  uint8 = 240
	cMain  uint8 = 213 // output, writing
	cRead  uint8 = 75  // reading a prompt
	cOK    uint8 = 76
	cWarn  uint8 = 214
	cCrit  uint8 = 203
	cLabel uint8 = 81
	cWhite uint8 = 15

	bgSel  uint8 = 62
	bgBar  uint8 = 235
	bgHead uint8 = 238
	bgBox  uint8 = 234
	bgStop uint8 = 160
)

// ink is how a cell is drawn.
type ink struct {
	fg, bg uint8
	bold   bool
}

func fg(c uint8) ink         { return ink{fg: c} }
func bold(c uint8) ink       { return ink{fg: c, bold: true} }
func (k ink) on(b uint8) ink { k.bg = b; return k }

// cell is one place on the screen. A wide character takes two: the second
// has r = 0.
type cell struct {
	r rune
	ink
}

// grid is a screen of cells. Writing outside it is cut off, so a layout
// that does not fit loses text and never wraps.
type grid struct {
	w, h  int
	cells []cell
}

func newGrid(w, h int) *grid {
	g := &grid{w: w, h: h, cells: make([]cell, w*h)}
	for i := range g.cells {
		g.cells[i] = cell{' ', fg(cText)}
	}
	return g
}

// runeWidth is 0 for what must not be drawn: control characters, and the
// joiners that would make one glyph out of several cells.
func runeWidth(r rune) int {
	if r < 0x7f {
		if r < ' ' {
			return 0
		}
		return 1
	}
	if r == 0x7f || !unicode.IsPrint(r) {
		return 0
	}
	if r < 0x300 || (r >= 0x2010 && r <= 0x25ff) {
		return 1
	}
	return min(lipgloss.Width(string(r)), 2)
}

func textWidth(s string) int {
	n := 0
	for _, r := range s {
		n += runeWidth(r)
	}
	return n
}

// cut shortens s to w cells, with an ellipsis when something is lost.
func cut(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if textWidth(s) <= w {
		return s
	}
	n := 0
	for i, r := range s {
		if n+runeWidth(r) > w-1 {
			return s[:i] + "…"
		}
		n += runeWidth(r)
	}
	return s
}

// put writes s at (y, x) and returns the column after it. An ink without a
// background keeps the one that is there.
func (g *grid) put(y, x int, s string, k ink) int {
	for _, r := range s {
		w := runeWidth(r)
		if w == 0 {
			continue
		}
		if y >= 0 && y < g.h && x >= 0 && x+w <= g.w {
			// Half of a wide character left over becomes a space.
			at := y*g.w + x
			if g.cells[at].r == 0 {
				g.cells[at-1].r = ' '
			}
			if x+w < g.w && g.cells[at+w].r == 0 {
				g.cells[at+w].r = ' '
			}
			for i := range w {
				c := &g.cells[at+i]
				b := k.bg
				if b == 0 {
					b = c.bg
				}
				*c = cell{r, ink{k.fg, b, k.bold}}
				if i > 0 {
					c.r = 0
				}
			}
		}
		x += w
	}
	return x
}

// right writes s so that it ends at column x.
func (g *grid) right(y, x int, s string, k ink) { g.put(y, x-textWidth(s)+1, s, k) }

// part is one stretch of text in its ink.
type part struct {
	s string
	k ink
}

// seq writes parts one after the other.
func (g *grid) seq(y, x int, parts ...part) int {
	for _, p := range parts {
		x = g.put(y, x, p.s, p.k)
	}
	return x
}

// fill gives the cells x0 to x1 (not included) of a line a background.
func (g *grid) fill(y, x0, x1 int, bg uint8) {
	if y < 0 || y >= g.h {
		return
	}
	for x := max(x0, 0); x < min(x1, g.w); x++ {
		g.cells[y*g.w+x].bg = bg
	}
}

// rule draws a line from x to the right edge.
func (g *grid) rule(y, x int) { g.put(y, x, strings.Repeat("─", max(g.w-1-x, 0)), fg(cRule)) }

// box clears a frame's inside and draws it.
func (g *grid) box(y0, x0, y1, x1 int, k ink) {
	for y := max(y0, 0); y <= min(y1, g.h-1); y++ {
		if x0 > 0 && g.cells[y*g.w+x0].r == 0 {
			g.cells[y*g.w+x0-1].r = ' '
		}
		if x1+1 < g.w && g.cells[y*g.w+x1+1].r == 0 {
			g.cells[y*g.w+x1+1].r = ' '
		}
		for x := max(x0, 0); x <= min(x1, g.w-1); x++ {
			g.cells[y*g.w+x] = cell{' ', fg(cText).on(k.bg)}
		}
	}
	line := strings.Repeat("─", max(x1-x0-1, 0))
	g.put(y0, x0, "┌"+line+"┐", k)
	g.put(y1, x0, "└"+line+"┘", k)
	for y := y0 + 1; y < y1; y++ {
		g.put(y, x0, "│", k)
		g.put(y, x1, "│", k)
	}
}

// dim greys everything out, for a box on top.
func (g *grid) dim() {
	for i := range g.cells {
		c := &g.cells[i]
		c.fg, c.bold = 239, false
		if c.bg != 0 {
			c.bg = 236
		}
	}
}

// seg is a coloured part of a meter.
type seg struct {
	frac float64
	c    uint8
}

// meter draws htop's bar: label[||||||   text].
func (g *grid) meter(y, x int, label string, segs []seg, text string, width int) {
	g.put(y, x, label, fg(cLabel))
	x += 6
	g.put(y, x, "[", bold(cWhite))
	g.put(y, x+width-1, "]", bold(cWhite))
	inner := width - 2
	text = cut(text, inner)
	room := inner - textWidth(text) - 1
	pos := 0
	for _, s := range segs {
		n := int(s.frac*float64(inner) + 0.5)
		if s.frac > 0 {
			n = max(n, 1)
		}
		for range n {
			if pos < room {
				g.put(y, x+1+pos, "|", fg(s.c))
				pos++
			}
		}
	}
	g.right(y, x+width-2, text, bold(cText))
}

var blocks = []rune(" ▁▂▃▄▅▆▇█")

// chart draws vals as columns rows high, the last line being y+rows-1; one
// value is one column. A value above 0 is always seen.
func (g *grid) chart(y, x, rows int, vals []float64, top float64, c uint8) {
	if top <= 0 {
		return
	}
	for i, v := range vals {
		u := int(v/top*float64(rows*8) + 0.5)
		if v > 0 {
			u = max(u, 1)
		}
		for r := range rows {
			if n := min(u-8*r, 8); n > 0 {
				g.put(y+rows-1-r, x+i, string(blocks[n]), fg(c))
			}
		}
	}
}

// text is the screen without colours, for tests and --once.
func (g *grid) text() string {
	var b strings.Builder
	for y := range g.h {
		var l strings.Builder
		for x := range g.w {
			if r := g.cells[y*g.w+x].r; r != 0 {
				l.WriteRune(r)
			}
		}
		b.WriteString(strings.TrimRight(l.String(), " "))
		if y < g.h-1 {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// painter turns grids into terminal text. It keeps the styles: a screen
// uses a few dozen, thousands of times.
type painter struct {
	r      *lipgloss.Renderer
	styles map[ink]lipgloss.Style
}

func (p *painter) style(k ink) lipgloss.Style {
	s, ok := p.styles[k]
	if !ok {
		s = p.r.NewStyle().Foreground(lipgloss.ANSIColor(k.fg)).Bold(k.bold)
		if k.bg != 0 {
			s = s.Background(lipgloss.ANSIColor(k.bg))
		}
		p.styles[k] = s
	}
	return s
}

func (p *painter) paint(g *grid) string {
	var b, run strings.Builder
	for y := range g.h {
		row := g.cells[y*g.w : (y+1)*g.w]
		cur := row[0].ink
		run.Reset()
		for _, c := range row {
			if c.ink != cur {
				b.WriteString(p.style(cur).Render(run.String()))
				run.Reset()
				cur = c.ink
			}
			if c.r != 0 {
				run.WriteRune(c.r)
			}
		}
		b.WriteString(p.style(cur).Render(run.String()))
		if y < g.h-1 {
			b.WriteByte('\n')
		}
	}
	return b.String()
}
