package houseplan

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"conduit/internal/house"
)

type outPlan struct {
	Floors   []struct{ ID, Name string }
	Params   []parameter `json:"parameters"`
	Entities []entityOut
}

func (p *outPlan) room(t *testing.T, name string) entityOut {
	t.Helper()
	for _, e := range p.Entities {
		if e.Layer == "rooms" && e.Name == name {
			return e
		}
	}
	t.Fatalf("no room %q", name)
	return entityOut{}
}

func (p *outPlan) all(floor, layer, kind string) (o []entityOut) {
	for _, e := range p.Entities {
		if e.Floor == floor && e.Layer == layer && e.Kind == kind {
			o = append(o, e)
		}
	}
	return o
}

func corners(e entityOut) (lo, hi Point) {
	var q []Point
	for i := 0; i < len(e.P); i += 2 {
		q = append(q, Point{e.P[i], e.P[i+1]})
	}
	return bounds(q)
}

const ft = .3048

func wantBox(t *testing.T, what string, e entityOut, south, east, north, west float64) {
	t.Helper()
	lo, hi := corners(e)
	if !lo.near(Point{south * ft, east * ft}, .03) || !hi.near(Point{north * ft, west * ft}, .03) {
		t.Errorf("%s lies at %.2f to %.2f, want %.2f to %.2f", what, lo, hi, Point{south * ft, east * ft}, Point{north * ft, west * ft})
	}
}

func wantZ(t *testing.T, what string, e entityOut, lo, hi float64) {
	t.Helper()
	if len(e.Z) != 2 || math.Abs(e.Z[0]-lo) > .001 || math.Abs(e.Z[1]-hi) > .001 {
		t.Errorf("%s stands at %v, want %.3f to %.3f", what, e.Z, lo, hi)
	}
}

func convert(t *testing.T, fixes string, paths ...string) (*Result, *outPlan, error) {
	t.Helper()
	scans, notes, err := Read(paths)
	if err != nil {
		return nil, nil, err
	}
	f, err := ReadFixes([]byte(fixes))
	if err != nil {
		return nil, nil, err
	}
	r, err := Convert(scans, notes, f)
	if err != nil {
		return nil, nil, err
	}
	p := &outPlan{}
	if err := json.Unmarshal(r.JSON, p); err != nil {
		t.Fatal(err)
	}
	return r, p, nil
}

func must(t *testing.T, fixes string, paths ...string) (*Result, *outPlan) {
	t.Helper()
	r, p, err := convert(t, fixes, paths...)
	if err != nil {
		t.Fatal(err)
	}
	return r, p
}

func TestConvert_OneFloor(t *testing.T) {
	r, p := must(t, `{}`, ground(newExport(false, 0, Point{100, -40}), 1).zip(t, "a.zip"))
	if _, err := house.Parse(r.JSON); err != nil {
		t.Fatal(err)
	}
	// North is up: x is the drawing's up, y runs left from its right side.
	wantBox(t, "Kitchen", p.room(t, "Kitchen"), 0, 16, 12, 30)
	wantBox(t, "Study", p.room(t, "Study"), 0, 0, 10, 10)
	wantZ(t, "Kitchen", p.room(t, "Kitchen"), 0, 9*ft)
	wantZ(t, "Study", p.room(t, "Study"), 0, 8*ft)
	if d := p.all("first", "doors", "area"); len(d) != 2 {
		t.Errorf("%d doors", len(d))
	} else {
		wantZ(t, "door", d[0], 0, 80*.0254)
	}
	if w := p.all("first", "windows", "area"); len(w) != 1 {
		t.Errorf("%d windows", len(w))
	} else {
		wantZ(t, "window", w[0], 2.1-4*ft, 2.1)
	}
	things := p.all("first", "objects", "area")
	if len(things) != 2 {
		t.Fatalf("%d objects: %+v", len(things), things)
	}
	for _, o := range things {
		switch o.Type {
		case "sofa double":
			wantBox(t, "sofa", o, 20, 20, 23, 27)
			wantZ(t, "sofa", o, 0, 2.5*ft)
		case "sink":
			wantBox(t, "sink", o, 1, 24, 2.5, 26)
		default:
			t.Errorf("a %q", o.Type)
		}
	}
	if s := p.all("first", "stairs", "area"); len(s) != 0 {
		t.Errorf("stairs to nowhere: %d steps", len(s))
	}
	if !strings.Contains(strings.Join(r.Notes, "\n"), "no export has a compass") {
		t.Errorf("notes do not say that north is assumed: %q", r.Notes)
	}
}

// However the second export was turned and moved, it ends up over the first.
func TestConvert_ExportsStack(t *testing.T) {
	below := ground(newExport(false, 0, Point{}), 1).zip(t, "a.zip")
	for turn := 0; turn < 4; turn++ {
		r, p := must(t, `{}`, below, upstairs(newExport(false, turn, Point{-31, 57}), 1).zip(t, "b.zip"))
		wantBox(t, "Landing", p.room(t, "Landing"), 0, 10, 24, 16)
		wantBox(t, "Bedroom", p.room(t, "Bedroom"), 0, 16, 24, 30)
		wantZ(t, "Bedroom", p.room(t, "Bedroom"), 9*ft+.3, 17*ft+.3)
		// The flight that is drawn on both floors is there once and leads
		// north from its lowest step.
		s := p.all("first", "stairs", "area")
		if up := p.all("second", "stairs", "area"); len(up) != 0 || len(s) != 16 {
			t.Fatalf("turn %d: %d steps and %d above", turn, len(s), len(up))
		}
		lo, _ := corners(s[0])
		if math.Abs(lo[0]-8*ft) > .03 {
			t.Errorf("turn %d: the lowest step is at %.2f", turn, lo)
		}
		wantZ(t, "top step", s[15], 0, 9*ft+.3)
		for _, n := range r.Notes {
			if strings.Contains(n, "not clear") {
				t.Errorf("turn %d: %s", turn, n)
			}
		}
	}
}

func TestConvert_FloorsOfOneExport(t *testing.T) {
	e := newExport(true, 0, Point{})
	ground(e, 1)
	upstairs(e, 2)
	_, p := must(t, `{}`, e.zip(t, "a.zip"))
	if len(p.Floors) != 2 || p.Floors[1].ID != "second" {
		t.Fatalf("floors %+v", p.Floors)
	}
	wantBox(t, "Landing", p.room(t, "Landing"), 0, 10, 24, 16)
	wantZ(t, "Landing", p.room(t, "Landing"), 9*ft+.3, 17*ft+.3)
}

func TestConvert_North(t *testing.T) {
	z := ground(newExport(false, 0, Point{}), 1).zip(t, "a.zip")
	// The drawing's right is north: the Study, right, is the most northern.
	_, p := must(t, `{"north":"right"}`, z)
	wantBox(t, "Study", p.room(t, "Study"), 20, 0, 30, 10)
	_, p = must(t, `{"north":"down"}`, z)
	wantBox(t, "Study", p.room(t, "Study"), 14, 20, 24, 30)
	if _, _, err := convert(t, `{"north":"norht"}`, z); err == nil {
		t.Error("no error for a side that is none")
	}
	// A compass on the upper export alone turns both.
	up := upstairs(newExport(false, 0, Point{}), 1)
	_, plain := must(t, `{}`, z, up.zip(t, "b.zip"))
	up.north = 180
	r, turned := must(t, `{}`, z, up.zip(t, "b.zip"))
	a, b := plain.room(t, "Study"), turned.room(t, "Study")
	if a0, _ := corners(a); a0.near(Point{}, .03) {
		if b0, _ := corners(b); b0.near(Point{}, .03) {
			t.Error("the compass changed nothing")
		}
	}
	if strings.Contains(strings.Join(r.Notes, "\n"), "compass") {
		t.Errorf("notes %q", r.Notes)
	}
}

func TestConvert_Fixes(t *testing.T) {
	below := ground(newExport(false, 0, Point{}), 1).zip(t, "a.zip")
	above := upstairs(newExport(false, 1, Point{}), 1).zip(t, "b.zip")
	fixes := `{
	  "heights": {"floor_thickness": "14 in", "window_top": "7' 0\""},
	  "floors": [
	    {"id": "cellar", "name": "Cellar", "ceiling": 2.2, "rooms": [
	      {"name": "Store", "outline": [[0, 3.05], [3.6, 3.05], [3.6, 9.1], [0, 9.1]]}],
	     "stairs": [{"from": [0.5, 5], "to": [3, 5], "width": 0.9}]},
	    {"scan": "1.1", "name": "Ground floor",
	     "merge": {"Great Room": ["Kitchen", "Lounge"]},
	     "rename": {"Kitchen": "Kitchen", "Study": "Den"},
	     "quiet": ["Hall"],
	     "split": [{"room": "Hall", "from": [6, 3.5], "to": [6, 4.5], "name": "Back Hall", "at": [7, 4]}],
	     "remove": [{"what": "object", "at": [6.5, 7.2]}, {"what": "window", "at": [5.3, 9.1]}],
	     "add": [{"what": "door", "from": [7.3, 3.5], "to": [7.3, 4.4]},
	             {"what": "window", "from": [0, 6], "to": [0, 7], "bottom": 0.5, "height": 1},
	             {"what": "object", "type": "Refrigerator", "at": [1, 8.5], "width": 0.9, "depth": 0.7, "height": 1.8, "facing": "east"}]},
	    {"scan": "2.1"}]}`
	r, p := must(t, fixes, below, above)
	if got := []string{p.Floors[0].Name, p.Floors[1].Name, p.Floors[2].Name}; got[0] != "Cellar" || got[1] != "Ground floor" || got[2] != "Third floor" {
		t.Errorf("floors %q", got)
	}
	inch := .0254
	wantBox(t, "Great Room", p.room(t, "Great Room"), 0, 16, 24, 30)
	wantBox(t, "Back Hall", p.room(t, "Back Hall"), 6/ft, 10, 24, 16)
	wantBox(t, "Hall", p.room(t, "Hall"), 0, 10, 6/ft, 16)
	if !p.room(t, "Hall").Quiet || p.room(t, "Den").Quiet {
		t.Error("quiet is not where it was asked for")
	}
	wantZ(t, "Store", p.room(t, "Store"), -2.2-14*inch, -14*inch)
	wantZ(t, "Bedroom", p.room(t, "Bedroom"), 9*ft+14*inch, 17*ft+14*inch)
	ground := p.Floors[1].ID
	// The wall between the merged rooms went, and the opening in it.
	if o := p.all(ground, "openings", "area"); len(o) != 0 {
		t.Errorf("%d openings", len(o))
	}
	if w := p.all(ground, "walls", "area"); len(w) != 7 {
		t.Errorf("%d walls", len(w))
	}
	if w := p.all("cellar", "walls", "area"); len(w) != 4 {
		t.Errorf("%d cellar walls", len(w))
	}
	if s := p.all("cellar", "stairs", "area"); len(s) == 0 {
		t.Error("no cellar stairs")
	}
	if d := p.all(ground, "doors", "area"); len(d) != 3 {
		t.Errorf("%d doors", len(d))
	}
	if w := p.all(ground, "windows", "area"); len(w) != 1 {
		t.Errorf("%d windows", len(w))
	} else {
		wantZ(t, "window", w[0], .5, 1.5)
	}
	var fridge *entityOut
	for _, o := range p.all(ground, "objects", "area") {
		if o.Type == "sofa double" {
			t.Error("the sofa is still there")
		}
		if o.Type == "refrigerator" {
			fridge = &o
		}
	}
	if fridge == nil || len(fridge.Front) != 2 || fridge.Front[1] != -1 {
		t.Errorf("refrigerator %+v", fridge)
	}
	if !strings.Contains(string(r.Preview), "Great Room") {
		t.Error("the preview lacks a room")
	}
}

func TestConvert_PlaceByRooms(t *testing.T) {
	below := ground(newExport(false, 0, Point{}), 1).zip(t, "a.zip")
	above := upstairs(newExport(false, 2, Point{}), 1).zip(t, "b.zip")
	_, p := must(t, `{"floors":[{"scan":"1.1"},{"scan":"2.1","place":{"turn":180,"room":"Landing","over":"Hall","move":[1,0]}}]}`, below, above)
	lo, _ := corners(p.room(t, "Landing"))
	if !lo.near(Point{1, 10 * ft}, .03) {
		t.Errorf("Landing at %.2f", lo)
	}
}

// Heights follow their parameters: moving one moves what stands on it.
func TestConvert_Parametric(t *testing.T) {
	r, p := must(t, `{}`, ground(newExport(false, 0, Point{}), 1).zip(t, "a.zip"), upstairs(newExport(false, 0, Point{}), 1).zip(t, "b.zip"))
	if len(p.Params) == 0 {
		t.Fatal("no parameters")
	}
	b := p.room(t, "Bedroom")
	if d := b.ZMoves["ceiling_first"]; len(d) != 2 || d[0] != 1 || d[1] != 1 {
		t.Errorf("Bedroom moves %v with the ceiling below", d)
	}
	if d := b.ZMoves["ceiling_second"]; len(d) != 2 || d[0] != 0 || d[1] != 1 {
		t.Errorf("Bedroom moves %v with its own ceiling", d)
	}
	if d := p.room(t, "Study").ZMoves["ceiling_first"]; d != nil {
		t.Errorf("Study has its own ceiling but moves %v", d)
	}
	again, _ := must(t, `{}`, ground(newExport(false, 0, Point{}), 1).zip(t, "a.zip"), upstairs(newExport(false, 0, Point{}), 1).zip(t, "b.zip"))
	if string(again.JSON) != string(r.JSON) || string(again.Preview) != string(r.Preview) {
		t.Error("two runs differ")
	}
}

func TestConvert_KeepsTheAddressOut(t *testing.T) {
	r, _ := must(t, `{}`, ground(newExport(false, 0, Point{}), 1).zip(t, secret+".zip"))
	all := string(r.JSON) + string(r.Preview) + strings.Join(append(r.Notes, r.Summary...), "\n")
	for _, s := range []string{"Nowhere", "12.345"} {
		if strings.Contains(all, s) {
			t.Errorf("the result holds %q", s)
		}
	}
}

func TestRead_Forms(t *testing.T) {
	e := ground(newExport(false, 0, Point{}), 1)
	dir := t.TempDir()
	for n, b := range map[string][]byte{"p.dxf": e.dxf(), "p.csv": e.csv()} {
		if err := os.WriteFile(filepath.Join(dir, n), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{dir, filepath.Join(dir, "p.dxf")} {
		if s, _, err := Read([]string{p}); err != nil || len(s) != 1 || len(s[0].rooms) != 4 || len(s[0].things) != 2 {
			t.Errorf("%s: %v", filepath.Base(p), err)
		}
	}
	// Without the table: heights are assumed, and it says so.
	if err := os.Remove(filepath.Join(dir, "p.csv")); err != nil {
		t.Fatal(err)
	}
	r, p := must(t, `{}`, dir)
	wantZ(t, "Kitchen", p.room(t, "Kitchen"), 0, 2.44)
	if n := strings.Join(r.Notes, "\n"); !strings.Contains(n, "no CSV") || !strings.Contains(n, "2.44 m is assumed") {
		t.Errorf("notes %q", n)
	}
}

func TestRead_Refuses(t *testing.T) {
	put := func(name, body string) string {
		p := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cloud := "0\nSECTION\n2\nHEADER\n9\n$INSUNITS\n70\n6\n0\nENDSEC\n0\nSECTION\n2\nENTITIES\n0\nPOINT\n8\n0\n10\n1\n20\n1\n0\nENDSEC\n0\nEOF\n"
	for name, c := range map[string]struct{ path, want string }{
		"point cloud": {put("a.dxf", cloud), "Floor Plan export"},
		"not a dxf":   {put("a.dxf", secret), "not a DXF"},
		"not a zip":   {put("a.zip", secret), "not a zip"},
		"other":       {put("a.pdf", secret), "not a zip, a folder or a DXF"},
		"empty":       {t.TempDir(), "no DXF"},
		"missing":     {filepath.Join(t.TempDir(), "x.zip"), "no such file"},
	} {
		_, _, err := Read([]string{c.path})
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), secret) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestFixes_Refuses(t *testing.T) {
	z := ground(newExport(false, 0, Point{}), 1).zip(t, "a.zip")
	one := func(s string) string { return `{"floors":[{"scan":"1.1",` + s + `}]}` }
	for fixes, want := range map[string]string{
		`{"flors":[]}`:                                 "flors",
		"{\n\"north\": up}":                            "line 2",
		`{} {}`:                                        "after the end",
		`{"heights":{"door":"tall"}}`:                  "not a length",
		`{"floors":[{"scan":"3.1"}]}`:                  "there are 1.1",
		`{"floors":[{"scan":"1.1","skip":true}]}`:      "no scanned floor",
		`{"floors":[{"name":"x"}]}`:                    "needs a scan or rooms",
		one(`"rename":{"Parlour":"x"}`):                "Kitchen",
		one(`"rename":{"Hall":"study"}`):               "two rooms",
		one(`"merge":{"x":["Kitchen","Study"]}`):       "side by side",
		one(`"remove":[{"what":"door","at":[90,90]}]`): "no door",
		one(`"add":[{"what":"dor"}]`):                  "it can be",
		one(`"split":[{"room":"Hall","from":[90,3.5],"to":[90,4.5],"name":"x","at":[7,4]}]`):                   "not in",
		one(`"stairs":[{"from":[1,1],"to":[3,1],"width":1}]`):                                                  "lead to no floor",
		one(`"place":{"turn":90}`):                                                                             "cannot be placed",
		one(`"add":[{"what":"object","type":"desk","at":[1,1],"width":1,"depth":1,"height":1,"facing":"up"}]`): "facing",
	} {
		if _, _, err := convert(t, fixes, z); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", fixes, err)
		}
	}
}

// The file `init` writes changes nothing until it is edited.
func TestStarter(t *testing.T) {
	z := []string{ground(newExport(false, 0, Point{}), 1).zip(t, "a.zip"), upstairs(newExport(false, 0, Point{}), 1).zip(t, "b.zip")}
	scans, _, err := Read(z)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(Starter(scans))
	if err != nil {
		t.Fatal(err)
	}
	a, _ := must(t, `{}`, z...)
	b, _ := must(t, string(raw), z...)
	if string(a.JSON) != string(b.JSON) {
		t.Error("the starter file changes the plan")
	}
}

func TestMeasure(t *testing.T) {
	for s, want := range map[string]float64{`9' 2"`: 110 * .0254, `14 in`: 14 * .0254, "2.8 m": 2.8, "90 cm": .9, "3": 3, `6'`: 6 * .3048} {
		if got, ok := measure(s, "m"); !ok || math.Abs(got-want) > 1e-9 {
			t.Errorf("%s = %v, %v", s, got, ok)
		}
	}
	for _, s := range []string{"", "tall", "NaN", "1 x 2"} {
		if v, ok := measure(s, "m"); ok {
			t.Errorf("%q = %v", s, v)
		}
	}
}

// The guide's example fixes are read as they stand.
func TestGuideExamples(t *testing.T) {
	raw, err := os.ReadFile("../../docs/house-plan.md")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, part := range strings.Split(string(raw), "```json\n")[1:] {
		s, _, _ := strings.Cut(part, "```")
		if strings.HasPrefix(s, `"add"`) {
			s = `{"floors":[{` + s + `}]}`
		}
		if _, err := ReadFixes([]byte(s)); err != nil {
			t.Errorf("%v in %s", err, s)
		}
		n++
	}
	if n != 2 {
		t.Errorf("%d examples", n)
	}
}
