package houseplan

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"sort"

	"conduit/internal/house"
)

type entityOut struct {
	Floor  string               `json:"floor"`
	Layer  string               `json:"layer"`
	Kind   string               `json:"kind"`
	Name   string               `json:"name,omitempty"`
	Label  []float64            `json:"label,omitempty"`
	Quiet  bool                 `json:"quiet,omitempty"`
	Type   string               `json:"type,omitempty"`
	P      []float64            `json:"p"`
	Front  []float64            `json:"front,omitempty"`
	Shape  string               `json:"shape,omitempty"`
	Z      []float64            `json:"z,omitempty"`
	ZMoves map[string][]float64 `json:"zd,omitempty"`
}

func (b *builder) emit() error {
	for i, f := range b.floors {
		b.emitRooms(f)
		b.emitPassages(f)
		if i+1 < len(b.floors) {
			b.emitStairs(f, b.floors[i+1])
		}
		for _, t := range f.things {
			e := entityOut{Layer: "objects", Kind: "area", Type: t.typ, P: closed(t.ring)}
			if t.front != nil {
				e.Front = []float64{round4(t.front[0]), round4(t.front[1])}
			}
			if t.round {
				e.Shape = "round"
			}
			b.put(f, e, f.base.plus(up(t.bottom)), f.base.plus(up(t.top)))
			layer := "furniture"
			if t.fixture {
				layer = "fixtures"
			}
			b.put(f, entityOut{Layer: layer, Kind: "line", P: closed(t.ring)}, nil, nil)
		}
	}
	return nil
}

func closed(q []Point) []float64 {
	var o []float64
	for _, p := range q {
		o = append(o, round4(p[0]), round4(p[1]))
	}
	return append(o, o[0], o[1])
}

func path(q []Point) []float64 {
	var o []float64
	for _, p := range q {
		o = append(o, round4(p[0]), round4(p[1]))
	}
	return o
}

// put adds an entity between two heights, or without any.
func (b *builder) put(f *storeyPlan, e entityOut, lo, hi level) {
	e.Floor = f.id
	if lo != nil {
		e.Z = []float64{round4(b.at(lo)), round4(b.at(hi))}
		e.ZMoves = map[string][]float64{}
		for _, p := range b.params {
			if x, y := round4(lo[p.ID]), round4(hi[p.ID]); x != 0 || y != 0 {
				e.ZMoves[p.ID] = []float64{x, y}
			}
		}
	}
	b.out = append(b.out, e)
}

func (f *storeyPlan) top(room string) level {
	if l, ok := f.own[room]; ok {
		return f.base.plus(l)
	}
	return f.base.plus(f.ceiling)
}

func (b *builder) emitRooms(f *storeyPlan) {
	for _, r := range f.rooms {
		lo, hi := bounds(r.ring)
		at := r.ring.inside().sub(lo)
		b.put(f, entityOut{Layer: "rooms", Kind: "area", Name: r.name, Quiet: f.quiet[r.name], P: closed(r.ring),
			Label: []float64{math.Round(at[0]/(hi[0]-lo[0])*1e3) / 1e3, math.Round(at[1]/(hi[1]-lo[1])*1e3) / 1e3}}, f.base, f.top(r.name))
	}
	for _, w := range f.walls {
		// As high as the highest room beside it.
		hi := f.base.plus(f.ceiling)
		found := false
		for _, r := range f.rooms {
			if !beside(w, r.ring) {
				continue
			}
			if t := f.top(r.name); !found || b.at(t) > b.at(hi) {
				hi, found = t, true
			}
		}
		b.put(f, entityOut{Layer: "walls", Kind: "area", P: closed(w)}, f.base, hi)
	}
}

// beside reports whether the wall runs along the room.
func beside(w, r ring) bool {
	long := w.edge(0)
	for i := range w {
		if e := w.edge(i); e.length() > long.length() {
			long = e
		}
	}
	c := middle(w)
	n := long.b.sub(long.a).unit().left()
	for _, t := range []float64{-.3, 0, .3} {
		p := c.add(long.b.sub(long.a).times(t))
		for _, s := range []float64{-.2, .2} {
			if r.contains(p.add(n.times(s))) {
				return true
			}
		}
	}
	return false
}

func (b *builder) emitPassages(f *storeyPlan) {
	heads := map[string]level{"doors": one("door_height"), "openings": one("opening_height"), "windows": one("window_top")}
	tall := f.windowHeights(b)
	for _, set := range []struct {
		layer string
		all   []passage
	}{{"doors", f.doors}, {"openings", f.openings}, {"windows", f.windows}} {
		for i, p := range set.all {
			if p.fill == nil {
				b.put(f, entityOut{Layer: set.layer, Kind: "line", P: path(p.line)}, nil, nil)
				continue
			}
			lo, hi := f.base, f.base.plus(heads[set.layer])
			if set.layer == "windows" {
				lo = hi.plus(up(-math.Min(tall[i], b.value["window_top"]-.05)))
			}
			if a := f.added[key(middle(p.fill))]; len(a) > 0 {
				q := a[len(a)-1]
				from, height := float64(q.Bottom), float64(q.Height)
				if height <= 0 {
					height = math.Max(.2, b.value["window_top"]-from)
				}
				lo, hi = f.base.plus(up(from)), f.base.plus(up(from+height))
			}
			b.put(f, entityOut{Layer: set.layer, Kind: "area", P: closed(p.fill)}, lo, hi)
		}
	}
}

// windowHeights finds each window's height by its room and width.
func (f *storeyPlan) windowHeights(b *builder) map[int]float64 {
	out := map[int]float64{}
	n := 0
	for i, p := range f.windows {
		if p.fill != nil {
			out[i] = 1.2
			n++
		}
	}
	if f.scan == nil {
		return out
	}
	type pair struct {
		i, j int
		d    float64
	}
	var pairs []pair
	for i, p := range f.windows {
		if p.fill == nil {
			continue
		}
		w := math.Max(p.fill.edge(0).length(), p.fill.edge(1).length())
		for j, s := range f.scan.table.windows {
			// The table counts a window for a room by its scanned name, so
			// the widths decide, and the room between equal ones.
			d := math.Abs(w - s.w)
			if d > .2 {
				continue
			}
			if r := f.scanRing(s.room); r != nil && r.far(middle(p.fill)) > .3 {
				d += .1
			}
			pairs = append(pairs, pair{i, j, d})
		}
	}
	sort.SliceStable(pairs, func(i, j int) bool { return pairs[i].d < pairs[j].d })
	a, c := map[int]bool{}, map[int]bool{}
	for _, p := range pairs {
		if !a[p.i] && !c[p.j] {
			a[p.i], c[p.j] = true, true
			out[p.i] = f.scan.table.windows[p.j].h
		}
	}
	if left := n - len(a); left > 0 && len(f.scan.table.windows) > 0 {
		b.note("%s: the height of %d of %d windows is not in the table; 1.2 m is assumed", f.name, left, n)
	}
	return out
}

func (f *storeyPlan) scanRing(name string) ring {
	for i, r := range f.scan.rooms {
		if r.name == name {
			return f.scanned[i]
		}
	}
	return nil
}

func (b *builder) emitStairs(f, above *storeyPlan) {
	rise := above.base.plus(f.base.times(-1))
	for _, c := range chains(f.flights) {
		n := max(2, int(math.Round(b.at(rise)/.185)))
		for i, s := range steps(c, n) {
			b.put(f, entityOut{Layer: "stairs", Kind: "area", P: closed(s)}, f.base, f.base.plus(rise.times(float64(i+1)/float64(n))))
		}
	}
}

const about = "Made by houseplan from Polycam floor plan exports. Metres; x = north, y = west. kind: area = closed outline, line = open path. " +
	"Solid walls = a floor's wall areas minus its door, window and opening areas. z = bottom and top above the lowest scanned floor; " +
	"zd = how far they move per metre of a parameter."

func (b *builder) encode() ([]byte, error) {
	type floor struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	head := struct {
		Format  string            `json:"format"`
		Version int               `json:"version"`
		Units   string            `json:"units"`
		Frame   map[string]string `json:"frame"`
		About   string            `json:"about"`
		Floors  []floor           `json:"floors"`
		Params  []parameter       `json:"parameters"`
	}{house.Format, house.Version, "m", map[string]string{"x": "north", "y": "west"}, about, nil, b.params}
	for _, f := range b.floors {
		head.Floors = append(head.Floors, floor{f.id, f.name})
	}
	line := func(v any) []byte {
		var buf bytes.Buffer
		e := json.NewEncoder(&buf)
		e.SetEscapeHTML(false)
		_ = e.Encode(v) // plain data: cannot fail
		return bytes.TrimSpace(buf.Bytes())
	}
	h := line(head)
	out := append(h[:len(h)-1:len(h)-1], ",\"entities\":[\n"...)
	for i, e := range b.out {
		if i > 0 {
			out = append(out, ",\n"...)
		}
		out = append(out, line(e)...)
	}
	out = append(out, "\n]}\n"...)
	// The gateway's own check, so that what is written can be imported.
	if _, err := house.Parse(out); err != nil {
		return nil, fmt.Errorf("the plan would not import: %w", err)
	}
	return out, nil
}
