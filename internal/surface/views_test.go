package surface

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

type memViews struct {
	saved   map[string]*View
	deleted []string
	loadErr error
	saveErr error
}

func (m *memViews) LoadViews() ([]*View, error) {
	if m.loadErr != nil {
		return nil, m.loadErr
	}
	var out []*View
	for _, v := range m.saved {
		c, _ := cloneView(v)
		out = append(out, c)
	}
	return out, nil
}

func (m *memViews) SaveView(v *View) error {
	if m.saveErr != nil {
		return m.saveErr
	}
	if m.saved == nil {
		m.saved = map[string]*View{}
	}
	c, _ := cloneView(v)
	m.saved[v.Name] = c
	return nil
}

func (m *memViews) DeleteView(name string) error {
	delete(m.saved, name)
	m.deleted = append(m.deleted, name)
	return nil
}

// energyScene is a canvas with two data nodes and a layout around them.
func energyScene() Node {
	return Node{"type": "stack", "id": "top", "children": []interface{}{
		Node{"type": "metric", "id": "power", "label": "Power", "value": "1.0", "unit": "kW"},
		Node{"type": "gauge", "id": "flow", "label": "Flow", "value": float64(3), "max": float64(10)},
		Node{"type": "spacer", "id": "gap"},
		Node{"type": "text", "value": "no id, not a field"},
	}}
}

func newViewsHub(t *testing.T) (*Hub, *memViews, *[][]ViewSummary) {
	t.Helper()
	hub := NewHub(NewStore(DefaultLimits(), 0))
	p := &memViews{}
	hub.SetViewPersister(p)
	var told [][]ViewSummary
	hub.SetViewsNotifier(func(list []ViewSummary) { told = append(told, list) })
	return hub, p, &told
}

func drawCanvas(t *testing.T, hub *Hub, key string, root Node) {
	t.Helper()
	if _, err := hub.Apply(key, &Op{Op: OpCanvasSet, Canvas: &Canvas{Title: "Energy", Root: root}}); err != nil {
		t.Fatal(err)
	}
}

func TestSaveCanvasViewFields(t *testing.T) {
	cases := []struct {
		name    string
		in      ViewInput
		want    string // field list, or "" when an error is expected
		wantErr string
	}{
		{name: "derived", in: ViewInput{Name: "energy"}, want: "power (metric), flow (gauge)"},
		{name: "named with note", in: ViewInput{Name: "energy", Fields: []FieldSpec{{ID: "flow", Note: "litres per minute"}}}, want: "flow (gauge: litres per minute)"},
		{name: "unknown field", in: ViewInput{Name: "energy", Fields: []FieldSpec{{ID: "nope"}}}, wantErr: "node ids present: top, power, flow, gap"},
		{name: "named twice", in: ViewInput{Name: "energy", Fields: []FieldSpec{{ID: "flow"}, {ID: "flow"}}}, wantErr: "named twice"},
		{name: "bad name", in: ViewInput{Name: "Energy"}, wantErr: "not a view name"},
		{name: "long name", in: ViewInput{Name: strings.Repeat("a", 41)}, wantErr: "not a view name"},
		{name: "long description", in: ViewInput{Name: "energy", Description: strings.Repeat("d", 201)}, wantErr: "limit is 200"},
		{name: "long note", in: ViewInput{Name: "energy", Fields: []FieldSpec{{ID: "flow", Note: strings.Repeat("n", 201)}}}, wantErr: "limit is 200"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hub, _, _ := newViewsHub(t)
			drawCanvas(t, hub, "s1", energyScene())
			v, _, err := hub.SaveCanvasView("s1", tc.in)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				if list, _ := hub.ViewSummaries(); len(list) != 0 {
					t.Fatalf("a refused save was stored: %v", list)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := FieldList(v.Fields); got != tc.want {
				t.Fatalf("fields = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSaveCanvasViewNeedsACanvas(t *testing.T) {
	hub, _, _ := newViewsHub(t)
	if _, _, err := hub.SaveCanvasView("s1", ViewInput{Name: "x"}); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("err = %v", err)
	}
}

func TestShowCanvasViewMergesData(t *testing.T) {
	cases := []struct {
		name    string
		data    map[string]interface{}
		check   func(t *testing.T, root Node)
		wantErr string
	}{
		{name: "no data shows the saved scene", check: func(t *testing.T, root Node) {
			if findNode(root, "power")["value"] != "1.0" {
				t.Fatalf("power = %v", findNode(root, "power"))
			}
		}},
		{name: "a key replaces", data: map[string]interface{}{"power": map[string]interface{}{"value": "2.5", "delta": "+1.5"}}, check: func(t *testing.T, root Node) {
			p := findNode(root, "power")
			if p["value"] != "2.5" || p["delta"] != "+1.5" || p["unit"] != "kW" || p["label"] != "Power" {
				t.Fatalf("power = %v", p)
			}
		}},
		{name: "null removes", data: map[string]interface{}{"power": map[string]interface{}{"unit": nil}}, check: func(t *testing.T, root Node) {
			if _, has := findNode(root, "power")["unit"]; has {
				t.Fatal("unit kept")
			}
		}},
		{name: "unknown field lists the fields", data: map[string]interface{}{"gap": map[string]interface{}{"size": float64(2)}}, wantErr: "fields are: power, flow"},
		{name: "not an object", data: map[string]interface{}{"power": "3"}, wantErr: "must be an object"},
		{name: "type cannot change", data: map[string]interface{}{"power": map[string]interface{}{"type": "gauge"}}, wantErr: "keeps its id and type"},
		{name: "id cannot change", data: map[string]interface{}{"flow": map[string]interface{}{"id": "x"}}, wantErr: "keeps its id and type"},
		{name: "schema still applies", data: map[string]interface{}{"flow": map[string]interface{}{"value": "high"}}, wantErr: "data.flow.value: must be a finite number"},
		{name: "required prop cannot go", data: map[string]interface{}{"power": map[string]interface{}{"label": nil}}, wantErr: "is required"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hub, p, _ := newViewsHub(t)
			drawCanvas(t, hub, "s1", energyScene())
			if _, _, err := hub.SaveCanvasView("s1", ViewInput{Name: "energy"}); err != nil {
				t.Fatal(err)
			}
			hub.Store().Apply("s2", &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: Node{"type": "divider"}}})
			before := hub.Store().Snapshot("s2").Rev
			res, v, err := hub.ShowCanvasView(context.Background(), "s2", "energy", tc.data)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				if hub.Store().Snapshot("s2").Rev != before {
					t.Fatal("a refused show changed the canvas")
				}
				if findNode(p.saved["energy"].Canvas.Root, "power")["value"] != "1.0" {
					t.Fatal("a refused show changed the saved data")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if res.Rev != before+1 || v.Name != "energy" {
				t.Fatalf("res = %+v", res)
			}
			shown := hub.Store().Snapshot("s2").Canvas
			if shown.Title != "Energy" {
				t.Fatalf("title = %q", shown.Title)
			}
			tc.check(t, shown.Root)
			// The view keeps the latest data (in memory and saved).
			saved, _ := hub.SavedView("energy")
			tc.check(t, saved.Canvas.Root)
			tc.check(t, p.saved["energy"].Canvas.Root)
		})
	}
}

func TestShowCanvasViewUnknownAndWrongKind(t *testing.T) {
	hub, _, _ := newViewsHub(t)
	drawCanvas(t, hub, "s1", energyScene())
	hub.SaveCanvasView("s1", ViewInput{Name: "energy"})
	if _, _, err := hub.ShowCanvasView(context.Background(), "s1", "nope", nil); err == nil || !strings.Contains(err.Error(), "canvas views: energy") {
		t.Fatalf("err = %v", err)
	}
	putTile(t, hub, "water", Node{"type": "metric", "id": "now", "label": "Now", "value": "1"})
	if _, _, err := hub.SaveTileView("water", ViewInput{Name: "water"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := hub.ShowCanvasView(context.Background(), "s1", "water", nil); err == nil || !strings.Contains(err.Error(), "is a tile view") {
		t.Fatalf("err = %v", err)
	}
}

func TestViewKindsLimitAndForget(t *testing.T) {
	hub, p, told := newViewsHub(t)
	drawCanvas(t, hub, "s1", energyScene())
	if _, _, err := hub.SaveCanvasView("s1", ViewInput{Name: "energy", Description: "Today"}); err != nil {
		t.Fatal(err)
	}
	if len(*told) != 1 || (*told)[0][0] != (ViewSummary{Name: "energy", Kind: "canvas", Description: "Today"}) {
		t.Fatalf("told %v", *told)
	}
	// Same name and kind replaces; the list is unchanged, so nobody is told.
	if _, _, err := hub.SaveCanvasView("s1", ViewInput{Name: "energy", Description: "Today"}); err != nil {
		t.Fatal(err)
	}
	if len(*told) != 1 {
		t.Fatalf("an unchanged list was sent again: %v", *told)
	}
	// Another kind with that name is refused.
	putTile(t, hub, "water", Node{"type": "metric", "id": "now", "label": "Now", "value": "1"})
	if _, _, err := hub.SaveTileView("water", ViewInput{Name: "energy"}); err == nil || !strings.Contains(err.Error(), "already a canvas view") {
		t.Fatalf("err = %v", err)
	}
	for i := 1; i < MaxViews; i++ {
		if _, _, err := hub.SaveCanvasView("s1", ViewInput{Name: fmt.Sprintf("v%d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := hub.SaveCanvasView("s1", ViewInput{Name: "one-more"}); err == nil || !strings.Contains(err.Error(), "forget one first") {
		t.Fatalf("65th view: %v", err)
	}
	if _, err := hub.ForgetView("v3"); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.saved["v3"]; ok || len(p.deleted) != 1 {
		t.Fatalf("forget did not reach storage: %v", p.deleted)
	}
	if _, _, err := hub.SaveCanvasView("s1", ViewInput{Name: "one-more"}); err != nil {
		t.Fatalf("after forget: %v", err)
	}
	if _, err := hub.ForgetView("v3"); err == nil || !strings.Contains(err.Error(), "views: energy") {
		t.Fatalf("forget unknown: %v", err)
	}
	if list, _ := hub.ViewSummaries(); len(list) != MaxViews {
		t.Fatalf("%d views", len(list))
	}
}

func TestViewsLoadDropsInvalid(t *testing.T) {
	good := &View{Name: "good", Kind: ViewKindCanvas, Canvas: &Canvas{Root: energyScene()}, Fields: DefaultFields(energyScene(), "")}
	p := &memViews{saved: map[string]*View{
		"good":      good,
		"badscene":  {Name: "badscene", Kind: ViewKindCanvas, Canvas: &Canvas{Root: Node{"type": "iframe"}}},
		"lostfield": {Name: "lostfield", Kind: ViewKindCanvas, Canvas: &Canvas{Root: Node{"type": "divider"}}, Fields: []Field{{ID: "gone", Type: "metric"}}},
		"BadName":   {Name: "BadName", Kind: ViewKindCanvas, Canvas: &Canvas{Root: Node{"type": "divider"}}},
		"nokind":    {Name: "nokind", Kind: "poster", Canvas: &Canvas{Root: Node{"type": "divider"}}},
	}}
	hub := NewHub(NewStore(DefaultLimits(), 0))
	var dropped []string
	hub.SetViewLoadWarner(func(names []string) { dropped = names })
	hub.SetViewPersister(p)
	list, err := hub.ViewSummaries()
	if err != nil || len(list) != 1 || list[0].Name != "good" {
		t.Fatalf("list = %v, %v", list, err)
	}
	if strings.Join(dropped, ",") != "BadName,badscene,lostfield,nokind" {
		t.Fatalf("dropped = %v", dropped)
	}
}

func TestViewsLoadErrorIsRetried(t *testing.T) {
	p := &memViews{loadErr: errors.New("db not ready")}
	hub := NewHub(NewStore(DefaultLimits(), 0))
	hub.SetViewPersister(p)
	if _, err := hub.ViewSummaries(); err == nil {
		t.Fatal("load error swallowed")
	}
	p.loadErr = nil
	if list, err := hub.ViewSummaries(); err != nil || len(list) != 0 {
		t.Fatalf("retry: %v %v", list, err)
	}
}

func TestViewSaveFailureIsAWarning(t *testing.T) {
	hub, p, _ := newViewsHub(t)
	p.saveErr = errors.New("disk full")
	drawCanvas(t, hub, "s1", energyScene())
	_, warning, err := hub.SaveCanvasView("s1", ViewInput{Name: "energy"})
	if err != nil || !strings.Contains(warning, "disk full") {
		t.Fatalf("warning = %q, err = %v", warning, err)
	}
	if _, ok := hub.SavedView("energy"); !ok {
		t.Fatal("view not kept in memory")
	}
}

func TestRefreshInstructionsOnlyForCanvas(t *testing.T) {
	hub, _, _ := newViewsHub(t)
	putTile(t, hub, "water", Node{"type": "metric", "id": "now", "label": "Now", "value": "1"})
	if _, _, err := hub.SaveTileView("water", ViewInput{Name: "water", RefreshInstructions: "fetch"}); err == nil {
		t.Fatal("refresh_instructions accepted on a tile view")
	}
	drawCanvas(t, hub, "s1", energyScene())
	v, _, err := hub.SaveCanvasView("s1", ViewInput{Name: "energy", RefreshInstructions: "  read the meter  "})
	if err != nil || v.RefreshInstructions != "read the meter" {
		t.Fatalf("v = %+v, %v", v, err)
	}
}

// Fields never reach a client: a widget's JSON is the same with or
// without them, so clients without surface.views.v1 see the same bytes.
func TestWidgetFieldsAreNotOnTheWire(t *testing.T) {
	w := Widget{ID: "water", Slot: HomeScope, Root: Node{"type": "metric", "id": "now", "label": "Now", "value": "1"}}
	plain, _ := json.Marshal(w)
	w.Fields = []Field{{ID: "now", Type: "metric", Note: "litres"}}
	with, _ := json.Marshal(w)
	if string(plain) != string(with) {
		t.Fatalf("fields changed the frame:\n%s\n%s", plain, with)
	}
}
