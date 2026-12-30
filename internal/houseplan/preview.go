package houseplan

import (
	"bytes"
	"fmt"
	"html"
	"math"
	"strings"
)

// preview draws every floor with a metre grid, to check the plan and to read
// off the spots the fixes want. North is up. A page of its own: no scripts
// from elsewhere, nothing is sent.
func (b *builder) preview() []byte {
	var all []Point
	for _, f := range b.floors {
		for _, r := range f.rooms {
			all = append(all, r.ring...)
		}
		for _, w := range f.walls {
			all = append(all, w...)
		}
	}
	lo, hi := bounds(all)
	lo, hi = Point{math.Floor(lo[0]) - 1, math.Floor(lo[1]) - 1}, Point{math.Ceil(hi[0]) + 1, math.Ceil(hi[1]) + 1}
	// On the page west is left and north is up.
	pt := func(p Point) string { return fmt.Sprintf("%.3f %.3f", -p[1], -p[0]) }
	d := func(q []Point, shut bool) string {
		s := make([]string, len(q))
		for i, p := range q {
			s[i] = pt(p)
		}
		o := "M" + strings.Join(s, "L")
		if shut {
			o += "Z"
		}
		return o
	}
	var o bytes.Buffer
	o.WriteString(`<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>House plan preview</title><style>
body{margin:0;padding:24px;background:#0b1622;color:#d7e6f0;font:15px/1.5 system-ui,sans-serif}h1{font-size:20px;margin:0}h2{font-size:17px;margin:32px 0 8px}
p{max-width:70ch}svg{width:100%;max-height:85vh;background:#0e1d2c;touch-action:manipulation}ul{max-width:80ch}
.g{stroke:#1d3549;stroke-width:.012}.m{stroke:#2f5470;stroke-width:.02}.n{fill:#6f93ab;font-size:.26px;text-anchor:middle}
.r{fill:#13293c}.w{fill:#c7e6f5}.d{fill:#0e1d2c;stroke:#e8a33d;stroke-width:.03}.v{fill:#0e1d2c;stroke:#55c3f0;stroke-width:.03}.o{fill:#13293c;stroke:#7f9bae;stroke-width:.02}
.l{fill:none;stroke:#e8a33d;stroke-width:.02}.f{fill:none;stroke:#5c7f97;stroke-width:.02}.s{fill:none;stroke:#9fd08b;stroke-width:.025}.b{fill:none;stroke:#d56b8f;stroke-width:.035;stroke-dasharray:.12 .1}
.t{fill:#fff;font-size:.3px;text-anchor:middle}.k{fill:#8fb0c5;font-size:.15px;text-anchor:middle}
#at{position:fixed;right:16px;bottom:16px;background:#e8a33d;color:#111;padding:6px 12px;font-variant-numeric:tabular-nums}</style>
<h1>House plan preview</h1><p>North is up. The numbers are metres north (left edge) and west (bottom edge); point at a spot to read them for the fixes file. `)
	o.WriteString(`Orange: doors. Blue: windows. Green: stairs, a dot on the lowest step. Pink, dashed: the walls of the floor below.</p>`)
	if len(b.notes) > 0 {
		o.WriteString("<h2>To check</h2><ul>")
		for _, n := range b.notes {
			o.WriteString("<li>" + html.EscapeString(n) + "</li>")
		}
		o.WriteString("</ul>")
	}
	for i, f := range b.floors {
		fmt.Fprintf(&o, "<h2>%s</h2><svg viewBox=\"%.2f %.2f %.2f %.2f\" role=\"img\" aria-label=\"%s\">", html.EscapeString(f.name), -hi[1], -hi[0], hi[1]-lo[1], hi[0]-lo[0], html.EscapeString(f.name))
		draw := func(class string, q []Point, shut bool) {
			fmt.Fprintf(&o, `<path class="%s" d="%s"/>`, class, d(q, shut))
		}
		for _, r := range f.rooms {
			draw("r", r.ring, true)
		}
		for x := lo[0]; x <= hi[0]; x++ {
			fmt.Fprintf(&o, `<path class="%s" d="%s"/>`, gridClass(x), d([]Point{{x, lo[1]}, {x, hi[1]}}, false))
			fmt.Fprintf(&o, `<text class="n" x="%.2f" y="%.2f">%d</text>`, -hi[1]+.4, -x+.09, int(x))
		}
		for y := lo[1]; y <= hi[1]; y++ {
			fmt.Fprintf(&o, `<path class="%s" d="%s"/>`, gridClass(y), d([]Point{{lo[0], y}, {hi[0], y}}, false))
			fmt.Fprintf(&o, `<text class="n" x="%.2f" y="%.2f">%d</text>`, -y, -lo[0]-.15, int(y))
		}
		for _, t := range f.things {
			draw("f", t.ring, true)
			c := middle(t.ring)
			fmt.Fprintf(&o, `<text class="k" x="%.3f" y="%.3f">%s</text>`, -c[1], -c[0]+.05, html.EscapeString(t.typ))
		}
		if i+1 < len(b.floors) {
			for _, c := range chains(f.flights) {
				all := steps(c, max(2, int(math.Round((b.at(b.floors[i+1].base)-b.at(f.base))/.185))))
				for _, s := range all {
					draw("s", s, true)
				}
				m := mean(all[0])
				fmt.Fprintf(&o, `<circle cx="%.3f" cy="%.3f" r=".09" fill="#9fd08b"/>`, -m[1], -m[0])
			}
		}
		for _, w := range f.walls {
			draw("w", w, true)
		}
		for _, set := range []struct {
			class string
			all   []passage
		}{{"o", f.openings}, {"d", f.doors}, {"v", f.windows}} {
			for _, p := range set.all {
				if p.fill != nil {
					draw(set.class, p.fill, true)
				} else if set.class == "d" {
					draw("l", p.line, false)
				}
			}
		}
		if i > 0 {
			outer, _ := outline(rings(b.floors[i-1].rooms))
			for _, e := range outer {
				draw("b", []Point{e.a, e.b}, false)
			}
		}
		for _, r := range f.rooms {
			c := r.ring.inside()
			fmt.Fprintf(&o, `<text class="t" x="%.3f" y="%.3f">%s</text>`, -c[1], -c[0]+.1, html.EscapeString(r.name))
		}
		o.WriteString("</svg>")
	}
	o.WriteString(`<div id="at" hidden></div><script>
const at=document.getElementById("at");for(const s of document.querySelectorAll("svg"))for(const k of ["pointermove","pointerdown"])s.addEventListener(k,e=>{
const p=new DOMPoint(e.clientX,e.clientY).matrixTransform(s.getScreenCTM().inverse());at.hidden=false;at.textContent="["+(-p.y).toFixed(2)+", "+(-p.x).toFixed(2)+"]"})
</script></html>
`)
	return o.Bytes()
}

func gridClass(v float64) string {
	if math.Mod(v, 5) == 0 {
		return "m"
	}
	return "g"
}
