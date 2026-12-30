package houseplan

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
)

func (b *builder) applyFixes() error {
	for _, f := range b.floors {
		if err := f.apply(b); err != nil {
			return fmt.Errorf("fixes: %s: %w", f.name, err)
		}
		seen := map[string]bool{}
		for _, r := range f.rooms {
			k := strings.ToLower(r.name)
			if seen[k] {
				return fmt.Errorf("%s has two rooms called %q; rename one in the fixes", f.name, r.name)
			}
			seen[k] = true
		}
	}
	return nil
}

func (f *storeyPlan) apply(b *builder) error {
	// Things first: they are found by the scanned room names.
	names := func(m map[string][]string) []string {
		var o []string
		for k := range m {
			o = append(o, k)
		}
		sort.Strings(o)
		return o
	}
	for i, q := range f.fix.Split {
		if err := f.split(q); err != nil {
			return fmt.Errorf("split[%d]: %w", i, err)
		}
	}
	merged := map[string]bool{}
	for _, into := range names(f.fix.Merge) {
		parts := f.fix.Merge[into]
		if len(parts) < 2 {
			return fmt.Errorf("merge %q needs two rooms or more", into)
		}
		var set []ring
		tall := ceiling{}
		big := 0.0
		for _, p := range parts {
			i, err := find(f.rooms, p)
			if err != nil {
				return fmt.Errorf("merge: %w", err)
			}
			set = append(set, f.rooms[i].ring)
			if c, ok := f.ceilings[f.rooms[i].name]; ok && f.rooms[i].ring.area() > big {
				tall, big = c, f.rooms[i].ring.area()
			}
			f.rooms = append(f.rooms[:i], f.rooms[i+1:]...)
		}
		r, shared := union(set)
		sum := 0.0
		for _, q := range set {
			sum += q.area()
		}
		if len(r) < 3 || math.Abs(r.area()-sum) > .02*sum {
			return fmt.Errorf("merge %q: the rooms do not all lie side by side", into)
		}
		// They are one space now, so a wall between them goes.
		walls := f.walls[:0:0]
		for _, w := range f.walls {
			if !between(w, shared) {
				walls = append(walls, w)
			}
		}
		f.walls = walls
		for _, set := range []*[]passage{&f.doors, &f.openings, &f.windows} {
			*set = apart(*set, shared)
		}
		f.rooms = append(f.rooms, room{into, r})
		if big > 0 {
			f.ceilings[into] = tall
		}
		merged[strings.ToLower(into)] = true
	}
	renamed := map[int]string{}
	for from, to := range f.fix.Rename {
		i, err := find(f.rooms, from)
		if err != nil {
			gone := false
			for _, parts := range f.fix.Merge {
				for _, p := range parts {
					gone = gone || strings.EqualFold(p, from)
				}
			}
			if gone {
				continue // merged away; the starter file names it
			}
			return fmt.Errorf("rename: %w", err)
		}
		if merged[strings.ToLower(f.rooms[i].name)] && !strings.EqualFold(from, to) {
			return fmt.Errorf("rename %q: it is a merged room; give it its name in merge", from)
		}
		if to = strings.TrimSpace(to); to == "" {
			return fmt.Errorf("rename %q: the new name is empty", from)
		}
		renamed[i] = to
	}
	old := f.ceilings
	f.ceilings = map[string]ceiling{}
	for i := range f.rooms {
		c, ok := old[f.rooms[i].name]
		if to, is := renamed[i]; is {
			f.rooms[i].name = to
		}
		if ok {
			f.ceilings[f.rooms[i].name] = c
		}
	}
	for _, q := range f.fix.Rooms {
		var r ring
		for _, s := range q.Outline {
			r = append(r, s.point())
		}
		r = openRing(r)
		if strings.TrimSpace(q.Name) == "" || len(r) < 3 || r.area() < .1 {
			return errors.New("rooms: each needs a name and an outline of three spots or more")
		}
		r = r.ccw()
		f.rooms = append(f.rooms, room{q.Name, r})
		if q.Ceiling > 0 {
			f.ceilings[q.Name] = ceiling{height: float64(q.Ceiling)}
		}
		for i := 0; !q.Open && i < len(r); i++ {
			// Not where the neighbour has its wall already.
			if e := r.edge(i); !f.walled(e) {
				f.walls = append(f.walls, bar(e.a, e.b, wallThick, wallThick/2))
			}
		}
	}
	for _, n := range f.fix.Quiet {
		i, err := find(f.rooms, n)
		if err != nil {
			return fmt.Errorf("quiet: %w", err)
		}
		f.quiet[f.rooms[i].name] = true
	}
	for i, q := range f.fix.Remove {
		if err := f.remove(q); err != nil {
			return fmt.Errorf("remove[%d]: %w", i, err)
		}
	}
	for i, q := range f.fix.Add {
		if err := f.add(q); err != nil {
			return fmt.Errorf("add[%d]: %w", i, err)
		}
	}
	return nil
}

const wallThick = .1

func (f *storeyPlan) walled(e segment) bool {
	for _, p := range samples([]segment{e}, .25) {
		hit := false
		for _, w := range f.walls {
			hit = hit || w.contains(p) || w.far(p) < .05
		}
		if !hit {
			return false
		}
	}
	return true
}

// between reports whether a wall stands on the edges alone.
func between(w ring, edges []segment) bool {
	if len(edges) == 0 {
		return false
	}
	// Its middle line, from its longest side.
	long := w.edge(0)
	for i := range w {
		if e := w.edge(i); e.length() > long.length() {
			long = e
		}
	}
	c := mean([]Point{long.a, long.b})
	n := long.b.sub(long.a).unit().left()
	side := middle(w).sub(c).dot(n)
	in := n.times(math.Copysign(math.Min(math.Abs(side), .1), side))
	for _, t := range []float64{.15, .5, .85} {
		p := long.a.add(long.b.sub(long.a).times(t)).add(in)
		hit := false
		for _, e := range edges {
			hit = hit || e.far(p) < .04
		}
		if !hit {
			return false
		}
	}
	return true
}

// apart keeps the passages that are not on the edges, and with a doorway
// goes what is drawn in it.
func apart(all []passage, edges []segment) []passage {
	var gone []Point
	for _, p := range all {
		if p.fill != nil && !leaf(p.fill) && between(p.fill, edges) {
			gone = append(gone, middle(p.fill))
		}
	}
	return without(all, gone)
}

// without drops the passages in the given doorways: fill, lines and leaf.
func without(all []passage, gone []Point) []passage {
	if len(gone) == 0 {
		return all
	}
	var ways []ring
	for _, p := range all {
		if p.fill != nil && !leaf(p.fill) {
			ways = append(ways, p.fill)
		}
	}
	owner := func(q []Point) Point {
		best, d := middle(q), math.Inf(1)
		for _, w := range ways {
			for _, p := range q {
				if x := w.far(p); x < d-1e-6 || x < d+1e-6 && middle(w).dist(middle(q)) < best.dist(middle(q)) {
					best, d = middle(w), math.Min(d, x)
				}
			}
		}
		return best
	}
	var o []passage
	for _, p := range all {
		q := p.line
		if p.fill != nil {
			q = p.fill
		}
		at := middle(q)
		if p.fill == nil || leaf(p.fill) {
			at = owner(q)
		}
		keep := true
		for _, g := range gone {
			keep = keep && !at.near(g, .02)
		}
		if keep {
			o = append(o, p)
		}
	}
	return o
}

func (f *storeyPlan) remove(q RemoveFix) error {
	at := q.At.point()
	nearest := func(n int, r func(i int) ring) (int, error) {
		best, d := -1, .5
		for i := 0; i < n; i++ {
			g := r(i)
			if g == nil {
				continue
			}
			x := g.far(at)
			if g.contains(at) {
				x = -1 / (1 + g.area())
			}
			if x < d {
				best, d = i, x
			}
		}
		if best < 0 {
			return 0, fmt.Errorf("there is no %s within half a metre of %.2f, %.2f", q.What, at[0], at[1])
		}
		return best, nil
	}
	pass := func(set *[]passage) error {
		i, err := nearest(len(*set), func(i int) ring {
			if leaf((*set)[i].fill) {
				return nil
			}
			return (*set)[i].fill
		})
		if err == nil {
			*set = without(*set, []Point{middle((*set)[i].fill)})
		}
		return err
	}
	switch q.What {
	case "wall":
		i, err := nearest(len(f.walls), func(i int) ring { return f.walls[i] })
		if err == nil {
			f.walls = append(f.walls[:i:i], f.walls[i+1:]...)
		}
		return err
	case "door":
		return pass(&f.doors)
	case "window":
		return pass(&f.windows)
	case "opening":
		return pass(&f.openings)
	case "object":
		i, err := nearest(len(f.things), func(i int) ring { return f.things[i].ring })
		if err == nil {
			f.things = append(f.things[:i:i], f.things[i+1:]...)
		}
		return err
	}
	return fmt.Errorf("what is %q; it can be wall, door, window, opening or object", q.What)
}

func (f *storeyPlan) add(q AddFix) error {
	switch q.What {
	case "wall", "door", "window", "opening":
		if q.From == nil || q.To == nil || q.From.point().near(q.To.point(), .05) {
			return fmt.Errorf("a %s needs from and to", q.What)
		}
		thick := float64(q.Thick)
		if thick <= 0 {
			thick = wallThick
			if q.What != "wall" {
				thick += .02 // to cut the wall for certain
			}
		}
		r := bar(q.From.point(), q.To.point(), thick, 0)
		if q.What == "wall" {
			f.walls = append(f.walls, r)
			return nil
		}
		q.From, q.To = nil, nil
		p := []passage{{fill: r}, {line: append(append([]Point{}, r...), r[0])}}
		switch q.What {
		case "door":
			f.doors = append(f.doors, p...)
		case "window":
			f.windows = append(f.windows, p...)
		case "opening":
			f.openings = append(f.openings, p...)
		}
		if q.Height > 0 || q.Bottom > 0 {
			f.added[key(middle(r))] = append(f.added[key(middle(r))], q)
		}
		return nil
	case "object":
		if q.At == nil || strings.TrimSpace(q.Type) == "" || q.Width <= 0 || q.Depth <= 0 || q.Height <= 0 {
			return errors.New("an object needs type, at, width, depth and height")
		}
		t := thing{typ: strings.ToLower(strings.TrimSpace(q.Type)), bottom: float64(q.Bottom), top: float64(q.Bottom + q.Height)}
		way := Point{1, 0}
		if q.Facing != "" {
			v, err := facing(q.Facing)
			if err != nil {
				return err
			}
			way, t.front = v, &v
		}
		t.ring = box(q.At.point(), float64(q.Width), float64(q.Depth), way)
		t.round = q.Round
		f.things = append(f.things, t)
		return nil
	}
	return fmt.Errorf("what is %q; it can be wall, door, window, opening or object", q.What)
}

func key(p Point) string { return fmt.Sprintf("%.2f,%.2f", p[0], p[1]) }

// split cuts a room in two along a line, right across it. The scanned name
// stays with the part that At is not in.
func (f *storeyPlan) split(q SplitFix) error {
	i, err := find(f.rooms, q.Room)
	if err != nil {
		return err
	}
	name := strings.TrimSpace(q.Name)
	r, a, b := f.rooms[i].ring, q.From.point(), q.To.point()
	if name == "" || a.near(b, .05) {
		return errors.New("needs room, from, to, name and at")
	}
	if !r.contains(q.At.point()) {
		return fmt.Errorf("at is not in %q", q.Room)
	}
	// Where the line leaves the room on either side of its middle.
	mid, way := a.mid(b), b.sub(a).unit()
	if !r.contains(mid) {
		return fmt.Errorf("the middle of the line is not in %q", q.Room)
	}
	type end struct {
		edge int
		t    float64
		at   Point
	}
	fore, back := end{t: math.Inf(1)}, end{t: math.Inf(-1)}
	for k := range r {
		e := r.edge(k)
		n := way.left()
		x, y := e.a.sub(mid).dot(n), e.b.sub(mid).dot(n)
		if (x > 0) == (y > 0) {
			continue
		}
		p := e.a.add(e.b.sub(e.a).times(x / (x - y)))
		if t := p.sub(mid).dot(way); t > 0 && t < fore.t {
			fore = end{k, t, p}
		} else if t <= 0 && t > back.t {
			back = end{k, t, p}
		}
	}
	if math.IsInf(fore.t, 0) || math.IsInf(back.t, 0) || fore.edge == back.edge {
		return fmt.Errorf("the line does not cross %q", q.Room)
	}
	part := func(from, to end) ring {
		o := ring{from.at}
		for k := from.edge; k != to.edge; k = (k + 1) % len(r) {
			o = append(o, r[(k+1)%len(r)])
		}
		o = append(o, to.at)
		// A cut through a corner names it twice.
		c := o[:1:1]
		for _, p := range o[1:] {
			if !p.near(c[len(c)-1], .002) {
				c = append(c, p)
			}
		}
		return openRing(c)
	}
	one, two := part(fore, back), part(back, fore)
	if len(one) < 3 || len(two) < 3 || one.area() < .1 || two.area() < .1 {
		return fmt.Errorf("the line cuts next to nothing off %q", q.Room)
	}
	if one.contains(q.At.point()) {
		one, two = two, one
	}
	f.rooms[i].ring = one
	f.rooms = append(f.rooms, room{name, two})
	if c, ok := f.ceilings[f.rooms[i].name]; ok {
		f.ceilings[name] = c
	}
	return nil
}
