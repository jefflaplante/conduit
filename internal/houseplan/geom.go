package houseplan

import (
	"math"
	"sort"
)

// Point is a point in metres: in the drawing (right, up) while an export is
// read, and in the plan's frame (north, west) after place.
type Point [2]float64

func (a Point) add(b Point) Point            { return Point{a[0] + b[0], a[1] + b[1]} }
func (a Point) sub(b Point) Point            { return Point{a[0] - b[0], a[1] - b[1]} }
func (a Point) times(k float64) Point        { return Point{a[0] * k, a[1] * k} }
func (a Point) dot(b Point) float64          { return a[0]*b[0] + a[1]*b[1] }
func (a Point) cross(b Point) float64        { return a[0]*b[1] - a[1]*b[0] }
func (a Point) length() float64              { return math.Hypot(a[0], a[1]) }
func (a Point) dist(b Point) float64         { return a.sub(b).length() }
func (a Point) mid(b Point) Point            { return a.add(b).times(.5) }
func (a Point) near(b Point, d float64) bool { return a.dist(b) <= d }

func (a Point) unit() Point {
	if l := a.length(); l > 0 {
		return a.times(1 / l)
	}
	return a
}

// left is the vector turned a quarter counter-clockwise.
func (a Point) left() Point { return Point{-a[1], a[0]} }

type segment struct{ a, b Point }

func (s segment) length() float64 { return s.a.dist(s.b) }

// far is the distance from p to the segment.
func (s segment) far(p Point) float64 {
	d := s.b.sub(s.a)
	l := d.dot(d)
	if l == 0 {
		return p.dist(s.a)
	}
	t := math.Max(0, math.Min(1, p.sub(s.a).dot(d)/l))
	return p.dist(s.a.add(d.times(t)))
}

// ring is a closed outline without the repeated last point.
type ring []Point

func openRing(q []Point) ring {
	for len(q) > 1 && q[0].near(q[len(q)-1], 1e-4) {
		q = q[:len(q)-1]
	}
	return ring(q)
}

func (r ring) edge(i int) segment { return segment{r[i], r[(i+1)%len(r)]} }

func (r ring) signedArea() float64 {
	s := 0.0
	for i := range r {
		e := r.edge(i)
		s += e.a.cross(e.b)
	}
	return s / 2
}

func (r ring) area() float64 { return math.Abs(r.signedArea()) }

// ccw is the ring counter-clockwise.
func (r ring) ccw() ring {
	if r.signedArea() >= 0 {
		return r
	}
	o := make(ring, len(r))
	for i, p := range r {
		o[len(r)-1-i] = p
	}
	return o
}

func (r ring) contains(p Point) bool {
	in := false
	for i := range r {
		a, b := r.edge(i).a, r.edge(i).b
		if (a[1] > p[1]) != (b[1] > p[1]) && p[0] < (b[0]-a[0])*(p[1]-a[1])/(b[1]-a[1])+a[0] {
			in = !in
		}
	}
	return in
}

// far is the distance from p to the outline.
func (r ring) far(p Point) float64 {
	d := math.Inf(1)
	for i := range r {
		d = math.Min(d, r.edge(i).far(p))
	}
	return d
}

func bounds(q []Point) (lo, hi Point) {
	lo, hi = Point{math.Inf(1), math.Inf(1)}, Point{math.Inf(-1), math.Inf(-1)}
	for _, p := range q {
		for k := range p {
			lo[k], hi[k] = math.Min(lo[k], p[k]), math.Max(hi[k], p[k])
		}
	}
	return lo, hi
}

func middle(q []Point) Point {
	lo, hi := bounds(q)
	return lo.mid(hi)
}

func mean(q []Point) Point {
	var s Point
	for _, p := range q {
		s = s.add(p)
	}
	return s.times(1 / float64(len(q)))
}

// inside is the point of the outline farthest from its edges, about: where a
// room's name goes.
func (r ring) inside() Point {
	lo, hi := bounds(r)
	best, score := middle(r), -1.0
	step := math.Max(hi[0]-lo[0], hi[1]-lo[1]) / 24
	for pass := 0; pass < 4; pass++ {
		from, to := lo, hi
		if pass > 0 {
			from, to = best.sub(Point{step * 2, step * 2}), best.add(Point{step * 2, step * 2})
			step /= 3
		}
		for x := from[0]; x <= to[0]; x += step {
			for y := from[1]; y <= to[1]; y += step {
				p := Point{x, y}
				if !r.contains(p) {
					continue
				}
				if d := r.far(p); d > score+1e-9 {
					best, score = p, d
				}
			}
		}
	}
	return best
}

// box is a rectangle w wide and d deep around at, its depth along front.
func box(at Point, w, d float64, front Point) ring {
	f := front.unit().times(d / 2)
	s := front.unit().left().times(w / 2)
	return ring{at.sub(f).sub(s), at.add(f).sub(s), at.add(f).add(s), at.sub(f).add(s)}.ccw()
}

// bar is the rectangle of a wall piece from a to b.
func bar(a, b Point, thick, extra float64) ring {
	u := b.sub(a).unit()
	n := u.left().times(thick / 2)
	a, b = a.sub(u.times(extra)), b.add(u.times(extra))
	return ring{a.sub(n), b.sub(n), b.add(n), a.add(n)}.ccw()
}

func hull(q []Point) ring {
	p := append([]Point(nil), q...)
	sort.Slice(p, func(i, j int) bool { return p[i][0] < p[j][0] || p[i][0] == p[j][0] && p[i][1] < p[j][1] })
	half := func(p []Point) []Point {
		var h []Point
		for _, c := range p {
			for len(h) > 1 && h[len(h)-1].sub(h[len(h)-2]).cross(c.sub(h[len(h)-1])) <= 1e-9 {
				h = h[:len(h)-1]
			}
			h = append(h, c)
		}
		return h[:len(h)-1]
	}
	low := half(p)
	for i, j := 0, len(p)-1; i < j; i, j = i+1, j-1 {
		p[i], p[j] = p[j], p[i]
	}
	return append(low, half(p)...)
}

// motion turns by a multiple of a quarter and then moves.
type motion struct {
	quarter int // counter-clockwise
	by      Point
}

func (m motion) at(p Point) Point {
	for i := 0; i < m.quarter&3; i++ {
		p = p.left()
	}
	return p.add(m.by)
}

func (m motion) all(q []Point) []Point {
	o := make([]Point, len(q))
	for i, p := range q {
		o[i] = m.at(p)
	}
	return o
}

// outline tells the edges that only one of the rooms has (outer) from those
// two of them have in common (shared): Polycam's rooms share the middle line
// of the wall between them.
func outline(rooms []ring) (outer, shared []segment) {
	const snap = .012
	var all []Point
	pin := func(p Point) Point {
		for _, q := range all {
			if p.near(q, snap) {
				return q
			}
		}
		all = append(all, p)
		return p
	}
	set := make([]ring, len(rooms))
	for i, r := range rooms {
		for _, p := range r.ccw() {
			set[i] = append(set[i], pin(p))
		}
	}
	edges := map[segment]bool{}
	for _, r := range set {
		for i := range r {
			e := r.edge(i)
			// Split at the corners of the others that lie on it.
			on := []Point{e.a}
			for _, p := range all {
				if p != e.a && p != e.b && e.far(p) < snap {
					on = append(on, p)
				}
			}
			sort.Slice(on, func(i, j int) bool { return on[i].dist(e.a) < on[j].dist(e.a) })
			on = append(on, e.b)
			for k := 0; k+1 < len(on); k++ {
				a, b := on[k], on[k+1]
				if a == b {
					continue
				}
				if edges[segment{b, a}] {
					delete(edges, segment{b, a})
					shared = append(shared, segment{a, b})
				} else {
					edges[segment{a, b}] = true
				}
			}
		}
	}
	for e := range edges {
		outer = append(outer, e)
	}
	sort.Slice(outer, func(i, j int) bool {
		a, b := outer[i], outer[j]
		if a.a != b.a {
			return a.a[0] < b.a[0] || a.a[0] == b.a[0] && a.a[1] < b.a[1]
		}
		return a.b[0] < b.b[0] || a.b[0] == b.b[0] && a.b[1] < b.b[1]
	})
	return outer, shared
}

// union joins rooms that share edges to one, and returns those edges.
func union(rooms []ring) (ring, []segment) {
	starts, shared := outline(rooms)
	// Follow what is left; the largest loop is the outline.
	next := map[Point][]Point{}
	for _, e := range starts {
		next[e.a] = append(next[e.a], e.b)
	}
	var best ring
	for _, e := range starts {
		var loop ring
		for p := e.a; len(next[p]) > 0; {
			q := next[p][0]
			next[p] = next[p][1:]
			loop = append(loop, p)
			p = q
		}
		if len(loop) > 2 && (best == nil || loop.area() > best.area()) {
			best = loop
		}
	}
	return best.straight(), shared
}

// straight drops corners that are none.
func (r ring) straight() ring {
	var o ring
	for i, p := range r {
		a, b := r[(i+len(r)-1)%len(r)], r[(i+1)%len(r)]
		if (segment{a, b}).far(p) > .004 {
			o = append(o, p)
		}
	}
	if len(o) < 3 {
		return r
	}
	return o
}

// overlap is about the area two outlines share.
func overlap(a, b ring) float64 {
	const step = .1
	lo, hi := bounds(a)
	l2, h2 := bounds(b)
	n := 0
	for x := math.Max(lo[0], l2[0]) + step/2; x < math.Min(hi[0], h2[0]); x += step {
		for y := math.Max(lo[1], l2[1]) + step/2; y < math.Min(hi[1], h2[1]); y += step {
			if p := (Point{x, y}); a.contains(p) && b.contains(p) {
				n++
			}
		}
	}
	return float64(n) * step * step
}
