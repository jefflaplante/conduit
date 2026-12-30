package houseplan

import (
	"archive/zip"
	"bytes"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An invented house in the form of Polycam's exports: feet, the drawing's
// right and up, layers by floor. Up is north. No real scan is in this repo.

const secret = "12 Nowhere Lane"

type export struct {
	body  strings.Builder
	table strings.Builder
	turn  int     // quarters the whole drawing is turned by
	by    Point   // and moved
	many  bool    // more than one floor: the table names them
	north float64 // the compass; NaN for none
}

func newExport(many bool, turn int, by Point) *export {
	e := &export{turn: turn, by: by, many: many, north: math.NaN()}
	return e
}

func (e *export) at(x, y float64) Point {
	return motion{quarter: e.turn, by: e.by}.at(Point{x, y})
}

func (e *export) row(floor int, room, what, val string) {
	if e.many {
		fmt.Fprintf(&e.table, "Floor %d,", floor)
	}
	fmt.Fprintf(&e.table, "%s,%s,\"%s\"\n", room, what, strings.ReplaceAll(val, `"`, `""`))
}

func (e *export) line(floor int, layer string, closed bool, q ...Point) {
	c := 0
	if closed {
		c = 1
	}
	fmt.Fprintf(&e.body, "0\nLWPOLYLINE\n8\nPolycam-Floor_%d-%s\n90\n%d\n70\n%d\n", floor, layer, len(q), c)
	for _, p := range q {
		p = e.at(p[0], p[1])
		fmt.Fprintf(&e.body, "10\n%.6f\n20\n%.6f\n", p[0], p[1])
	}
}

func (e *export) fill(floor int, layer string, q ...Point) {
	fmt.Fprintf(&e.body, "0\nHATCH\n8\nPolycam-Floor_%d-%s\n10\n0\n20\n0\n91\n1\n92\n3\n72\n0\n73\n1\n93\n%d\n", floor, layer, len(q))
	for _, p := range q {
		p = e.at(p[0], p[1])
		fmt.Fprintf(&e.body, "10\n%.6f\n20\n%.6f\n", p[0], p[1])
	}
	e.body.WriteString("97\n0\n75\n0\n")
}

func rect(x0, y0, x1, y1 float64) []Point { return []Point{{x0, y0}, {x1, y0}, {x1, y1}, {x0, y1}} }

func (e *export) room(floor int, name, ceiling string, x0, y0, x1, y1 float64) {
	e.line(floor, "Floors", true, rect(x0, y0, x1, y1)...)
	p := e.at((x0+x1)/2, (y0+y1)/2)
	fmt.Fprintf(&e.body, "0\nMTEXT\n8\nPolycam-Floor_%d-Labels-Rooms\n10\n%.6f\n20\n%.6f\n1\n{\\fArial|b0;%s}\n", floor, p[0], p[1], name)
	what := "Ceiling height [ft]"
	if strings.HasPrefix(ceiling, "~") {
		what, ceiling = "Ceiling height (approx) [ft]", ceiling[1:]
	}
	e.row(floor, name, what, ceiling)
}

const half = .164 // half a wall of 10 cm

// wall is one along x or y.
func (e *export) wall(floor int, x0, y0, x1, y1 float64) {
	e.fill(floor, "Walls-Hatch", rect(x0-half, y0-half, x1+half, y1+half)...)
}

func (e *export) way(floor int, layer string, x0, y0, x1, y1 float64) {
	if x0 == x1 {
		x0, x1 = x0-half, x1+half
	} else {
		y0, y1 = y0-half, y1+half
	}
	e.fill(floor, layer, rect(x0, y0, x1, y1)...)
	e.line(floor, layer, true, rect(x0, y0, x1, y1)...)
}

func (e *export) thing(floor int, layer, typ, room string, h string, x0, y0, x1, y1 float64) {
	e.line(floor, layer, true, rect(x0, y0, x1, y1)...)
	e.line(floor, layer, false, Point{x0 + .2, y0 + .3}, Point{x1 - .2, y0 + .3})
	ft := func(v float64) string { return fmt.Sprintf(`%d' %4.1f"`, int(v), (v-math.Floor(v))*12) }
	e.row(floor, room, typ+" dimensions (w x h x d) [ft]", ft(x1-x0)+" x "+h+" x "+ft(y1-y0))
}

// stairs goes up northwards from y0 in steps of 10 in, drawn top first.
func (e *export) stairs(floor int, room string, x0, x1, y0 float64, n int) {
	const run = 10. / 12
	for i := n - 1; i >= 0; i-- {
		y := y0 + float64(i)*run
		e.line(floor, "Objects-Fixtures", true, Point{x0, y + run}, Point{x1, y + run}, Point{x1, y}, Point{x0, y})
	}
	e.row(floor, room, "Stairs dimensions (w x h x d) [ft]", `3' 0" x 8' 0" x 10' 0"`)
}

func (e *export) dxf() []byte {
	return []byte("0\nSECTION\n2\nHEADER\n9\n$ACADVER\n1\nAC1018\n9\n$INSUNITS\n70\n2\n0\nENDSEC\n0\nSECTION\n2\nENTITIES\n" +
		"0\nMTEXT\n8\nPolycam-Header\n10\n0\n20\n0\n1\n" + secret + "\n" + e.body.String() + "0\nENDSEC\n0\nEOF\n")
}

func (e *export) csv() []byte {
	h, all := "Room,Description,Value\n", ""
	if e.many {
		h, all = "Floor,Room,Description,Value\n", "All,"
	}
	h += all + "Entire Roomplan,Address," + secret + "\n" + all + "Entire Roomplan,Latitude,12.345678 m\n"
	if !math.IsNaN(e.north) {
		h += fmt.Sprintf("%sEntire Roomplan,Compass direction [deg],%.1f\n", all, e.north)
	}
	return []byte(h + e.table.String())
}

func (e *export) zip(t *testing.T, name string) string {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for n, b := range map[string][]byte{"plan.dxf": e.dxf(), "plan.csv": e.csv(), "plan.svg": []byte("<svg/>")} {
		w, err := z.Create(n)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(b); err != nil {
			t.Fatal(err)
		}
	}
	if err := z.Close(); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// ground: Kitchen and Lounge in the west, the Hall with stairs, the Study
// in the south-east, one room deep.
func ground(e *export, f int) *export {
	e.room(f, "Kitchen", `9' 0"`, 0, 0, 14, 12)
	e.room(f, "Lounge", `9' 0"`, 0, 12, 14, 24)
	e.room(f, "Hall", `9' 0"`, 14, 0, 20, 24)
	e.room(f, "Study", `8' 0"`, 20, 0, 30, 10)
	for _, w := range [][4]float64{{0, 0, 30, 0}, {0, 24, 20, 24}, {0, 0, 0, 24}, {30, 0, 30, 10}, {20, 10, 30, 10},
		{0, 12, 14, 12}, {14, 0, 14, 24}, {20, 0, 20, 24}} {
		e.wall(f, w[0], w[1], w[2], w[3])
	}
	e.way(f, "Openings-Doors", 16, 0, 19, 0)
	e.row(f, "Hall", "Door dimensions [ft]", `3' 0" x 6' 8"`)
	e.way(f, "Openings-Doors", 20, 4, 20, 7)
	e.row(f, "Hall", "Door dimensions [ft]", `3' 0" x 6' 8"`)
	e.way(f, "Openings-Openings", 5, 12, 10, 12)
	e.way(f, "Openings-Windows", 0, 15, 0, 20)
	e.row(f, "Lounge", "Window dimensions [ft]", `5' 0" x 4' 0"`)
	e.thing(f, "Objects-Furniture", "Sofa double", "Lounge", `2' 6"`, 3, 20, 10, 23)
	e.thing(f, "Objects-Fixtures", "Sink", "Kitchen", `0' 8"`, 4, 1, 6, 2.5)
	e.stairs(f, "Hall", 14.5, 17.5, 8, 12)
	return e
}

// upstairs: Bedroom and Landing over the west part, where the stairs from
// below are drawn again.
func upstairs(e *export, f int) *export {
	e.room(f, "Bedroom", `8' 0"`, 0, 0, 14, 24)
	e.room(f, "Landing", `8' 0"`, 14, 0, 20, 24)
	for _, w := range [][4]float64{{0, 0, 20, 0}, {0, 24, 20, 24}, {0, 0, 0, 24}, {14, 0, 14, 24}, {20, 0, 20, 24}} {
		e.wall(f, w[0], w[1], w[2], w[3])
	}
	e.way(f, "Openings-Doors", 14, 2, 14, 5)
	e.row(f, "Landing", "Door dimensions [ft]", `3' 0" x 6' 8"`)
	e.thing(f, "Objects-Furniture", "Bed", "Bedroom", `2' 0"`, 2, 15, 8, 22)
	e.stairs(f, "Landing", 14.5, 17.5, 8, 12)
	return e
}
