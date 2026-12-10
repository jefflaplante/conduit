package surface

import (
	"context"
	"strings"
	"testing"
)

func putTile(t *testing.T, hub *Hub, id string, root Node) {
	t.Helper()
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: id, Title: strings.ToUpper(id), Root: root}}); err != nil {
		t.Fatal(err)
	}
}

func waterTile() Node {
	return Node{"type": "stack", "children": []interface{}{
		Node{"type": "metric", "id": "now", "label": "Now", "value": "1"},
		Node{"type": "spark", "id": "trend", "values": []interface{}{float64(1), float64(2)}},
	}}
}

func TestHomePutFields(t *testing.T) {
	hub := NewHub(NewStore(DefaultLimits(), 0))
	put := func(fields []Field, root Node) error {
		_, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "water", Root: root, Fields: fields}})
		return err
	}
	fieldsNow := func() string {
		w, _ := hub.HomeWidget("water")
		return FieldList(w.Fields)
	}
	steps := []struct {
		name    string
		fields  []Field
		root    Node
		want    string
		wantErr string
	}{
		{name: "named", fields: []Field{{ID: "now", Note: "litres"}, {ID: "trend"}}, root: waterTile(), want: "now (metric: litres), trend (spark)"},
		{name: "a put without fields keeps them", root: waterTile(), want: "now (metric: litres), trend (spark)"},
		{name: "a field whose node is gone is dropped", root: Node{"type": "metric", "id": "now", "label": "Now", "value": "2"}, want: "now (metric: litres)"},
		{name: "unknown node", fields: []Field{{ID: "flow"}}, root: waterTile(), wantErr: "node ids present: now, trend"},
		{name: "empty clears", fields: []Field{}, root: waterTile(), want: "none"},
	}
	for _, s := range steps {
		err := put(s.fields, s.root)
		if s.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), s.wantErr) {
				t.Fatalf("%s: err = %v", s.name, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", s.name, err)
		}
		if got := fieldsNow(); got != s.want {
			t.Fatalf("%s: fields = %q, want %q", s.name, got, s.want)
		}
	}
}

// A change of fields changes the refresh prompt, so the job is set again.
func TestFieldChangeReschedulesRefresh(t *testing.T) {
	hub := NewHub(NewStore(DefaultLimits(), 0))
	f := &fakeRefresher{}
	hub.SetRefreshScheduler(f)
	w := &Widget{ID: "water", Root: waterTile(), Refresh: &Refresh{Every: "1h", Instructions: "read the meter"}}
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: w}); err != nil {
		t.Fatal(err)
	}
	hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "water", Root: waterTile()}})
	if f.sets != 1 {
		t.Fatalf("an unchanged tile was rescheduled: %d", f.sets)
	}
	hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "water", Root: waterTile(), Fields: []Field{{ID: "now"}}}})
	if f.sets != 2 {
		t.Fatalf("new fields did not reschedule: %d", f.sets)
	}
}

func TestPatchHomeData(t *testing.T) {
	hub := NewHub(NewStore(DefaultLimits(), 0))
	putTile(t, hub, "plain", waterTile())
	if _, _, err := hub.PatchHomeData(context.Background(), "plain", map[string]interface{}{"now": map[string]interface{}{"value": "2"}}); err == nil || !strings.Contains(err.Error(), "has no fields") {
		t.Fatalf("tile without fields: %v", err)
	}
	w := &Widget{ID: "water", Title: "Water", Order: 3, Span: 2, Root: waterTile(), Fields: []Field{{ID: "now"}},
		Refresh: &Refresh{Every: "1h", Instructions: "read"}}
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: w}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := hub.PatchHomeData(context.Background(), "water", map[string]interface{}{"trend": map[string]interface{}{"values": []interface{}{float64(1)}}}); err == nil || !strings.Contains(err.Error(), "fields are: now") {
		t.Fatalf("unknown field: %v", err)
	}
	if _, _, err := hub.PatchHomeData(context.Background(), "water", nil); err == nil {
		t.Fatal("no data accepted")
	}
	if _, _, err := hub.PatchHomeData(context.Background(), "water", map[string]interface{}{"now": map[string]interface{}{"value": "7"}}); err != nil {
		t.Fatal(err)
	}
	got, _ := hub.HomeWidget("water")
	if findNode(got.Root, "now")["value"] != "7" || got.Title != "Water" || got.Order != 3 || got.Span != 2 || got.Refresh == nil || len(got.Fields) != 1 {
		t.Fatalf("tile after patch = %+v", got)
	}
	if findNode(got.Root, "trend") == nil {
		t.Fatal("the rest of the scene was lost")
	}
}

func TestTileViewSaveAndShow(t *testing.T) {
	hub, _, _ := newViewsHub(t)
	f := &fakeRefresher{}
	hub.SetRefreshScheduler(f)
	w := &Widget{ID: "water", Title: "Water", Span: 2, Root: waterTile(), Refresh: &Refresh{Every: "1h", Instructions: "read the meter"}}
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: w}); err != nil {
		t.Fatal(err)
	}
	v, _, err := hub.SaveTileView("water", ViewInput{Name: "water", Fields: []FieldSpec{{ID: "now", Note: "litres"}}})
	if err != nil {
		t.Fatal(err)
	}
	if v.Tiles[0].Refresh == nil || v.Tiles[0].Span != 2 || FieldList(v.Fields) != "now (metric: litres)" {
		t.Fatalf("view = %+v", v)
	}
	if _, _, err := hub.SaveTileView("nope", ViewInput{Name: "x"}); err == nil {
		t.Fatal("unknown tile saved")
	}
	hub.PlaceHome(Placement{ID: "weather", Page: "1", Order: intPtr(5)})
	if _, _, err := hub.SaveTileView("weather", ViewInput{Name: "x"}); err == nil || !strings.Contains(err.Error(), "built-in") {
		t.Fatalf("placement-only: %v", err)
	}

	// Shown under another id on a new page, with data.
	if _, _, err := hub.SetHomePage("", "Energy", 0); err != nil {
		t.Fatal(err)
	}
	order := 4
	res, _, id, err := hub.ShowTileView(context.Background(), "water", TileTarget{ID: "water-2", Page: "Energy", Order: &order},
		map[string]interface{}{"now": map[string]interface{}{"value": "9"}})
	if err != nil || id != "water-2" || res.Rev == 0 {
		t.Fatalf("show: %v %+v", err, res)
	}
	shown, _ := hub.HomeWidget("water-2")
	if shown.Page != "energy" || shown.Order != 4 || shown.Span != 2 || shown.Title != "Water" ||
		findNode(shown.Root, "now")["value"] != "9" || FieldList(shown.Fields) != "now (metric: litres)" {
		t.Fatalf("shown = %+v", shown)
	}
	// A copy under another id does not start a second recurring job.
	if _, ok := f.set["water-2"]; ok || shown.Refresh != nil {
		t.Fatalf("a copy under another id was scheduled: %+v", shown.Refresh)
	}
	// Asked for explicitly, it is, with the view's instructions.
	if _, _, _, err := hub.ShowTileView(context.Background(), "water", TileTarget{ID: "water-3", Refresh: &Refresh{Every: "2h"}}, nil); err != nil {
		t.Fatal(err)
	}
	if w3, _ := hub.HomeWidget("water-3"); w3.Refresh == nil || w3.Refresh.Instructions != "read the meter" || f.set["water-3"] == "" {
		t.Fatalf("explicit refresh = %+v", w3.Refresh)
	}
	// Under its own id the view's schedule comes back with the tile.
	hub.ApplyHome(&Op{Op: OpWidgetRemove, WidgetID: "water"})
	if _, _, _, err := hub.ShowTileView(context.Background(), "water", TileTarget{}, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.set["water"]; !ok {
		t.Fatal("the tile shown under its own id lost its schedule")
	}
	saved, _ := hub.SavedView("water")
	if findNode(saved.Tiles[0].Root, "now")["value"] != "9" {
		t.Fatal("latest data not kept")
	}
	if _, _, _, err := hub.ShowTileView(context.Background(), "water", TileTarget{Page: "9"}, nil); err == nil || !strings.Contains(err.Error(), "pages are") {
		t.Fatalf("unknown page: %v", err)
	}
}

func TestPageViewSaveAndShow(t *testing.T) {
	hub, _, _ := newViewsHub(t)
	if _, _, err := hub.SetHomePage("", "Energy", 0); err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"power", "water"} {
		w := &Widget{ID: id, Title: id, Order: i + 1, Page: "energy", Root: Node{"type": "metric", "id": "now", "label": id, "value": "1"}}
		if _, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: w}); err != nil {
			t.Fatal(err)
		}
	}
	hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "secret", Hidden: true, Page: "energy", Root: Node{"type": "spacer"}}})
	hub.PlaceHome(Placement{ID: "weather", Page: "energy"})

	v, _, err := hub.SavePageView("Energy", ViewInput{Name: "energy", Description: "Power and water"})
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Tiles) != 2 || v.PageName != "Energy" || fieldIDs(v.Fields) != "power/now, water/now" {
		t.Fatalf("view = %+v fields %s", v, fieldIDs(v.Fields))
	}
	if _, _, err := hub.SavePageView("1", ViewInput{Name: "empty"}); err == nil || !strings.Contains(err.Error(), "no tiles") {
		t.Fatalf("empty page: %v", err)
	}

	// The page goes away; showing the view makes it again by name.
	if _, _, _, err := hub.RemoveHomePage("energy"); err != nil {
		t.Fatal(err)
	}
	putTile(t, hub, "extra", Node{"type": "divider"})
	res, page, _, err := hub.ShowPageView(context.Background(), "energy", "", map[string]interface{}{"water/now": map[string]interface{}{"value": "5"}})
	if err != nil || page.Name != "Energy" || res.Rev == 0 {
		t.Fatalf("show: %v %+v %+v", err, page, res)
	}
	for _, id := range []string{"power", "water"} {
		w, _ := hub.HomeWidget(id)
		if w.Page != page.ID {
			t.Fatalf("%s on page %q, want %q", id, w.Page, page.ID)
		}
		if FieldList(w.Fields) != "now (metric)" {
			t.Fatalf("%s fields = %s", id, FieldList(w.Fields))
		}
	}
	if w, _ := hub.HomeWidget("water"); findNode(w.Root, "now")["value"] != "5" {
		t.Fatalf("data not merged: %v", w.Root)
	}

	// Shown onto page 1: the page's own tiles that the view lacks are
	// removed, built-in placements stay.
	if _, _, _, err := hub.ShowPageView(context.Background(), "energy", "1", map[string]interface{}{"nope": map[string]interface{}{}}); err == nil || !strings.Contains(err.Error(), "fields are: power/now, water/now") {
		t.Fatalf("unknown field: %v", err)
	}
	if _, _, _, err := hub.ShowPageView(context.Background(), "energy", "1", nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := hub.HomeWidget("extra"); ok {
		t.Fatal("a tile of the target page the view lacks was kept")
	}
	if w, ok := hub.HomeWidget("weather"); !ok || !w.PlacementOnly() {
		t.Fatal("a built-in placement was removed")
	}
	if w, _ := hub.HomeWidget("water"); w.Page != "main" || findNode(w.Root, "now")["value"] != "5" {
		t.Fatalf("water = %+v (latest data should be kept)", w)
	}
}

func TestPageViewShowChecksTheTileLimit(t *testing.T) {
	lim := DefaultLimits()
	lim.MaxWidgets = 3
	hub := NewHub(NewStore(lim, 0))
	hub.SetHomePage("", "Energy", 0)
	for _, id := range []string{"a", "b"} {
		hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: id, Page: "energy", Root: Node{"type": "metric", "id": "v", "label": id, "value": "1"}}})
	}
	if _, _, err := hub.SavePageView("energy", ViewInput{Name: "pair"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		hub.ApplyHome(&Op{Op: OpWidgetRemove, WidgetID: id})
	}
	putTile(t, hub, "x", Node{"type": "divider"})
	putTile(t, hub, "y", Node{"type": "divider"})
	before, _ := hub.HomeSnapshotFor(true)
	if _, _, _, err := hub.ShowPageView(context.Background(), "pair", "energy", nil); err == nil || !strings.Contains(err.Error(), "limit is 3") {
		t.Fatalf("err = %v", err)
	}
	after, _ := hub.HomeSnapshotFor(true)
	if after.Rev != before.Rev {
		t.Fatal("a refused show changed the home screen")
	}
}

func TestHomeLoadDropsLostFields(t *testing.T) {
	p := &memPersister{saved: []*Widget{{ID: "water", Root: waterTile(),
		Fields: []Field{{ID: "now", Type: "metric"}, {ID: "gone", Type: "gauge"}}}}}
	hub := NewHub(NewStore(DefaultLimits(), 0))
	hub.SetHomePersister(p)
	w, ok := hub.HomeWidget("water")
	if !ok || FieldList(w.Fields) != "now (metric)" {
		t.Fatalf("fields after load = %+v", w)
	}
}
