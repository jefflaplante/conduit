package houseplan

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
)

// drawn is one thing in a DXF drawing, in metres.
type drawn struct {
	layer string
	kind  string // line (open or closed path), fill or text
	path  []Point
	text  string
}

type tag struct {
	code int
	val  string
}

// readDXF reads the parts of an ASCII DXF that Polycam writes: polylines,
// lines, arcs, ellipses, hatches bounded by polylines, and texts. The things
// outside Polycam's floor layers, the header with the address among them,
// are dropped at once.
func readDXF(raw []byte) ([]drawn, error) {
	if bytes.HasPrefix(raw, []byte("AutoCAD Binary DXF")) {
		return nil, errors.New("this is a binary DXF; Polycam's own is text")
	}
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(nil, 1<<20)
	line := 0
	next := func() (tag, bool, error) {
		if !sc.Scan() {
			return tag{}, false, sc.Err()
		}
		line++
		code, err := strconv.Atoi(strings.TrimSpace(sc.Text()))
		if err != nil || !sc.Scan() {
			return tag{}, false, fmt.Errorf("not a DXF drawing (line %d)", line)
		}
		line++
		return tag{code, strings.TrimRight(sc.Text(), "\r")}, true, nil
	}
	unit := 0.0
	scale := map[string]float64{"1": .0254, "2": .3048, "4": .001, "5": .01, "6": 1}
	section, variable := "", ""
	var out []drawn
	var cur []tag
	flush := func() error {
		if section != "ENTITIES" || len(cur) == 0 {
			cur = nil
			return nil
		}
		if unit == 0 {
			return errors.New("the drawing does not say its unit")
		}
		d, err := entity(cur, unit)
		cur = nil
		if err != nil {
			return fmt.Errorf("%w (before line %d)", err, line)
		}
		out = append(out, d...)
		return nil
	}
	for {
		t, ok, err := next()
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		switch {
		case t.code == 0:
			if err := flush(); err != nil {
				return nil, err
			}
			switch v := strings.TrimSpace(t.val); v {
			case "SECTION":
				section = "?"
			case "ENDSEC":
				section = ""
			case "EOF":
			default:
				if section == "ENTITIES" {
					cur = []tag{{0, v}}
				}
			}
		case t.code == 2 && section == "?":
			section = strings.TrimSpace(t.val)
		case section == "HEADER":
			if t.code == 9 {
				variable = strings.TrimSpace(t.val)
			} else if variable == "$INSUNITS" {
				unit = scale[strings.TrimSpace(t.val)]
			}
		case cur != nil:
			cur = append(cur, t)
		}
	}
	return out, flush()
}

var floorLayer = regexp.MustCompile(`^Polycam-Floor_(\d+)-(.+)$`)

func entity(tags []tag, unit float64) ([]drawn, error) {
	layer := ""
	for _, t := range tags {
		if t.code == 8 {
			layer = strings.TrimSpace(t.val)
			break
		}
	}
	if !floorLayer.MatchString(layer) {
		return nil, nil
	}
	var bad error
	num := func(s string) float64 {
		f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			bad = errors.New("a number cannot be read")
		}
		return f
	}
	first := func(code int, def float64) float64 {
		for _, t := range tags {
			if t.code == code {
				return num(t.val)
			}
		}
		return def
	}
	at := func(x, y int) Point { return Point{first(x, 0) * unit, first(y, 0) * unit} }
	// A shape drawn from behind (extrusion down) has its x mirrored.
	flip := first(230, 1) < 0
	one := func(kind string, q []Point, mirrored bool) ([]drawn, error) {
		if mirrored {
			for i := range q {
				q[i][0] = -q[i][0]
			}
		}
		if bad != nil || len(q) == 0 {
			return nil, bad
		}
		return []drawn{{layer: layer, kind: kind, path: q}}, nil
	}
	switch tags[0].val {
	case "LWPOLYLINE":
		var q []Point
		closed := int(first(70, 0))&1 == 1
		for _, t := range tags {
			switch {
			case t.code == 10:
				q = append(q, Point{num(t.val) * unit})
			case t.code == 20 && len(q) > 0:
				q[len(q)-1][1] = num(t.val) * unit
			}
		}
		if closed && len(q) > 2 {
			q = append(q, q[0])
		}
		return one("line", q, flip)
	case "LINE":
		return one("line", []Point{at(10, 20), at(11, 21)}, false)
	case "ARC":
		c, r := at(10, 20), first(40, 0)*unit
		a, b := first(50, 0)*math.Pi/180, first(51, 360)*math.Pi/180
		return one("line", curve(c, Point{r, 0}, 1, a, b), flip)
	case "ELLIPSE":
		// Centre and axis are in world coordinates, so only the way round
		// it changes when it is seen from behind.
		ratio := first(40, 1)
		if flip {
			ratio = -ratio
		}
		return one("line", curve(at(10, 20), at(11, 21), ratio, first(41, 0), first(42, 2*math.Pi)), false)
	case "MTEXT", "TEXT":
		s := ""
		for _, t := range tags {
			if t.code == 3 || t.code == 1 {
				s += t.val
			}
		}
		return []drawn{{layer: layer, kind: "text", path: []Point{at(10, 20)}, text: plainText(s)}}, bad
	case "HATCH":
		var out []drawn
		for i := 0; i < len(tags); i++ {
			if tags[i].code != 92 {
				continue
			}
			if int(num(tags[i].val))&2 == 0 {
				return nil, errors.New("a filled area is not bounded by a polyline")
			}
			for ; i < len(tags) && tags[i].code != 93; i++ {
			}
			if i == len(tags) {
				break
			}
			n := int(num(tags[i].val))
			var q []Point
			for i++; i < len(tags) && (len(q) < n || tags[i].code == 20); i++ {
				switch tags[i].code {
				case 10:
					q = append(q, Point{num(tags[i].val) * unit})
				case 20:
					if len(q) > 0 {
						q[len(q)-1][1] = num(tags[i].val) * unit
					}
				}
			}
			i--
			d, err := one("fill", q, flip)
			if err != nil {
				return nil, err
			}
			out = append(out, d...)
		}
		return out, bad
	}
	return nil, nil
}

// curve is an elliptic arc as a path, fine enough for a door's swing.
func curve(c, major Point, ratio, from, to float64) []Point {
	for to <= from {
		to += 2 * math.Pi
	}
	minor := major.left().times(ratio)
	n := max(4, int(math.Ceil((to-from)/(math.Pi/16))))
	q := make([]Point, n+1)
	for i := range q {
		t := from + (to-from)*float64(i)/float64(n)
		q[i] = c.add(major.times(math.Cos(t))).add(minor.times(math.Sin(t)))
	}
	return q
}

var textCode = regexp.MustCompile(`\\[A-Za-z][^;\\]*;|[{}]|\\[LlOoKk]`)

// plainText is an MTEXT without its formatting.
func plainText(s string) string {
	s = strings.NewReplacer(`\P`, " ", `\~`, " ").Replace(s)
	s = textCode.ReplaceAllString(s, "")
	return strings.Join(strings.Fields(s), " ")
}
