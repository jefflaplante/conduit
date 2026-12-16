package surface

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestLegacyRichOp(t *testing.T) {
	root := decodeNode(t, richScene)
	before, _ := json.Marshal(root)
	op := &Op{Op: OpWidgetPut, PluginDraw: "acme", Widget: &Widget{ID: "plugin.acme.now", Title: "Now", Detail: "2 rooms", Column: 2, Root: root}}
	out := LegacyRichOp(op)
	if out == op || out.Widget == op.Widget {
		t.Fatal("a scene with the rich additions went out as stored")
	}
	if after, _ := json.Marshal(root); string(after) != string(before) || op.Widget.Detail != "2 rooms" {
		t.Fatal("the stored tile was changed")
	}
	if out.Widget.Detail != "" || out.Widget.Column != 0 {
		t.Errorf("detail = %q, column = %d", out.Widget.Detail, out.Widget.Column)
	}
	if _, err := Validate(out.Widget.Root, DefaultLimits()); err != nil {
		t.Fatalf("the legacy form does not validate: %v", err)
	}
	if err := checkListPlugins(out.Widget.Root, "acme"); err != nil {
		t.Fatalf("the legacy form is not a plugin tile's: %v", err)
	}
	raw, _ := json.Marshal(out.Widget.Root)
	got := string(raw)
	for _, gone := range []string{"chip", "speaker", "center", "dots", "highlight", `"axis":false`, "legend", `"image"`, `"lead"`, `"value_detail"`, `"type":"action"`} {
		if strings.Contains(got, gone) {
			t.Errorf("the legacy form still has %s", gone)
		}
	}
	kids := asObjects(out.Widget.Root["children"])
	// The speaker is left out; the chip is a label; the weather icon stays.
	row, _ := json.Marshal(kids[0])
	if want := `{"axis":"h","children":[{"style":"label","tone":"accent","type":"text","value":"KITCHEN"},{"name":"rain","type":"icon"}],"type":"stack"}`; string(row) != want {
		t.Errorf("icon row = %s", row)
	}
	// A bar keeps its tone: older clients ignore it.
	if kids[1]["tone"] != "warn" {
		t.Errorf("progress = %v", kids[1])
	}
	// A ring without a label is labelled with its centre text.
	if kids[2]["label"] != "860 kcal left" || kids[3]["label"] != "Protein" {
		t.Errorf("gauges = %v, %v", kids[2], kids[3])
	}
	chart, _ := json.Marshal(kids[4])
	if want := `{"kind":"bar","series":[{"name":"kcal","values":[1800,2100,1950]},{"name":"weight","tone":"accent","values":[81.2,81,80.9]}],"type":"chart"}`; string(chart) != want {
		t.Errorf("chart = %s", chart)
	}
	if kids[5]["kind"] != "line" {
		t.Errorf("dots chart = %v", kids[5])
	}
	// Two buttons side by side: one list, a row each, opened by action id.
	buttons, _ := json.Marshal(kids[6])
	want := `{"axis":"h","children":[{"id":"sheets.move","items":[` +
		`{"id":"move","sheet":{"args":{"mode":"move"},"view":"rooms_sheet"},"title":"Move music…","tone":"accent"},` +
		`{"id":"group","sheet":{"args":{"mode":"group"},"view":"rooms_sheet"},"title":"Group…"}],"type":"list"}],"type":"stack"}`
	if string(buttons) != want {
		t.Errorf("buttons =\n%s\nwant\n%s", buttons, want)
	}
	if s, ok := ListItemSheet(out.Widget.Root, "sheets.move", "group"); !ok || s.View != "rooms_sheet" {
		t.Errorf("the legacy row opens %+v, %v", s, ok)
	}
	// Rows: the value is the meta, or joins the subtitle; the lead takes
	// the meta when it is free.
	rows, _ := json.Marshal(kids[7]["items"])
	want = `[{"id":"a","meta":"420 kcal · 18 g P","subtitle":"7:30","title":"Oatmeal"},` +
		`{"id":"b","meta":"12:10","subtitle":"12:10 · Lunch · 310 kcal","title":"Soup"},` +
		`{"id":"c","meta":"15:00","title":"Tea"}]`
	if string(rows) != want {
		t.Errorf("rows =\n%s\nwant\n%s", rows, want)
	}

	// A button alone keeps its place in the layout.
	one := LegacyRichOp(&Op{Op: OpCanvasSet, Canvas: &Canvas{Root: decodeNode(t,
		`{"type":"action","action_id":"open","label":"Open","span":2,"sheet":{"view":"more"}}`)}})
	if r := one.Canvas.Root; r["type"] != "list" || r["span"] != float64(2) || r["id"] != "sheets.open" {
		t.Errorf("a root button = %v", r)
	}
	// A scene that is one icon no older client has: an empty node.
	if r := LegacyRichOp(&Op{Op: OpWidgetPatch, Node: decodeNode(t, `{"type":"icon","name":"speaker","id":"i"}`)}).Node; r["type"] != "spacer" || r["id"] != "i" {
		t.Errorf("a root icon = %v", r)
	}
	// Snapshots: every widget, and only those that need it are copied.
	plain := &Widget{ID: "w", Root: decodeNode(t, `{"type":"stack","children":[
	  {"type":"icon","name":"rain"},{"type":"text","value":"x","style":"label"},{"type":"gauge","value":1},
	  {"type":"chart","kind":"bar","series":[{"values":[1]}]},
	  {"type":"list","items":[{"id":"a","title":"A","meta":"1"}]}]}`)}
	snap := LegacyRichOp(&Op{Op: OpSnapshot, Widgets: []*Widget{plain, op.Widget}})
	if snap.Widgets[0] != plain || snap.Widgets[1] == op.Widget || snap.Widgets[1].Detail != "" {
		t.Error("the snapshot's widgets were not rewritten one by one")
	}
	// Nothing to change: the op itself, not a copy.
	same := &Op{Op: OpWidgetPut, Widget: plain}
	if LegacyRichOp(same) != same {
		t.Error("a scene without the additions was copied")
	}
}
