package houseplan

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
)

var notID = regexp.MustCompile(`[^a-z0-9]+`)

func slug(s string) string { return strings.Trim(notID.ReplaceAllString(strings.ToLower(s), "_"), "_") }

// weighted is the median of values by their weights.
func weighted(v [][2]float64) float64 {
	sort.Slice(v, func(i, j int) bool { return v[i][0] < v[j][0] })
	sum, half := 0.0, 0.0
	for _, x := range v {
		sum += x[1]
	}
	for _, x := range v {
		if half += x[1]; half >= sum/2 {
			return x[0]
		}
	}
	return 0
}

// heights makes the parameters and says where every floor and ceiling is.
func (b *builder) heights() error {
	h := b.fixes.Heights
	pick := func(fix Length, scan, assumed float64) (float64, string) {
		switch {
		case fix > 0:
			return float64(fix), "owner"
		case scan > 0:
			return scan, "scan"
		}
		return assumed, "assumed"
	}
	lowest := math.Inf(1)
	for _, f := range b.floors {
		area := map[string]float64{}
		var sure, rough [][2]float64
		for _, r := range f.rooms {
			area[r.name] = r.ring.area()
			if c, ok := f.ceilings[r.name]; ok {
				if c.rough {
					rough = append(rough, [2]float64{c.height, area[r.name]})
				} else {
					sure = append(sure, [2]float64{c.height, area[r.name]})
				}
			}
		}
		if len(sure) == 0 {
			sure = rough
			if len(rough) > 0 && f.fix.Ceiling == 0 {
				b.note(`%s: Polycam is not sure of its ceiling, which it may have taken at a peak. "ceiling" in the fixes sets it`, f.name)
			}
		}
		v, source := pick(f.fix.Ceiling, weighted(sure), 2.44)
		if source == "assumed" {
			b.note("%s: no ceiling height is known; %.2f m is assumed", f.name, v)
		}
		f.ceiling = one(b.param("ceiling_"+slug(f.id), f.name+" ceiling", v, -.6, 1.2, source, ""))
		lowest = math.Min(lowest, v)
		for _, r := range f.rooms {
			c, ok := f.ceilings[r.name]
			if !ok || c.rough || math.Abs(c.height-v) < .1 {
				continue
			}
			id := "ceiling_" + slug(f.id) + "_" + slug(r.name)
			if len(id) > 60 || b.value[id] != 0 || slug(r.name) == "" {
				id = fmt.Sprintf("ceiling_%d", len(b.params))
			}
			f.own[r.name] = one(b.param(id, r.name+" ceiling", c.height, -.6, 1.2, "scan", ""))
		}
	}
	var doors [][2]float64
	for _, f := range b.floors {
		if f.scan != nil {
			for _, d := range f.scan.table.doors {
				doors = append(doors, [2]float64{d.h, 1})
			}
		}
	}
	thick, src := pick(h.FloorThickness, 0, .3)
	between := one(b.param("floor_thickness", "Floor thickness", thick, -.15, .3, src, "From a ceiling to the floor above it."))
	most := lowest - .05
	door, src := pick(h.Door, weighted(doors), 2.03)
	b.param("door_height", "Door height", math.Min(door, most), -.3, .3, src, "")
	open, src := pick(h.Opening, 0, math.Max(door, 2.1))
	b.param("opening_height", "Opening height", math.Min(open, most), -.3, .4, src, "Of a way through without a door.")
	top, src := pick(h.WindowTop, 0, math.Max(door, 2.1))
	b.param("window_top", "Window top", math.Min(top, most), -.5, .4, src, "Every window hangs from this height. A scan has their heights, not where they start.")

	// Zero is the lowest scanned floor.
	ground := 0
	for b.floors[ground].scan == nil {
		ground++
	}
	b.floors[ground].base = level{}
	for i := ground - 1; i >= 0; i-- {
		f := b.floors[i]
		f.base = b.floors[i+1].base.plus(f.ceiling.plus(between).times(-1))
	}
	for i := ground + 1; i < len(b.floors); i++ {
		// It stands on the ceiling that is under most of it.
		f, u := b.floors[i], b.floors[i-1]
		on, most := u.ceiling, 0.0
		by := map[string]float64{}
		for _, r := range u.rooms {
			k, l := "", u.ceiling
			if o, ok := u.own[r.name]; ok {
				k, l = r.name, o
			}
			for _, q := range f.rooms {
				by[k] += overlap(r.ring, q.ring)
			}
			if by[k] > most {
				on, most = l, by[k]
			}
		}
		f.base = u.base.plus(on).plus(between)
	}
	return nil
}
