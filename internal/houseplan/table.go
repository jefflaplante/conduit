package houseplan

import (
	"bytes"
	"encoding/csv"
	"errors"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// size is a door, window or thing of the measurement table, in metres.
type size struct {
	room    string
	typ     string // of a thing: "sofa single"
	w, h, d float64
}

type ceiling struct {
	height float64
	rough  bool // Polycam says "(approx)": a pitched or half-seen ceiling
}

// table is what the measurement table says of one floor.
type table struct {
	ceilings map[string]ceiling
	windows  []size
	doors    []size
	things   []size
}

type tables struct {
	floors  map[string]*table
	compass *float64
}

func (t *tables) floor(id string) *table {
	f := t.floors[id]
	if f == nil {
		f = &table{ceilings: map[string]ceiling{}}
		t.floors[id] = f
	}
	return f
}

var (
	thingRow = regexp.MustCompile(`^(.+) dimensions \(w x h x d\)`)
	unitMark = regexp.MustCompile(`\[(ft|m|cm|mm|in)\]`)
)

// readTable reads Polycam's CSV. Of the rows it uses only those named here;
// the address and the coordinates are passed over.
func readTable(raw []byte) (*tables, error) {
	r := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))))
	r.FieldsPerRecord = -1
	r.LazyQuotes = true
	t := &tables{floors: map[string]*table{}}
	for n := 0; ; n++ {
		row, err := r.Read()
		if errors.Is(err, io.EOF) {
			return t, nil
		}
		if err != nil {
			return nil, errors.New("the measurement table cannot be read")
		}
		id := "1"
		switch {
		case len(row) >= 4 && strings.HasPrefix(row[0], "Floor "):
			id, row = strings.TrimPrefix(row[0], "Floor "), row[1:]
		case len(row) >= 4 && row[0] == "All":
			row = row[1:]
		}
		if len(row) < 3 {
			continue
		}
		room, what, val := strings.TrimSpace(row[0]), row[1], row[2]
		unit := ""
		if m := unitMark.FindStringSubmatch(what); m != nil {
			unit = m[1]
		}
		dims := func() []float64 {
			var o []float64
			for _, s := range strings.Split(val, " x ") {
				f, ok := measure(s, unit)
				if !ok {
					return nil
				}
				o = append(o, f)
			}
			return o
		}
		switch {
		case strings.HasPrefix(what, "Compass direction ["):
			if f, err := strconv.ParseFloat(strings.TrimSpace(val), 64); err == nil {
				t.compass = &f
			}
		case strings.HasPrefix(what, "Ceiling height"):
			if d := dims(); len(d) == 1 && d[0] > 0 {
				t.floor(id).ceilings[room] = ceiling{d[0], strings.Contains(what, "(approx)")}
			}
		case strings.HasPrefix(what, "Window dimensions"):
			if d := dims(); len(d) == 2 {
				f := t.floor(id)
				f.windows = append(f.windows, size{room: room, w: d[0], h: d[1]})
			}
		case strings.HasPrefix(what, "Door dimensions"):
			if d := dims(); len(d) == 2 {
				f := t.floor(id)
				f.doors = append(f.doors, size{room: room, w: d[0], h: d[1]})
			}
		default:
			m := thingRow.FindStringSubmatch(what)
			if m == nil {
				continue
			}
			if d := dims(); len(d) == 3 {
				f := t.floor(id)
				f.things = append(f.things, size{room: room, typ: strings.ToLower(m[1]), w: d[0], h: d[1], d: d[2]})
			}
		}
	}
}

var feetInches = regexp.MustCompile(`^(?:(\d+(?:\.\d+)?)\s*(?:'|′|ft))?\s*(?:(\d+(?:\.\d+)?)\s*(?:"|″|in))?$`)

// measure reads a length: 9' 2", 110 in, 2.8 m, or a bare number in the
// given unit.
func measure(s, unit string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	if m := feetInches.FindStringSubmatch(s); m != nil {
		ft, _ := strconv.ParseFloat("0"+m[1], 64)
		in, _ := strconv.ParseFloat("0"+m[2], 64)
		return (ft*12 + in) * .0254, true
	}
	per := map[string]float64{"m": 1, "cm": .01, "mm": .001, "ft": .3048, "in": .0254}
	for _, u := range []string{"mm", "cm", "m"} {
		if strings.HasSuffix(s, u) {
			s, unit = strings.TrimSpace(strings.TrimSuffix(s, u)), u
			break
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	return f * per[unit], err == nil && per[unit] > 0 && f == f
}
