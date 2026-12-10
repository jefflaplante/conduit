package surface

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// hookImages is an image importer whose imports run a hook: the way a test
// makes something happen while a show or patch is between its read and
// its write.
type hookImages struct {
	onImport func()
	urls     int
}

func (h *hookImages) ImportPath(context.Context, string) (*ImageRef, error) {
	if h.onImport != nil {
		h.onImport()
	}
	return &ImageRef{ID: "m-new", MediaType: "image/png", Width: 4, Height: 4}, nil
}

func (h *hookImages) ImportURL(context.Context, string) (*ImageRef, error) {
	h.urls++
	return nil, errors.New("the site is down")
}

func (h *hookImages) Lookup(id string) (*ImageRef, bool) {
	return &ImageRef{ID: id, MediaType: "image/png"}, true
}

// An oversized tile after the data merge refuses the whole show before any
// change: the page's own tiles stay. (Before, they were removed first.)
func TestShowPageViewRefusesBeforeChanging(t *testing.T) {
	lim := DefaultLimits()
	lim.MaxEncodedSize = 1500
	hub := NewHub(NewStore(lim, 0))
	hub.SetHomePage("", "Energy", 0)
	hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "a", Page: "energy", Root: Node{"type": "metric", "id": "v", "label": "A", "value": "1"}}})
	if _, _, err := hub.SavePageView("energy", ViewInput{Name: "pair"}); err != nil {
		t.Fatal(err)
	}
	hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "own", Page: "energy", Root: Node{"type": "divider"}}})
	hub.ApplyHome(&Op{Op: OpWidgetRemove, WidgetID: "a"})
	before, _ := hub.HomeSnapshotFor(true)

	big := strings.Repeat("x", 1600)
	_, _, _, err := hub.ShowPageView(context.Background(), "pair", "energy", map[string]interface{}{"a/v": map[string]interface{}{"label": big}})
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") || !strings.Contains(err.Error(), "limit is 1500") {
		t.Fatalf("err = %v", err)
	}
	var partial *PartialShowError
	if errors.As(err, &partial) {
		t.Fatal("a refusal before any change was reported as partial")
	}
	after, _ := hub.HomeSnapshotFor(true)
	if after.Rev != before.Rev {
		t.Fatal("the home screen changed")
	}
	if _, ok := hub.HomeWidget("own"); !ok {
		t.Fatal("the page's own tile was lost")
	}
}

// The view's tiles go in before the page's own come out, so they must fit
// beside them; the error says how many to remove.
func TestShowPageViewPutsFirst(t *testing.T) {
	lim := DefaultLimits()
	lim.MaxWidgets = 2
	hub := NewHub(NewStore(lim, 0))
	putTile(t, hub, "a", Node{"type": "metric", "id": "v", "label": "A", "value": "1"})
	if _, _, err := hub.SavePageView("1", ViewInput{Name: "one"}); err != nil {
		t.Fatal(err)
	}
	hub.ApplyHome(&Op{Op: OpWidgetRemove, WidgetID: "a"})
	putTile(t, hub, "x", Node{"type": "divider"})
	putTile(t, hub, "y", Node{"type": "divider"})
	if _, _, _, err := hub.ShowPageView(context.Background(), "one", "1", nil); err == nil || !strings.Contains(err.Error(), "remove 1 tile(s) first") {
		t.Fatalf("err = %v", err)
	}
	hub.ApplyHome(&Op{Op: OpWidgetRemove, WidgetID: "y"})
	if _, _, _, err := hub.ShowPageView(context.Background(), "one", "1", nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := hub.HomeWidget("x"); ok {
		t.Fatal("the page's own tile was kept")
	}
	if _, ok := hub.HomeWidget("a"); !ok {
		t.Fatal("the view's tile is missing")
	}
}

func imageScene() Node {
	return Node{"type": "stack", "children": []interface{}{
		Node{"type": "metric", "id": "power", "label": "Power", "value": "1"},
		Node{"type": "image", "id": "cam", "url": "https://example.com/cam.png", "media": "m-old", "media_type": "image/png"},
		Node{"type": "image", "id": "logo", "path": "logo.png"},
	}}
}

// A re-save between a show's read and its write-back wins: the show's data
// is not written over the new view.
func TestShowDoesNotOverwriteAViewSavedMeanwhile(t *testing.T) {
	hub, p, _ := newViewsHub(t)
	imgs := &hookImages{}
	hub.SetImageImporter(imgs)
	drawCanvas(t, hub, "s1", imageScene())
	if _, _, err := hub.SaveCanvasView("s1", ViewInput{Name: "energy"}); err != nil {
		t.Fatal(err)
	}
	imgs.onImport = func() {
		imgs.onImport = nil
		drawCanvas(t, hub, "s1", Node{"type": "metric", "id": "other", "label": "Other", "value": "0"})
		if _, _, err := hub.SaveCanvasView("s1", ViewInput{Name: "energy"}); err != nil {
			t.Error(err)
		}
	}
	res, _, err := hub.ShowCanvasView(context.Background(), "s2", "energy",
		map[string]interface{}{"logo": map[string]interface{}{"path": "new-logo.png"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) == 0 || !strings.Contains(res.Warnings[0], "changed while it was shown") {
		t.Fatalf("warnings = %v", res.Warnings)
	}
	for _, v := range []*View{p.saved["energy"], mustView(t, hub, "energy")} {
		if findNode(v.Canvas.Root, "other") == nil || findNode(v.Canvas.Root, "logo") != nil {
			t.Fatalf("the newer view was overwritten: %v", v.Canvas.Root)
		}
	}
}

func mustView(t *testing.T, hub *Hub, name string) *View {
	t.Helper()
	v, ok := hub.SavedView(name)
	if !ok {
		t.Fatalf("no view %s", name)
	}
	return v
}

// Only the pictures the data names are imported: an unrelated picture
// whose source is down does not fail a data update, and one that already
// has media is not fetched again.
func TestDataImportsOnlyTouchedPictures(t *testing.T) {
	hub, _, _ := newViewsHub(t)
	imgs := &hookImages{}
	hub.SetImageImporter(imgs)
	scene := imageScene()
	findNode(scene, "logo")["media"] = "m-logo"
	drawCanvas(t, hub, "s1", scene)
	if _, _, err := hub.SaveCanvasView("s1", ViewInput{Name: "energy"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := hub.ShowCanvasView(context.Background(), "s1", "energy",
		map[string]interface{}{"power": map[string]interface{}{"value": "3"}}); err != nil {
		t.Fatalf("an unrelated picture failed the update: %v", err)
	}
	if imgs.urls != 0 {
		t.Fatalf("%d pictures were fetched again", imgs.urls)
	}
	// A picture the data gives a new path is imported, its old url and
	// media dropped.
	if _, _, err := hub.ShowCanvasView(context.Background(), "s1", "energy",
		map[string]interface{}{"cam": map[string]interface{}{"path": "snap.png"}}); err != nil {
		t.Fatal(err)
	}
	cam := findNode(hub.Store().Snapshot("s1").Canvas.Root, "cam")
	if cam["media"] != "m-new" || cam["path"] != "snap.png" || cam["url"] != nil {
		t.Fatalf("cam = %v", cam)
	}
	// The same rule for a tile patch.
	hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "cams", Root: scene, Fields: []Field{{ID: "power"}, {ID: "cam"}}}})
	if _, _, err := hub.PatchHomeData(context.Background(), "cams", map[string]interface{}{"power": map[string]interface{}{"value": "4"}}); err != nil {
		t.Fatalf("patch: %v", err)
	}
	if imgs.urls != 0 {
		t.Fatalf("a patch fetched %d pictures", imgs.urls)
	}
}

// A move made while a patch imports its pictures is kept: the merge is done
// on the tile as it is then.
func TestPatchKeepsAMoveMadeMeanwhile(t *testing.T) {
	hub := NewHub(NewStore(DefaultLimits(), 0))
	imgs := &hookImages{}
	hub.SetImageImporter(imgs)
	hub.SetHomePage("", "Energy", 0)
	root := Node{"type": "stack", "children": []interface{}{
		Node{"type": "metric", "id": "now", "label": "Now", "value": "1"},
		Node{"type": "image", "id": "pic", "media": "m-old"},
	}}
	hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "water", Title: "Water", Root: root, Fields: []Field{{ID: "now"}, {ID: "pic"}}}})
	imgs.onImport = func() {
		if _, err := hub.PlaceHome(Placement{ID: "water", Page: "energy", Order: intPtr(7), Span: 2}); err != nil {
			t.Error(err)
		}
	}
	if _, _, err := hub.PatchHomeData(context.Background(), "water", map[string]interface{}{
		"now": map[string]interface{}{"value": "5"},
		"pic": map[string]interface{}{"path": "new.png"},
	}); err != nil {
		t.Fatal(err)
	}
	w, _ := hub.HomeWidget("water")
	if w.Page != "energy" || w.Order != 7 || w.Span != 2 || w.Title != "Water" {
		t.Fatalf("the move was undone: %+v", w)
	}
	if findNode(w.Root, "now")["value"] != "5" || findNode(w.Root, "pic")["media"] != "m-new" {
		t.Fatalf("data not merged: %v", w.Root)
	}
}

type promptLog struct{ fields map[string]string }

func (p *promptLog) SetRefresh(w *Widget, _ string) error {
	if p.fields == nil {
		p.fields = map[string]string{}
	}
	p.fields[w.ID] = FieldList(w.Fields)
	return nil
}
func (p *promptLog) ClearRefresh(string) error { return nil }

// A node patch that drops a field's node drops the field and sets the
// refresh job again, so its prompt no longer names the field.
func TestNodePatchDropsStaleFields(t *testing.T) {
	hub := NewHub(NewStore(DefaultLimits(), 0))
	jobs := &promptLog{}
	hub.SetRefreshScheduler(jobs)
	w := &Widget{ID: "water", Root: Node{"type": "stack", "children": []interface{}{
		Node{"type": "panel", "id": "box", "children": []interface{}{Node{"type": "metric", "id": "now", "label": "Now", "value": "1"}}},
		Node{"type": "spark", "id": "trend", "values": []interface{}{float64(1)}},
	}}, Fields: []Field{{ID: "now"}, {ID: "trend"}}, Refresh: &Refresh{Every: "1h", Instructions: "read"}}
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: w}); err != nil {
		t.Fatal(err)
	}
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetPatch, WidgetID: "water", NodeID: "box", Node: Node{"type": "divider"}}); err != nil {
		t.Fatal(err)
	}
	got, _ := hub.HomeWidget("water")
	if FieldList(got.Fields) != "trend (spark)" || jobs.fields["water"] != "trend (spark)" {
		t.Fatalf("fields = %s, job prompt fields = %s", FieldList(got.Fields), jobs.fields["water"])
	}
}

// Fields dropped at load reach the refresh job when the gateway reconciles
// its jobs after start.
func TestReconcileAfterLoadDropsFields(t *testing.T) {
	p := &memPersister{saved: []*Widget{{ID: "water", Root: waterTile(), Refresh: &Refresh{Every: "1h", Instructions: "read"},
		Fields: []Field{{ID: "now", Type: "metric"}, {ID: "gone", Type: "gauge"}}}}}
	hub := NewHub(NewStore(DefaultLimits(), 0))
	hub.SetHomePersister(p)
	jobs := &promptLog{}
	hub.SetRefreshScheduler(jobs)
	if err := hub.ReconcileRefresh(); err != nil {
		t.Fatal(err)
	}
	if jobs.fields["water"] != "now (metric)" {
		t.Fatalf("job fields = %q", jobs.fields["water"])
	}
}

func TestViewSizeLimit(t *testing.T) {
	kids := []interface{}{}
	for i := 0; i < 600; i++ {
		kids = append(kids, Node{"type": "text", "value": strings.Repeat("y", 1900)})
	}
	lim := DefaultLimits()
	lim.MaxNodes, lim.MaxEncodedSize = 1000, 4<<20
	big := NewHub(NewStore(lim, 0))
	big.SetViewPersister(&memViews{})
	drawCanvas(t, big, "s1", Node{"type": "stack", "children": kids})
	if _, _, err := big.SaveCanvasView("s1", ViewInput{Name: "huge"}); err == nil || !strings.Contains(err.Error(), "limit is 1048576 (1 MiB)") {
		t.Fatalf("err = %v", err)
	}
}
