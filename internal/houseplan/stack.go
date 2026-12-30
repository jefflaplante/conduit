package houseplan

import (
	"math"
	"sort"
)

// field is how far each spot is from the walls of the floor below.
type field struct {
	lo           Point
	nx, ny       int
	outer, inner []float32 // 1 on the wall, 0 from reach on
	in           []bool
}

const (
	cell  = .05
	reach = .3
)

func newField(rooms []ring) *field {
	outer, inner := outline(rooms)
	var all []Point
	for _, r := range rooms {
		all = append(all, r...)
	}
	lo, hi := bounds(all)
	lo, hi = lo.sub(Point{1, 1}), hi.add(Point{1, 1})
	f := &field{lo: lo, nx: int((hi[0]-lo[0])/cell) + 1, ny: int((hi[1]-lo[1])/cell) + 1}
	fill := func(segs []segment) []float32 {
		g := make([]float32, f.nx*f.ny)
		for _, s := range segs {
			a, b := bounds([]Point{s.a, s.b})
			i0, i1 := int((a[0]-reach-lo[0])/cell), int((b[0]+reach-lo[0])/cell)
			j0, j1 := int((a[1]-reach-lo[1])/cell), int((b[1]+reach-lo[1])/cell)
			for i := i0; i <= i1; i++ {
				for j := j0; j <= j1; j++ {
					v := float32(1 - s.far(lo.add(Point{float64(i) * cell, float64(j) * cell}))/reach)
					if k := i*f.ny + j; v > g[k] {
						g[k] = v
					}
				}
			}
		}
		return g
	}
	f.outer, f.inner = fill(outer), fill(inner)
	f.in = make([]bool, f.nx*f.ny)
	for i := 0; i < f.nx; i++ {
		for j := 0; j < f.ny; j++ {
			p := lo.add(Point{float64(i) * cell, float64(j) * cell})
			for _, r := range rooms {
				if r.contains(p) {
					f.in[i*f.ny+j] = true
					break
				}
			}
		}
	}
	return f
}

func (f *field) cell(p Point) int {
	i, j := int((p[0]-f.lo[0])/cell+.5), int((p[1]-f.lo[1])/cell+.5)
	if p[0] < f.lo[0] || p[1] < f.lo[1] || i >= f.nx || j >= f.ny {
		return -1
	}
	return i*f.ny + j
}

func samples(segs []segment, step float64) []Point {
	var o []Point
	for _, s := range segs {
		n := max(1, int(s.length()/step+.5))
		for i := 0; i < n; i++ {
			o = append(o, s.a.add(s.b.sub(s.a).times((float64(i)+.5)/float64(n))))
		}
	}
	return o
}

// fit is a way to lay a floor over the one below. Its score is 1 when every
// outer wall stands on an outer wall.
type fit struct {
	m     motion
	score float64
}

// stack finds how the floor lies over the one below: the turn and the place
// where its walls stand on walls. sure is false when another place is
// nearly as good.
func stack(below, rooms []ring, quarters []int) (best fit, sure bool) {
	f := newField(below)
	outer, inner := outline(rooms)
	var body []Point
	for _, r := range rooms {
		lo, hi := bounds(r)
		for x := lo[0] + .25; x < hi[0]; x += .5 {
			for y := lo[1] + .25; y < hi[1]; y += .5 {
				if p := (Point{x, y}); r.contains(p) {
					body = append(body, p)
				}
			}
		}
	}
	po, pi := samples(outer, .15), samples(inner, .3)
	value := func(qo, qi, qb []Point, by Point) float64 {
		var o, i, b float64
		for _, p := range qo {
			if c := f.cell(p.add(by)); c >= 0 {
				o += math.Max(float64(f.outer[c]), .5*float64(f.inner[c]))
			}
		}
		for _, p := range qi {
			if c := f.cell(p.add(by)); c >= 0 {
				i += math.Max(float64(f.outer[c]), float64(f.inner[c]))
			}
		}
		for _, p := range qb {
			if c := f.cell(p.add(by)); c < 0 || !f.in[c] {
				b++
			}
		}
		v := o / math.Max(1, float64(len(qo)))
		if len(qi) > 0 {
			v = .8*v + .2*i/float64(len(qi))
		}
		return v - .6*b/math.Max(1, float64(len(qb)))
	}
	var fits []fit
	hi := f.lo.add(Point{float64(f.nx) * cell, float64(f.ny) * cell})
	for _, q := range quarters {
		m := motion{quarter: q}
		qo, qi, qb := m.all(po), m.all(pi), m.all(body)
		c := middle(qo)
		try := func(from, to Point, step float64) []fit {
			var o []fit
			for x := from[0]; x <= to[0]; x += step {
				for y := from[1]; y <= to[1]; y += step {
					by := Point{x, y}
					o = append(o, fit{motion{q, by}, value(qo, qi, qb, by)})
				}
			}
			sort.SliceStable(o, func(i, j int) bool { return o[i].score > o[j].score })
			return o
		}
		// Coarsely everywhere, then finely around the best few places.
		var places []fit
		for _, a := range try(f.lo.sub(c), hi.sub(c), .15) {
			if len(places) == 6 {
				break
			}
			apart := true
			for _, b := range places {
				apart = apart && !a.m.by.near(b.m.by, .6)
			}
			if apart {
				places = append(places, a)
			}
		}
		for _, a := range places {
			d := Point{.15, .15}
			b := try(a.m.by.sub(d), a.m.by.add(d), .025)[0]
			fits = append(fits, b)
		}
	}
	sort.SliceStable(fits, func(i, j int) bool { return fits[i].score > fits[j].score })
	best, sure = fits[0], fits[0].score > .5
	for _, o := range fits[1:] {
		if (o.m.quarter != best.m.quarter || !o.m.by.near(best.m.by, .5)) && o.score > .85*best.score {
			sure = false
		}
	}
	return best, sure
}
