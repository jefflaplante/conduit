package house

import (
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite"
)

const samplePath = "testdata/sample.json"

func sample(t *testing.T) *Plan {
	t.Helper()
	raw, err := os.ReadFile(samplePath)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParseSample(t *testing.T) {
	p := sample(t)
	if len(p.Floors) != 2 || len(p.Rooms) != 7 || p.Parameters != 7 || len(p.Tag) != 32 {
		t.Fatalf("floors %d rooms %d parameters %d tag %q", len(p.Floors), len(p.Rooms), p.Parameters, p.Tag)
	}
	for _, r := range p.Rooms {
		x, y := r.Middle()
		if got, ok := p.RoomAt(r.Floor, x, y); !ok || got.Name != r.Name {
			t.Errorf("the middle of %s is in %q", r.Name, got.Name)
		}
	}
	if _, ok := p.RoomAt("ground", -3, 1); ok {
		t.Error("a point outside is in a room")
	}
	// A room around a corner: the middle of its box is outside it.
	bent := Room{Ring: []float64{0, 0, 6, 0, 6, 1, 1, 1, 1, 6, 0, 6}}
	if x, y := bent.Middle(); !bent.Contains(x, y) {
		t.Errorf("middle %v, %v is outside the room", x, y)
	}
}

func TestParseRefuses(t *testing.T) {
	raw, _ := os.ReadFile(samplePath)
	edit := func(f func(m map[string]any)) []byte {
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		f(m)
		out, _ := json.Marshal(m)
		return out
	}
	entity := func(k string, v any) []byte {
		return edit(func(m map[string]any) { m["entities"].([]any)[0].(map[string]any)[k] = v })
	}
	param := func(k string, v any) []byte {
		return edit(func(m map[string]any) { m["parameters"].([]any)[0].(map[string]any)[k] = v })
	}
	for name, doc := range map[string][]byte{
		"not json":         []byte("Private Lane 5"),
		"two documents":    append(append([]byte{}, raw...), raw...),
		"format":           edit(func(m map[string]any) { m["format"] = "dxf" }),
		"version":          edit(func(m map[string]any) { m["version"] = 1 }),
		"units":            edit(func(m map[string]any) { m["units"] = "ft" }),
		"no floors":        edit(func(m map[string]any) { m["floors"] = []any{} }),
		"no entities":      edit(func(m map[string]any) { m["entities"] = []any{} }),
		"parameter name":   param("id", "a; drop"),
		"parameter range":  param("min", 5.0),
		"no default":       param("default", nil),
		"unknown floor":    entity("floor", "attic"),
		"kind":             entity("kind", "spline"),
		"odd points":       entity("p", []any{1, 2, 3, 4, 5, 6, 7}),
		"few points":       entity("p", []any{1, 2, 3, 4}),
		"far away":         entity("p", []any{1, 2, 3, 4, 5, 1e7}),
		"unknown move":     entity("d", map[string]any{"nope": []any{1, 0}}),
		"short move":       entity("d", map[string]any{"hall_wall": []any{1, 0, 1}}),
		"height":           entity("z", []any{1}),
		"control in name":  entity("name", "Den\x07"),
		"direction change": entity("name", "Den\u202e"),
		"too large":        bytes.Repeat([]byte(" "), MaxPlanBytes+1),
	} {
		_, err := Parse(doc)
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "Private") || strings.Contains(err.Error(), "attic") {
			t.Errorf("%s: the error quotes the file: %v", name, err)
		}
	}
}

func TestFiles(t *testing.T) {
	root := t.TempDir()
	f := NewFiles(root)
	if ids, err := f.IDs(); err != nil || len(ids) != 0 {
		t.Fatalf("ids %v %v", ids, err)
	}
	if _, err := f.Plan("home"); !errors.Is(err, ErrNoPlan) {
		t.Fatalf("plan of nothing: %v", err)
	}
	if _, err := os.Stat(f.Dir()); err == nil {
		t.Fatal("reading created the directory")
	}
	if _, err := f.Import("../x", samplePath); err == nil {
		t.Fatal("a path was taken as an id")
	}
	p, err := f.Import("home", samplePath)
	if err != nil {
		t.Fatal(err)
	}
	for path, mode := range map[string]os.FileMode{f.Dir(): 0o700, filepath.Join(f.Dir(), "home.json"): 0o600} {
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != mode {
			t.Errorf("%s: %v %v", path, st.Mode(), err)
		}
	}
	got, zipped, err := f.Zipped("home")
	if err != nil || got.Tag != p.Tag {
		t.Fatalf("zipped: %v", err)
	}
	r, _ := gzip.NewReader(bytes.NewReader(zipped))
	if raw, _ := io.ReadAll(r); !bytes.Equal(raw, p.Raw) {
		t.Error("the gzipped plan differs")
	}
	// A refused import leaves the stored plan and no temporary file.
	bad := filepath.Join(root, "bad.json")
	_ = os.WriteFile(bad, []byte("{}"), 0o600)
	if _, err := f.Import("home", bad); err == nil {
		t.Fatal("an empty plan was imported")
	}
	if ids, _ := f.IDs(); len(ids) != 1 || ids[0] != "home" {
		t.Errorf("ids %v", ids)
	}
	if left, _ := os.ReadDir(f.Dir()); len(left) != 1 {
		t.Errorf("left behind: %v", left)
	}
	if err := f.Remove("home"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Plan("home"); !errors.Is(err, ErrNoPlan) || !errors.Is(f.Remove("home"), ErrNoPlan) {
		t.Error("removed twice")
	}
}

func TestCheck(t *testing.T) {
	p := sample(t)
	at, err := p.Check(Placement{Entity: "light.den", Floor: "ground", X: 2.25, Y: 5.5, Z: 2.5})
	if err != nil || at.Room != "Den" || *at.DX != 0.5 || *at.DY != 0.5 {
		t.Fatalf("placed %+v %v", at, err)
	}
	third := 0.3
	if at, err = p.Check(Placement{Floor: "ground", Room: "den", X: 1, Y: 5, DX: &third, DY: &third}); err != nil || *at.DX != third || at.Room != "Den" {
		t.Errorf("the client's own fractions: %+v %v", at, err)
	}
	if at, err = p.Check(Placement{Floor: "ground", X: -4, Y: 1}); err != nil || at.Room != "" || at.DX != nil {
		t.Errorf("outdoors: %+v %v", at, err)
	}
	nan := math.NaN()
	for name, bad := range map[string]Placement{
		"floor":    {Floor: "attic"},
		"room":     {Floor: "ground", Room: "Loft"},
		"number":   {Floor: "ground", X: nan},
		"fraction": {Floor: "ground", Room: "Den", DX: &nan, DY: &nan},
		"label":    {Floor: "ground", Label: strings.Repeat("x", MaxLabel+1)},
	} {
		if _, err := p.Check(bad); !errors.Is(err, ErrPlacement) {
			t.Errorf("%s: %v", name, err)
		}
	}
	loft, _ := p.Room("upper", "loft")
	if at := loft.PlaceInRoom("light.loft", 1); at.Z != 4 || at.Room != "Loft" {
		t.Errorf("in the loft: %+v", at)
	}
}

func TestOutside(t *testing.T) {
	p := sample(t)
	den, _ := p.Room("ground", "Den")
	at, ok := p.PlaceOutside("light.porch", den, "west", 2.4)
	if !ok || !at.Outside() || at.Y <= 7 || at.X != 2.25 || at.Z != 2.4 || at.Room != "Den" {
		t.Fatalf("west of the den: %+v", at)
	}
	for _, side := range []string{"north", "east", "up"} {
		if at, ok := p.PlaceOutside("light.porch", den, side, 2.4); ok {
			t.Errorf("%s of the den is indoors: %+v", side, at)
		}
	}
	if got, err := p.Check(at); err != nil || !got.Outside() || got != at {
		t.Fatalf("checked %+v %v", got, err)
	}
	far := 21.0
	for name, change := range map[string]func(*Placement){
		"half":         func(p *Placement) { p.OY = nil },
		"no room":      func(p *Placement) { p.Room = "" },
		"no fractions": func(p *Placement) { p.DX = nil },
		"far":          func(p *Placement) { p.OX = &far },
	} {
		bad := at
		change(&bad)
		if _, err := p.Check(bad); !errors.Is(err, ErrPlacement) {
			t.Errorf("%s: %v", name, err)
		}
	}

	// A client that does not know them leaves ox and oy out.
	old := at
	old.OX, old.OY = nil, nil
	if got := p.Kept(old, &at); got != at {
		t.Errorf("another label: %+v", got)
	}
	if got := p.Kept(old, nil); !got.Outside() || math.Abs(*got.OX-*at.OX) > 1e-9 || math.Abs(*got.OY-*at.OY) > 1e-9 {
		t.Errorf("taken out and back: %+v", got)
	}
	in := den.PlaceInRoom("light.porch", 1)
	if got := p.Kept(in, &at); got.Outside() {
		t.Errorf("moved into the den: %+v", got)
	}
	if got := p.Kept(old, &in); !got.Outside() {
		t.Errorf("that move taken back: %+v", got)
	}
	// Indoors by an older plan: as it was stored.
	if got := p.Kept(old, &old); got.Outside() {
		t.Errorf("was never outside: %+v", got)
	}
}

func testDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(`CREATE TABLE house_placements (house TEXT, entity TEXT, floor TEXT, x REAL, y REAL, z REAL,
		room TEXT DEFAULT '', dx REAL, dy REAL, ox REAL, oy REAL, label TEXT DEFAULT '', shows TEXT NOT NULL DEFAULT '', camera TEXT NOT NULL DEFAULT '', updated_at INTEGER, PRIMARY KEY (house, entity));
		CREATE TABLE house_revs (house TEXT PRIMARY KEY, rev INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestStore(t *testing.T) {
	ctx := context.Background()
	s := NewStore(testDB(t))
	p := sample(t)
	den, _ := p.Room("ground", "Den")
	for i, id := range []string{"light.a", "light.b", "light.a"} {
		if rev, err := s.Put(ctx, "home", den.PlaceInRoom(id, float64(i))); err != nil || rev != int64(i+1) {
			t.Fatalf("put %d: rev %d %v", i, rev, err)
		}
	}
	if _, err := s.Put(ctx, "cabin", Placement{Entity: "light.a", Floor: "one"}); err != nil {
		t.Fatal(err)
	}
	all, revs, err := s.All(ctx)
	if err != nil || len(all["home"]) != 2 || len(all["cabin"]) != 1 || revs["home"] != 3 || revs["cabin"] != 1 {
		t.Fatalf("all %+v %v %v", all, revs, err)
	}
	if a := all["home"]["light.a"]; a.Z != 2 || *a.DX != 0.5 {
		t.Errorf("moved %+v", a)
	}
	porch, _ := sample(t).PlaceOutside("light.porch", den, "west", 2)
	if _, err := s.Put(ctx, "yard", porch); err != nil {
		t.Fatal(err)
	}
	if yard, _, err := s.All(ctx); err != nil || !yard["yard"]["light.porch"].Outside() || *yard["yard"]["light.porch"].OY != *porch.OY ||
		yard["home"]["light.a"].Outside() {
		t.Errorf("outside %+v %v", yard["yard"], err)
	}
	if a := all["cabin"]["light.a"]; a.DX != nil {
		t.Errorf("without a room %+v", a)
	}
	as := all["home"]["light.b"]
	as.Shows = ShowsSwitch
	if _, err := s.Put(ctx, "home", as); err != nil {
		t.Fatal(err)
	}
	if all, _, err = s.All(ctx); err != nil || all["home"]["light.b"].Shows != ShowsSwitch {
		t.Errorf("shows %+v %v", all["home"]["light.b"], err)
	}
	if rev, err := s.Delete(ctx, "home", "light.a"); err != nil || rev != 5 {
		t.Errorf("delete: %d %v", rev, err)
	}
	if _, err := s.Delete(ctx, "home", "light.a"); !errors.Is(err, ErrNotPlaced) {
		t.Errorf("deleted twice: %v", err)
	}
	// Full: nothing new, but what is there still moves.
	tx, _ := s.db.Begin()
	for i := range MaxPlacements - 1 {
		_, _ = tx.Exec(`INSERT INTO house_placements (house, entity, floor, x, y, z, updated_at) VALUES ('home', ?, 'ground', 0, 0, 0, 0)`, i)
	}
	_ = tx.Commit()
	if _, err := s.Put(ctx, "home", Placement{Entity: "light.new", Floor: "ground"}); !errors.Is(err, ErrFull) {
		t.Errorf("past the limit: %v", err)
	}
	if _, err := s.Put(ctx, "home", Placement{Entity: "light.b", Floor: "ground"}); err != nil {
		t.Errorf("a move in a full house: %v", err)
	}
}
