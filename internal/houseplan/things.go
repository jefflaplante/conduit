package houseplan

import (
	"math"
	"sort"
)

// thing is a piece of furniture or a fixture: its outline and what it is.
type thing struct {
	typ         string
	ring        ring
	bottom, top float64 // above the floor
	front       *Point
	fixture     bool
	round       bool
}

// flight is a straight run of drawn steps. Polycam draws them from the top
// down, which is how the way up is known.
type flight struct {
	low, high Point // the middles of its two ends
	width     float64
}

// layersOf says where Polycam draws a type. An empty answer: anywhere.
func layersOf(typ string) map[string]bool {
	switch typ {
	case "cabinet", "sink", "toilet", "bathtub", "fireplace", "shower":
		return map[string]bool{"Objects-Fixtures": true}
	case "bed", "sofa single", "sofa double", "sofa extension", "chair", "dining chair", "task chair", "bar stool",
		"dining table", "coffee table", "side table", "desk":
		return map[string]bool{"Objects-Furniture": true}
	}
	return nil
}

// findThings finds where the drawing has the things of the table. The
// drawing has only loose lines, but it has those of one thing in a row: so a
// thing is the run of lines whose rectangle has just its width and depth.
// It returns those it did not find.
func (f *scanned) findThings() []size {
	type hit struct {
		thing  int
		layer  string
		from   int
		to     int // the last line
		ring   ring
		weight float64
	}
	want := f.table.things
	limit := 0.0
	for _, s := range want {
		limit = math.Max(limit, math.Max(s.w, s.d))
	}
	where := map[string]ring{}
	for _, r := range f.rooms {
		where[r.name] = r.ring
	}
	var hits []hit
	layers := make([]string, 0, len(f.lines))
	for l := range f.lines {
		layers = append(layers, l)
	}
	sort.Strings(layers)
	for _, layer := range layers {
		paths := f.lines[layer]
		type span struct{ lo, hi Point }
		spans := make([]span, len(paths))
		for _, u := range directions(paths) {
			v := u.left()
			for i, q := range paths {
				turned := make([]Point, len(q))
				for k, p := range q {
					turned[k] = Point{p.dot(u), p.dot(v)}
				}
				spans[i].lo, spans[i].hi = bounds(turned)
			}
			for i := range paths {
				lo, hi := Point{math.Inf(1), math.Inf(1)}, Point{math.Inf(-1), math.Inf(-1)}
				last := map[int]int{} // thing -> index in hits
				weight := 0.0
				for j := i; j < len(paths); j++ {
					grown := false
					lines := float64(len(paths[j]) - 1)
					weight += lines
					for k := range lo {
						if c := spans[j].lo[k]; c < lo[k]-1e-6 {
							lo[k], grown = c, true
						}
						if c := spans[j].hi[k]; c > hi[k]+1e-6 {
							hi[k], grown = c, true
						}
					}
					w := hi.sub(lo)
					if math.Max(w[0], w[1]) > limit+.03 {
						break
					}
					if !grown {
						// The run goes on inside the same rectangle.
						for _, h := range last {
							if hits[h].to == j-1 {
								hits[h].to, hits[h].weight = j, hits[h].weight+lines
							}
						}
						continue
					}
					clear(last)
					c := u.times((lo[0] + hi[0]) / 2).add(v.times((lo[1] + hi[1]) / 2))
					for n, s := range want {
						if s.typ == "stairs" {
							continue
						}
						if in := layersOf(s.typ); in != nil && !in[layer] {
							continue
						}
						off := math.Abs(w[0]-s.w) + math.Abs(w[1]-s.d)
						along := v // its depth
						if o := math.Abs(w[1]-s.w) + math.Abs(w[0]-s.d); o < off {
							off, along = o, u
						}
						if off > .034 {
							continue
						}
						if r, ok := where[s.room]; ok && !r.contains(c) && r.far(c) > .3 {
							continue
						}
						last[n] = len(hits)
						hits = append(hits, hit{n, layer, i, j, box(c, s.w, s.d, along), weight - off*100})
					}
				}
			}
		}
	}
	// The run with the most lines is the thing itself; shorter ones are
	// parts of something else that happen to have its size.
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].weight > hits[j].weight })
	done := map[int]bool{}
	taken := map[string][]bool{}
	for l, s := range f.lines {
		taken[l] = make([]bool, len(s))
	}
	for _, h := range hits {
		if done[h.thing] {
			continue
		}
		free := true
		for i := h.from; i <= h.to && free; i++ {
			free = !taken[h.layer][i]
		}
		if !free {
			continue
		}
		done[h.thing] = true
		for i := h.from; i <= h.to; i++ {
			taken[h.layer][i] = true
		}
		s := want[h.thing]
		t := thing{typ: s.typ, ring: h.ring, top: s.h, fixture: h.layer != "Objects-Furniture"}
		switch s.typ {
		case "tv":
			t.bottom, t.top = .75, .75+s.h
		case "sink":
			t.bottom, t.top = math.Max(0, .85-s.h), math.Max(.85, s.h)
		case "dining table":
			// Polycam calls every small table so.
			if math.Max(s.w, s.d) < 1.1 {
				t.typ = "side table"
			}
		}
		f.things = append(f.things, t)
	}
	var left []size
	for i, s := range want {
		if !done[i] && s.typ != "stairs" {
			left = append(left, s)
		}
	}
	return left
}

// directions are the ways the longer lines run, a quarter turn apart taken
// as one.
func directions(paths [][]Point) []Point {
	type bin struct{ sum, weight float64 }
	bins := map[int]bin{}
	var segs []segment
	for _, q := range paths {
		for i := 0; i+1 < len(q); i++ {
			segs = append(segs, segment{q[i], q[i+1]})
		}
	}
	for _, s := range segs {
		l := s.length()
		if l < .12 {
			continue
		}
		d := s.b.sub(s.a)
		a := math.Mod(math.Atan2(d[1], d[0])*180/math.Pi+360, 90)
		if a > 89.75 {
			a -= 90
		}
		k := int(math.Round(a * 2))
		b := bins[k]
		bins[k] = bin{b.sum + a*l, b.weight + l}
	}
	keys := make([]int, 0, len(bins))
	for k := range bins {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := bins[keys[i]], bins[keys[j]]
		return a.weight > b.weight || a.weight == b.weight && keys[i] < keys[j]
	})
	var out []Point
	for _, k := range keys {
		a := bins[k].sum / bins[k].weight * math.Pi / 180
		out = append(out, Point{math.Cos(a), math.Sin(a)})
	}
	return out
}

// flights finds the stairs: steps drawn one after the other as rectangles.
func (f *scanned) flights() []flight {
	var segs []segment
	for _, q := range f.lines["Objects-Fixtures"] {
		for i := 0; i+1 < len(q); i++ {
			segs = append(segs, segment{q[i], q[i+1]})
		}
	}
	type step struct {
		at    Point
		tread segment
		run   Point // from its first edge to its third
	}
	var steps []step
	for i := 0; i+3 < len(segs); i++ {
		s := segs[i : i+4]
		ok := true
		for k := range s {
			ok = ok && s[k].b.near(s[(k+1)%4].a, .003)
		}
		w, d := s[0].length(), s[1].length()
		if !ok || math.Abs(w-s[2].length()) > .01 || math.Abs(d-s[3].length()) > .01 || w < .55 || d < .18 || d > .6 || w < d {
			continue
		}
		steps = append(steps, step{s[0].a.mid(s[2].a), s[0], s[1].b.sub(s[1].a)})
		i += 3
	}
	var out []flight
	for i := 0; i < len(steps); {
		j := i
		for j+1 < len(steps) && steps[j+1].at.near(steps[j].at.add(steps[j].run), .02) &&
			math.Abs(steps[j+1].tread.length()-steps[j].tread.length()) < .02 {
			j++
		}
		if j > i {
			a, b := steps[i], steps[j]
			out = append(out, flight{high: a.at.sub(a.run.times(.5)), low: b.at.add(b.run.times(.5)), width: a.tread.length()})
		}
		i = j + 1
	}
	return out
}
