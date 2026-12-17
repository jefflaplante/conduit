package surface

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

const richScene = `{"type":"stack","children":[
  {"type":"stack","axis":"h","children":[
    {"type":"icon","name":"speaker","size":"s","tone":"accent"},
    {"type":"text","value":"KITCHEN","style":"chip","tone":"accent"},
    {"type":"icon","name":"rain"}]},
  {"type":"progress","value":0.4,"tone":"warn"},
  {"type":"gauge","style":"ring","value":1140,"max":2000,"center":{"value":"860","label":"kcal left"}},
  {"type":"gauge","style":"ring","label":"Protein","value":80,"max":140,"center":{"value":"60 g"}},
  {"type":"chart","kind":"bar","highlight":2,"axis":false,"legend":false,"series":[
    {"name":"kcal","values":[1800,2100,1950]},
    {"name":"weight","kind":"dots","values":[81.2,81.0,80.9],"tone":"accent"}]},
  {"type":"chart","kind":"dots","series":[{"values":[1,2,3]}]},
  {"type":"stack","axis":"h","children":[
    {"type":"action","action_id":"move","label":"Move music…","icon":"move","tone":"accent","sheet":{"view":"rooms_sheet","args":{"mode":"move"}}},
    {"type":"action","action_id":"group","label":"Group…","sheet":{"view":"rooms_sheet","args":{"mode":"group"}},"grow":1}]},
  {"type":"list","id":"meals","items":[
    {"id":"a","title":"Oatmeal","lead":"7:30","value":"420 kcal","value_detail":"18 g P",
     "image":{"url":"https://covers.example.com/a.jpg","alt":"Oatmeal"}},
    {"id":"b","title":"Soup","subtitle":"Lunch","meta":"12:10","lead":"12:10","value":"310 kcal"},
    {"id":"c","title":"Tea","lead":"15:00"}]}
]}`

func TestRichNodesValidate(t *testing.T) {
	if _, err := Validate(decodeNode(t, richScene), DefaultLimits()); err != nil {
		t.Fatalf("the rich scene does not validate: %v", err)
	}
	bad := map[string]string{
		`{"type":"list","items":[{"id":"a","title":"A","lead":"a time far too long to be one"}]}`:                      "lead",
		`{"type":"list","items":[{"id":"a","title":"A","value_detail":"18 g P"}]}`:                                     "value_detail",
		`{"type":"list","items":[{"id":"a","title":"A","image":{"url":"https://x.example.com/a.jpg","fit":"cover"}}]}`: "image.fit",
		`{"type":"action","action_id":"a","label":"A","sheet":{"view":"s"},"plugin":{"tool":"t"}}`:                     "plugin",
		`{"type":"action","action_id":"a","label":"A","sheet":{"view":"s","args":{"x":"{{item.id}}"}}}`:                "sheet.args.x",
		`{"type":"action","action_id":"a","label":"A","sheet":{"view":"Not A View"}}`:                                  "sheet.view",
		`{"type":"gauge","value":1,"center":{"label":"left"}}`:                                                         "center.value",
		`{"type":"chart","highlight":3,"series":[{"values":[1,2,3]}]}`:                                                 "highlight",
		`{"type":"chart","highlight":1.5,"series":[{"values":[1,2,3]}]}`:                                               "highlight",
		`{"type":"chart","kind":"range","series":[{"kind":"dots","low":[1],"high":[2]}]}`:                              "series[0].kind",
		`{"type":"chart","series":[{"kind":"range","values":[1]}]}`:                                                    "series[0].kind",
		`{"type":"icon","name":"spaceship"}`:                                                                           "name",
		`{"type":"text","value":"x","style":"pill"}`:                                                                   "style",
	}
	for scene, where := range bad {
		_, err := Validate(decodeNode(t, scene), DefaultLimits())
		if err == nil || !strings.Contains(err.Error(), where) {
			t.Errorf("%s: err = %v, want one naming %s", scene, err, where)
		}
	}
}

// A button that opens a sheet is a plugin tile's, like a row that does.
func TestActionSheetOnlyInPluginTiles(t *testing.T) {
	root := decodeNode(t, `{"type":"action","action_id":"move","label":"Move","sheet":{"view":"rooms_sheet"}}`)
	if err := checkListPlugins(root, ""); err == nil || !strings.Contains(err.Error(), "sheet") {
		t.Errorf("outside a plugin's tile: %v", err)
	}
	if err := checkListPlugins(root, "acme"); err != nil {
		t.Errorf("in a plugin's tile: %v", err)
	}
	views := ListSheetViews(decodeNode(t, richScene))
	if len(views) != 2 || views[0].Tool != "rooms_sheet" || !strings.HasSuffix(views[0].Path, ".sheet") {
		t.Errorf("sheet views = %+v", views)
	}
}

func TestActionSheet(t *testing.T) {
	root := decodeNode(t, richScene)
	s, ok := ActionSheet(root, "group")
	if !ok || s.View != "rooms_sheet" || s.Args["mode"] != "group" {
		t.Errorf("group = %+v, %v", s, ok)
	}
	if _, ok := ActionSheet(root, "nope"); ok {
		t.Error("an unknown button opened a sheet")
	}
	// Two buttons with one id that open different sheets open none.
	mixed := decodeNode(t, `{"type":"stack","children":[
	  {"type":"action","action_id":"a","label":"A","sheet":{"view":"one"}},
	  {"type":"action","action_id":"a","label":"A","sheet":{"view":"two"}}]}`)
	if _, ok := ActionSheet(mixed, "a"); ok {
		t.Error("buttons that disagree opened a sheet")
	}
	// As a client without the capability names it: the row of the list
	// the button became.
	if s, ok := LegacySheetRow(root, "sheets.move", "group"); !ok || s.Args["mode"] != "group" {
		t.Errorf("legacy row = %+v, %v", s, ok)
	}
	if _, ok := LegacySheetRow(root, "meals", "group"); ok {
		t.Error("a row of another list opened a button's sheet")
	}
}

func TestWidgetDetail(t *testing.T) {
	if got := CleanWidgetDetail("  2 rooms \n playing  "); got != "2 rooms playing" {
		t.Errorf("clean = %q", got)
	}
	if got := CleanWidgetDetail(strings.Repeat("ä", 60)); len([]rune(got)) != MaxWidgetDetail {
		t.Errorf("long detail kept %d characters", len([]rune(got)))
	}
	if CleanWidgetColumn(3) != 3 || CleanWidgetColumn(0) != 0 || CleanWidgetColumn(-1) != 0 || CleanWidgetColumn(9) != 0 {
		t.Error("a column outside 1 to 4 was kept")
	}
	s := NewStore(DefaultLimits(), 8)
	root := func() Node { return decodeNode(t, `{"type":"text","value":"x"}`) }
	// Only the plugin drawer gives a tile a detail.
	if _, err := s.Apply("k", &Op{Op: OpWidgetPut, Widget: &Widget{ID: "mine", Detail: "sneaky", Column: 2, Root: root()}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Apply("k", &Op{Op: OpWidgetPut, PluginDraw: "acme", Widget: &Widget{ID: "plugin.acme.now", Detail: " 2  rooms ", Column: 3, Root: root()}}); err != nil {
		t.Fatal(err)
	}
	// A put that is not the drawer's keeps it.
	if _, err := s.Apply("k", &Op{Op: OpWidgetPut, Restated: true, Widget: &Widget{ID: "plugin.acme.now", Root: root()}}); err != nil {
		t.Fatal(err)
	}
	for _, w := range s.Snapshot("k").Widgets {
		want := map[string]string{"mine": "", "plugin.acme.now": "2 rooms"}[w.ID]
		if w.Detail != want || (w.Column == 3) != (want != "") {
			t.Errorf("%s detail = %q, column %d, want %q", w.ID, w.Detail, w.Column, want)
		}
	}
}

func TestListItemImages(t *testing.T) {
	// A plugin's: by url only; one that cannot be shown leaves the row.
	imgs := &urlImages{}
	root := decodeNode(t, `{"type":"list","items":[
	  {"id":"a","title":"A","image":{"url":"https://covers.example.com/a.jpg","alt":"A","media":"0123456789abcdef0123456789abcdef"}},
	  {"id":"b","title":"B","image":{"url":"https://covers.example.com/missing.jpg"}},
	  {"id":"c","title":"C","image":{"path":"notes/private.png"}}]}`)
	out, errs := ResolvePluginImages(context.Background(), imgs, root)
	if len(errs) != 2 || len(imgs.paths) != 0 {
		t.Fatalf("left out %v, paths %v", errs, imgs.paths)
	}
	if _, err := Validate(out, DefaultLimits()); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(out)
	want := `{"items":[{"id":"a","image":{"alt":"A","h":300,"media":"fedcba9876543210fedcba9876543210","media_type":"image/jpeg","url":"https://covers.example.com/a.jpg","w":300},"title":"A"},` +
		`{"id":"b","title":"B"},{"id":"c","title":"C"}],"type":"list"}`
	if string(raw) != want {
		t.Errorf("resolved =\n%s\nwant\n%s", raw, want)
	}
	if ids := MediaIDs(out); len(ids) != 1 || ids[0] != "fedcba9876543210fedcba9876543210" {
		t.Errorf("media ids = %v", ids)
	}

	// The agent's: path or url, like an image node; a failure is an error.
	h := NewHub(NewStore(DefaultLimits(), 8))
	own := &urlImages{}
	h.SetImageImporter(own)
	scene := decodeNode(t, `{"type":"stack","children":[{"type":"list","items":[
	  {"id":"a","title":"A","image":{"path":"shots/a.png"}},
	  {"id":"b","title":"B","image":{"url":"https://covers.example.com/b.jpg"}}]}]}`)
	n, err := h.ResolveImages(context.Background(), scene)
	if err != nil || n != 2 || len(own.paths) != 1 || len(own.urls) != 1 {
		t.Fatalf("resolved %d, %v (paths %v, urls %v)", n, err, own.paths, own.urls)
	}
	if ids := MediaIDs(scene); len(ids) != 2 {
		t.Errorf("media ids = %v", ids)
	}
	broken := decodeNode(t, `{"type":"list","items":[{"id":"a","title":"A","image":{"alt":"nothing"}}]}`)
	if _, err := h.ResolveImages(context.Background(), broken); err == nil || !strings.Contains(err.Error(), "list item image") {
		t.Errorf("an image with no source: %v", err)
	}
}

// One set of names wherever a scene takes an icon.
func TestIconNamesAreShared(t *testing.T) {
	want := []string{"flame", "fork", "drop", "cup", "pill", "scale", "target", "calendar",
		"dumbbell", "trophy", "timer", "chart-up", "bolt", "leaf"}
	if strings.Join(RichIcons, ",") != strings.Join(want, ",") {
		t.Fatalf("RichIcons = %v", RichIcons)
	}
	seen := map[string]bool{}
	for _, name := range ListItemIcons {
		if seen[name] {
			t.Errorf("%q is named twice", name)
		}
		seen[name] = true
	}
	for _, name := range IconNames {
		scene := `{"type":"stack","children":[
			{"type":"icon","name":"` + name + `","tone":"warn"},
			{"type":"metric","label":"Energy","value":"1,240","icon":"` + name + `","tone":"accent"},
			{"type":"kv","pairs":[{"k":"Protein","v":"92 g","icon":"` + name + `","tone":"ok"}]},
			{"type":"list","id":"l","items":[{"id":"a","title":"Lunch","icon":"` + name + `","tone":"info","value":"640"}]}]}`
		if _, err := Validate(decodeNode(t, scene), DefaultLimits()); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, bad := range []string{
		`{"type":"metric","label":"a","value":"1","icon":"anvil"}`,
		`{"type":"kv","pairs":[{"k":"a","v":"1","icon":"archive"}]}`,
		`{"type":"icon","name":"archive"}`,
	} {
		if _, err := Validate(decodeNode(t, bad), DefaultLimits()); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

// A client without surface.rich.v1 is sent no icon it cannot draw; the
// ones it always drew, and every tone, go out as they are.
func TestLegacyRichIcons(t *testing.T) {
	root := decodeNode(t, `{"type":"stack","children":[
		{"type":"metric","label":"Energy","value":"1,240","icon":"flame","tone":"accent"},
		{"type":"metric","label":"Rain","value":"4 mm","icon":"rain"},
		{"type":"kv","pairs":[{"k":"Protein","v":"92 g","icon":"dumbbell","tone":"ok"},{"k":"Wind","v":"12","icon":"wind"}]},
		{"type":"list","id":"l","items":[
			{"id":"a","title":"Lunch","icon":"fork","tone":"info"},
			{"id":"b","title":"Mail","icon":"envelope"},
			{"id":"c","title":"Pause","icon":"pause"}]}]}`)
	out := LegacyRichOp(&Op{Op: OpCanvasPatch, Node: root})
	if _, err := Validate(out.Node, DefaultLimits()); err != nil {
		t.Fatalf("the legacy form does not validate: %v", err)
	}
	raw, _ := json.Marshal(out.Node)
	want := `{"children":[` +
		`{"label":"Energy","tone":"accent","type":"metric","value":"1,240"},` +
		`{"icon":"rain","label":"Rain","type":"metric","value":"4 mm"},` +
		`{"pairs":[{"k":"Protein","tone":"ok","v":"92 g"},{"icon":"wind","k":"Wind","v":"12"}],"type":"kv"},` +
		`{"id":"l","items":[{"id":"a","title":"Lunch","tone":"info"},{"icon":"envelope","id":"b","title":"Mail"},{"id":"c","title":"Pause"}],"type":"list"}` +
		`],"type":"stack"}`
	if string(raw) != want {
		t.Errorf("legacy = %s", raw)
	}
	// Nothing to change: the op goes out as stored.
	plain := &Op{Op: OpCanvasPatch, Node: decodeNode(t, `{"type":"metric","label":"Rain","value":"4","icon":"rain","tone":"warn"}`)}
	if LegacyRichOp(plain) != plain {
		t.Error("a scene every client draws was rewritten")
	}
}

// A button drawn as a picture: validated, stored like an image node's
// picture, a plain button for a client without the rich nodes.
func TestActionImage(t *testing.T) {
	const scene = `{"type":"grid","columns":3,"children":[
	  {"type":"action","action_id":"pick-1","label":"Slow Harbor","plugin":{"tool":"play","args":{"uri":"spotify:album:1"}},
	   "image":{"url":"https://covers.example.com/a.jpg","alt":"Cover of Slow Harbor"}},
	  {"type":"action","action_id":"pick-2","label":"Night drive","plugin":{"tool":"play","args":{"uri":"spotify:playlist:2"}},
	   "image":{"url":"https://covers.example.com/missing.jpg"}},
	  {"type":"action","action_id":"more","label":"More…","sheet":{"view":"library"},
	   "image":{"url":"https://covers.example.com/b.jpg"}}]}`
	root := decodeNode(t, scene)
	if _, err := Validate(root, DefaultLimits()); err != nil {
		t.Fatalf("a button with a picture: %v", err)
	}
	if err := checkListPlugins(root, "acme"); err != nil {
		t.Fatalf("in a plugin's tile: %v", err)
	}
	bad := decodeNode(t, `{"type":"action","action_id":"a","label":"A","style":"round","icon":"play","image":{"url":"https://covers.example.com/a.jpg"}}`)
	if _, err := Validate(bad, DefaultLimits()); err == nil || !strings.Contains(err.Error(), "style") {
		t.Errorf("image with style: %v", err)
	}

	// A plugin's: the picture that cannot be had is left out, the button stays.
	out, errs := ResolvePluginImages(context.Background(), &urlImages{}, root)
	if len(errs) != 1 {
		t.Fatalf("left out: %v", errs)
	}
	kids := asObjects(out["children"])
	img, _ := kids[0]["image"].(map[string]interface{})
	if img["media"] != "fedcba9876543210fedcba9876543210" || img["media_type"] != "image/jpeg" {
		t.Errorf("stored picture = %v", img)
	}
	if _, has := kids[1]["image"]; has || kids[1]["label"] != "Night drive" {
		t.Errorf("a button whose picture is missing = %v", kids[1])
	}
	if ids := MediaIDs(out); len(ids) != 2 {
		t.Errorf("media ids = %v", ids)
	}

	// The legacy form: plain buttons, the sheet button a row of a list.
	op := &Op{Op: OpWidgetPut, PluginDraw: "acme", Widget: &Widget{ID: "plugin.acme.music", Title: "Your music", Root: out}}
	old := LegacyRichOp(op)
	if old == op {
		t.Fatal("a button with a picture went out as stored")
	}
	raw, _ := json.Marshal(old.Widget.Root)
	if strings.Contains(string(raw), `"image"`) || strings.Contains(string(raw), `"media"`) {
		t.Errorf("the legacy form still has the picture: %s", raw)
	}
	if _, err := Validate(old.Widget.Root, DefaultLimits()); err != nil {
		t.Fatalf("the legacy form does not validate: %v", err)
	}
	first := asObjects(old.Widget.Root["children"])[0]
	if first["type"] != "action" || first["label"] != "Slow Harbor" || first["plugin"] == nil {
		t.Errorf("legacy button = %v", first)
	}
	if kept, _ := kids[0]["image"].(map[string]interface{}); kept == nil {
		t.Error("the stored tile lost its picture")
	}
}
