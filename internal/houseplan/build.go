package houseplan

import (
	"errors"
	"fmt"
	"math"
	"strings"
)

// level is a height that follows from the plan's height parameters: so much
// per parameter, and "" for the rest.
type level map[string]float64

func (a level) plus(b level) level {
	o := level{}
	for k, v := range a {
		o[k] += v
	}
	for k, v := range b {
		o[k] += v
	}
	return o
}

func (a level) times(k float64) level {
	o := level{}
	for n, v := range a {
		o[n] = v * k
	}
	return o
}

func one(id string) level     { return level{id: 1} }
func up(metres float64) level { return level{"": metres} }
func (b *builder) at(l level) float64 {
	h := 0.0
	for k, v := range l {
		if k == "" {
			h += v
		} else {
			h += v * b.value[k]
		}
	}
	return h
}

type parameter struct {
	ID      string  `json:"id"`
	Name    string  `json:"name"`
	Group   string  `json:"group"`
	Default float64 `json:"default"`
	Min     float64 `json:"min"`
	Max     float64 `json:"max"`
	Source  string  `json:"source"`
	Note    string  `json:"note,omitempty"`
}

// storeyPlan is one floor on its way into the plan, in the plan's frame.
type storeyPlan struct {
	id, name string
	scan     *scanned
	motion   motion
	fix      FloorFix
	scanned  []ring // the scan's rooms at their place, whatever the fixes do
	rooms    []room
	quiet    map[string]bool
	walls    []ring
	doors    []passage
	windows  []passage
	openings []passage
	added    map[string][]AddFix
	things   []thing
	flights  []flight
	ceilings map[string]ceiling
	base     level
	ceiling  level
	own      map[string]level // rooms with a ceiling of their own
}

type builder struct {
	fixes  *Fixes
	floors []*storeyPlan
	params []parameter
	value  map[string]float64
	out    []entityOut
	notes  []string
}

func (b *builder) note(format string, a ...any) { b.notes = append(b.notes, fmt.Sprintf(format, a...)) }

func (b *builder) param(id, name string, def, lo, hi float64, source, note string) string {
	def = round4(def)
	b.params = append(b.params, parameter{id, name, "Heights", def, round4(def + lo), round4(def + hi), source, note})
	b.value[id] = def
	return id
}

func round4(v float64) float64 {
	v = math.Round(v*1e4) / 1e4
	if v == 0 {
		return 0 // no -0 in the file
	}
	return v
}

// Result is a converted house.
type Result struct {
	JSON    []byte
	Preview []byte // an HTML page
	// Notes are what the owner should look at.
	Notes []string
	// Summary has a line per floor.
	Summary []string
}

// Convert makes the plan of the scans and the fixes.
func Convert(scans []*scanned, notes []string, fixes *Fixes) (*Result, error) {
	b := &builder{fixes: fixes, value: map[string]float64{}, notes: notes}
	for _, step := range []func() error{
		func() error { return b.arrange(scans) },
		b.place,
		b.applyFixes,
		b.stairs,
		b.heights,
		b.emit,
	} {
		if err := step(); err != nil {
			return nil, err
		}
	}
	raw, err := b.encode()
	if err != nil {
		return nil, err
	}
	r := &Result{JSON: raw, Preview: b.preview(), Notes: b.notes}
	for _, f := range b.floors {
		r.Summary = append(r.Summary, fmt.Sprintf("%-16s %2d rooms, %2d doors, %2d windows, %2d objects, floor at %.2f m, ceiling %.2f m",
			f.name, len(f.rooms), f.count(f.doors), f.count(f.windows), len(f.things), b.at(f.base), b.at(f.ceiling)))
	}
	return r, nil
}

// count is the number of doorways: not of leaves and lines.
func (f *storeyPlan) count(p []passage) int {
	n := 0
	for _, q := range p {
		if q.fill != nil && !leaf(q.fill) {
			n++
		}
	}
	return n
}

// leaf reports whether a door's outline is the door itself standing open:
// Polycam draws it 4 cm thick and a doorway as thick as its wall.
func leaf(r ring) bool {
	return len(r) == 4 && math.Min(r.edge(0).length(), r.edge(1).length()) < .06
}

// arrange decides which floors there are, lowest first.
func (b *builder) arrange(scans []*scanned) error {
	by := map[string]*scanned{}
	var keys []string
	for _, s := range scans {
		by[s.key] = s
		keys = append(keys, s.key)
	}
	list := b.fixes.Floors
	if len(list) == 0 {
		for i, s := range scans {
			id, name := storey(i)
			list = append(list, FloorFix{Scan: s.key, ID: id, Name: name})
		}
	}
	used, ids := map[string]bool{}, map[string]bool{}
	for i, q := range list {
		s := by[q.Scan]
		if q.Scan != "" {
			if s == nil {
				return fmt.Errorf("fixes: floors[%d]: there is no scan %q; there are %s", i, q.Scan, strings.Join(keys, ", "))
			}
			if used[q.Scan] {
				return fmt.Errorf("fixes: floors[%d]: scan %q is used twice", i, q.Scan)
			}
			used[q.Scan] = true
		} else if len(q.Rooms) == 0 && !q.Skip {
			return fmt.Errorf("fixes: floors[%d]: needs a scan or rooms", i)
		}
		if q.Skip {
			continue
		}
		id, name := storey(i)
		if q.ID != "" {
			id = q.ID
		}
		if q.Name != "" {
			name = q.Name
		}
		if ids[id] {
			return fmt.Errorf("fixes: two floors have the id %q", id)
		}
		ids[id] = true
		b.floors = append(b.floors, &storeyPlan{id: id, name: name, scan: s, fix: q, added: map[string][]AddFix{},
			quiet: map[string]bool{}, ceilings: map[string]ceiling{}, own: map[string]level{}})
	}
	for _, k := range keys {
		if !used[k] {
			return fmt.Errorf(`fixes: scan %q is not in floors; list it, or say {"scan": %q, "skip": true}`, k, k)
		}
	}
	for _, f := range b.floors {
		if f.scan != nil {
			return nil
		}
	}
	return errors.New("no scanned floor is left")
}

func rings(rooms []room) []ring {
	o := make([]ring, len(rooms))
	for i, r := range rooms {
		o[i] = r.ring
	}
	return o
}

func find(rooms []room, name string) (int, error) {
	var names []string
	for i, r := range rooms {
		if strings.EqualFold(r.name, name) {
			return i, nil
		}
		names = append(names, r.name)
	}
	return 0, fmt.Errorf("there is no room %q; there are %s", name, strings.Join(names, ", "))
}

// place turns every scanned floor to north and lays it over the one below.
func (b *builder) place() error {
	sides := map[string]int{"up": 3, "right": 0, "down": 1, "left": 2} // quarters that turn it to north
	north := strings.ToLower(b.fixes.North)
	if north != "" {
		q, ok := sides[north]
		if !ok {
			return fmt.Errorf("fixes: north is %q; it can be up, right, down or left", north)
		}
		return b.stackUp(q)
	}
	// Any export's compass will do once the floors lie over each other.
	notes := b.notes
	if err := b.stackUp(sides["up"]); err != nil {
		return err
	}
	for _, f := range b.floors {
		if f.scan == nil || f.scan.compass == nil {
			continue
		}
		if q := (sides["up"] + sides[northOf([]*scanned{f.scan})] - f.motion.quarter) & 3; q != sides["up"] {
			b.notes = notes
			return b.stackUp(q)
		}
		return nil
	}
	b.note(`no export has a compass: north is taken to be up on the first drawing. If not, set "north" in the fixes`)
	return nil
}

// stackUp places the floors with the lowest scan turned by the given
// quarters.
func (b *builder) stackUp(first int) error {
	var under *storeyPlan
	motions := map[int]motion{} // of an export's last floor
	for _, f := range b.floors {
		if f.scan == nil {
			continue
		}
		raw := rings(f.scan.rooms)
		var m motion
		fix := f.fix.Place
		if under == nil {
			// The south-east corner of the lowest scan is the origin.
			m.quarter = first
			lo := Point{math.Inf(1), math.Inf(1)}
			for _, r := range raw {
				l, _ := bounds(m.all(r))
				lo = Point{math.Min(lo[0], l[0]), math.Min(lo[1], l[1])}
			}
			m.by = lo.times(-1)
			if fix != nil {
				return fmt.Errorf("fixes: %s: the lowest scanned floor cannot be placed; the others are placed over it", f.name)
			}
		} else {
			quarters := []int{0, 1, 2, 3}
			if prev, ok := motions[f.scan.export]; ok {
				quarters = []int{prev.quarter} // floors of one export are drawn the same way round
			}
			if fix != nil && fix.Turn != nil {
				if *fix.Turn%90 != 0 {
					return fmt.Errorf("fixes: %s: turn is a multiple of 90", f.name)
				}
				quarters = []int{(motions[-1].quarter + *fix.Turn/90) & 3}
			}
			best, sure := stack(under.scanned, raw, quarters)
			m = best.m
			if fix != nil && (fix.Room == "") != (fix.Over == "") {
				return fmt.Errorf("fixes: %s: place needs both room and over", f.name)
			}
			if fix != nil && fix.Room != "" {
				i, err := find(f.scan.rooms, fix.Room)
				if err != nil {
					return fmt.Errorf("fixes: %s: %w", f.name, err)
				}
				j, err := find(under.scan.rooms, fix.Over)
				if err != nil {
					return fmt.Errorf("fixes: %s: over: %w", f.name, err)
				}
				m.by = middle(under.scanned[j]).sub(middle(motion{quarter: m.quarter}.all(raw[i])))
			} else if !sure {
				b.note(`%s: it is not clear how it lies over %s (walls agree to %.0f%%). Check the preview; "place" in the fixes sets it by two rooms`, f.name, under.name, 100*math.Max(0, best.score))
			}
			if fix != nil {
				m.by = m.by.add(fix.Move.point())
			}
		}
		motions[f.scan.export], motions[-1] = m, m
		f.motion = m
		f.moveIn(m)
		under = f
	}
	return nil
}

// moveIn takes the scan over at its place.
func (f *storeyPlan) moveIn(m motion) {
	s := f.scan
	f.scanned, f.rooms, f.walls, f.things, f.flights = nil, nil, nil, nil, nil
	for _, r := range s.rooms {
		f.rooms = append(f.rooms, room{r.name, ring(m.all(r.ring))})
		f.scanned = append(f.scanned, m.all(r.ring))
	}
	for _, w := range s.walls {
		f.walls = append(f.walls, m.all(w))
	}
	pass := func(p []passage) []passage {
		var o []passage
		for _, q := range p {
			n := passage{}
			if q.fill != nil {
				n.fill = m.all(q.fill)
			}
			if q.line != nil {
				n.line = m.all(q.line)
			}
			o = append(o, n)
		}
		return o
	}
	f.doors, f.windows, f.openings = pass(s.doors), pass(s.windows), pass(s.openings)
	for _, t := range s.things {
		t.ring = m.all(t.ring)
		f.things = append(f.things, t)
	}
	for _, q := range s.flights() {
		f.flights = append(f.flights, flight{m.at(q.low), m.at(q.high), q.width})
	}
	for n, c := range s.table.ceilings {
		f.ceilings[n] = c
	}
}
