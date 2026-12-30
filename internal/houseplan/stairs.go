package houseplan

import (
	"fmt"
	"math"
	"sort"
)

// stairs keeps of each floor's flights those that lead up from it. Polycam
// draws the top steps of a flight on the floor above as well.
func (b *builder) stairs() error {
	for i, f := range b.floors {
		if f.fix.Stairs != nil {
			f.flights = nil
			for j, q := range *f.fix.Stairs {
				if q.Width <= .3 || q.From.point().near(q.To.point(), .3) {
					return fmt.Errorf("fixes: %s: stairs[%d]: needs from, to and width", f.name, j)
				}
				f.flights = append(f.flights, flight{q.From.point(), q.To.point(), float64(q.Width)})
			}
			if i == len(b.floors)-1 && len(f.flights) > 0 {
				return fmt.Errorf("fixes: %s: its stairs lead to no floor", f.name)
			}
			continue
		}
		if i == len(b.floors)-1 {
			f.flights = nil
			continue
		}
		var keep []flight
		for _, q := range f.flights {
			low := false
			for _, o := range below(b.floors, i) {
				r := bar(o.low, o.high, o.width, .6)
				low = low || r.contains(q.low.mid(q.high)) || r.contains(q.low) && r.contains(q.high)
			}
			if !low {
				keep = append(keep, q)
			}
		}
		f.flights = keep
		if len(keep) == 0 && f.scan != nil {
			b.note(`%s: no stairs up were found. "stairs" in the fixes adds them`, f.name)
		}
	}
	return nil
}

func below(floors []*storeyPlan, i int) []flight {
	if i == 0 {
		return nil
	}
	return floors[i-1].flights
}

// chains puts flights that follow each other round a corner in order.
func chains(all []flight) [][]flight {
	next, prev := map[int]int{}, map[int]int{}
	type link struct {
		a, b int
		d    float64
	}
	var links []link
	for i, a := range all {
		for j, b := range all {
			if d := a.high.dist(b.low); i != j && d < 1.6 {
				links = append(links, link{i, j, d})
			}
		}
	}
	sort.SliceStable(links, func(i, j int) bool { return links[i].d < links[j].d })
	for _, l := range links {
		_, x := next[l.a]
		_, y := prev[l.b]
		if x || y {
			continue
		}
		loop := false
		for k, ok := l.b, true; ok && !loop; k, ok = next[k] {
			loop = k == l.a
		}
		if !loop {
			next[l.a], prev[l.b] = l.b, l.a
		}
	}
	var out [][]flight
	for i := range all {
		if _, ok := prev[i]; ok {
			continue
		}
		var c []flight
		for k, ok := i, true; ok; k, ok = next[k] {
			c = append(c, all[k])
		}
		out = append(out, c)
	}
	return out
}

// steps cuts a chain of flights into n steps, lowest first. The turn between
// two flights is a step like the others, or several.
func steps(c []flight, n int) []ring {
	type piece struct {
		a, b   segment // its low and its high edge
		length float64
	}
	edge := func(at, way Point, w float64) segment {
		s := way.unit().left().times(w / 2)
		return segment{at.sub(s), at.add(s)}
	}
	var p []piece
	total := 0.0
	for i, f := range c {
		way := f.high.sub(f.low)
		q := piece{edge(f.low, way, f.width), edge(f.high, way, f.width), way.length()}
		if i > 0 {
			if gap := c[i-1].high.dist(f.low); gap > .12 {
				p = append(p, piece{p[len(p)-1].b, q.a, gap})
				total += gap
			}
		}
		p = append(p, q)
		total += q.length
	}
	at := func(q piece, t float64) []Point {
		return []Point{q.a.a.add(q.b.a.sub(q.a.a).times(t)), q.a.b.add(q.b.b.sub(q.a.b).times(t))}
	}
	var out []ring
	for i := 0; i < n; i++ {
		from, to := total*float64(i)/float64(n), total*float64(i+1)/float64(n)
		var pts []Point
		s := 0.0
		for _, q := range p {
			a, b := math.Max(from, s), math.Min(to, s+q.length)
			if b-a > 1e-6 {
				pts = append(pts, at(q, (a-s)/q.length)...)
				pts = append(pts, at(q, (b-s)/q.length)...)
			}
			s += q.length
		}
		out = append(out, hull(pts))
	}
	return out
}
