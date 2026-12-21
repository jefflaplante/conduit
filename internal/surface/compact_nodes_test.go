package surface

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// compactScene is a Rooms row, a line of links and a shelf of small
// covers, as spot draws them for a gateway with surface.compact.v1.
const compactScene = `{"type":"stack","children":[
 {"type":"stack","axis":"h","align":"center","children":[
  {"type":"action","action_id":"here-kitchen","label":"Kitchen: playing. Music you start plays here.","icon":"speaker","style":"round","size":"s","on":true,"fill":"solid","tone":"accent","plugin":{"tool":"target","args":{"room":"Kitchen"}}},
  {"type":"stack","grow":1,"children":[{"type":"text","value":"Kitchen","lines":1},{"type":"text","value":"A long caption","style":"caption","lines":1}]},
  {"type":"slider","id":"vol-kitchen","label":"Kitchen volume","value":30,"width":140,"plugin":{"tool":"volume","args":{"room":"Kitchen","level":"{{input.value}}"}}}]},
 {"type":"action","action_id":"here-den","label":"Den: playing elsewhere.","icon":"speaker","style":"round","size":"s","fill":"dim","plugin":{"tool":"target","args":{"room":"Den"}}},
 {"type":"action","action_id":"here-porch","label":"Porch: idle.","icon":"speaker","style":"round","size":"s","on":true,"plugin":{"tool":"target","args":{"room":"Porch"}}},
 {"type":"stack","axis":"h","wrap":true,"children":[
  {"type":"text","value":"Recent:","style":"caption"},
  {"type":"action","action_id":"again-a","label":"lane 8","style":"link","plugin":{"tool":"find","args":{"q":"lane 8"}}},
  {"type":"action","action_id":"more","label":"More…","style":"link","tone":"muted","sheet":{"view":"library","args":{}}}]},
 {"type":"grid","columns":6,"min_cell":40,"children":[
  {"type":"action","action_id":"pick-a","label":"Disappear · Album","size":"s","badge":"DRAFT","image":{"url":"https://example.com/a.jpg","alt":"Cover"},"plugin":{"tool":"play","args":{"uri":"x"}}}]},
 {"type":"list","id":"found","image_size":"s","items":[{"id":"a","title":"A"}]}]}`

func TestCompactSceneValidates(t *testing.T) {
	if _, err := Validate(decodeNode(t, compactScene), DefaultLimits()); err != nil {
		t.Fatal(err)
	}
}

func TestCompactRefusals(t *testing.T) {
	for _, tc := range []struct{ node, want string }{
		{`{"type":"action","action_id":"a","label":"A","size":"s"}`, "round button"},
		{`{"type":"action","action_id":"a","label":"A","style":"round","icon":"play","fill":"solid"}`, "small round"},
		{`{"type":"action","action_id":"a","label":"A","badge":"NEW"}`, "picture button"},
		{`{"type":"action","action_id":"a","label":"A","image":{"url":"https://e.com/a.jpg"},"badge":"MUCH TOO LONG A MARK"}`, "longer than"},
		{`{"type":"action","action_id":"a","label":"A","image":{"url":"https://e.com/a.jpg"},"style":"link"}`, "picture"},
		{`{"type":"stack","wrap":true,"children":[]}`, "row"},
		{`{"type":"text","value":"x","lines":9}`, "lines"},
		{`{"type":"list","id":"l","image_size":"l","items":[]}`, "image_size"},
	} {
		_, err := Validate(decodeNode(t, tc.node), DefaultLimits())
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.node, err, tc.want)
		}
	}
}

func TestLegacyCompactOp(t *testing.T) {
	root := decodeNode(t, compactScene)
	before, _ := json.Marshal(root)
	op := &Op{Op: OpWidgetPut, Widget: &Widget{ID: "plugin.spot.rooms", Root: root}}
	out := LegacyCompactOp(op)
	if out == op || out.Widget == op.Widget {
		t.Fatal("a scene with the compact additions went out as stored")
	}
	if after, _ := json.Marshal(root); string(after) != string(before) {
		t.Fatal("the stored tile was changed")
	}
	if _, err := Validate(out.Widget.Root, DefaultLimits()); err != nil {
		t.Fatalf("the legacy form does not validate: %v", err)
	}
	raw, _ := json.Marshal(out.Widget.Root)
	got := string(raw)
	for _, gone := range []string{`"link"`, `"size"`, `"fill"`, `"badge"`, `"wrap"`, `"lines"`, `"image_size"`, `"width"`} {
		if strings.Contains(got, gone) {
			t.Errorf("the legacy form still has %s", gone)
		}
	}
	kids := asObjects(out.Widget.Root["children"])
	kitchen := asObjects(kids[0]["children"])[0]
	if kitchen["on"] != true || kitchen["style"] != "round" {
		t.Errorf("solid small round = %v, want a filled round", kitchen)
	}
	if _, has := kids[1]["on"]; has {
		t.Errorf("dim small round = %v, want not filled", kids[1])
	}
	if _, has := kids[2]["on"]; has {
		t.Errorf("ringed small round = %v, want not filled", kids[2])
	}
	more := asObjects(kids[3]["children"])[2]
	if _, has := more["style"]; has || more["tone"] != "muted" || more["sheet"] == nil {
		t.Errorf("link = %v, want a plain button that opens the sheet", more)
	}
	// An op with nothing compact goes out as it is.
	plain := &Op{Op: OpWidgetPut, Widget: &Widget{ID: "w", Root: decodeNode(t, `{"type":"text","value":"hi"}`)}}
	if LegacyCompactOp(plain) != plain {
		t.Error("a plain op was copied")
	}
}

// A small cover whose picture cannot be fetched is a small round play
// button that keeps to its grid cell: the badge goes with the picture, the
// label stays as the hover help, and the tile still validates. A picture
// button of the usual size is left the plain button with its label.
func TestSmallCoverWithoutItsPicture(t *testing.T) {
	root := decodeNode(t, `{"type":"action","action_id":"pick","label":"Disappear","size":"s","badge":"DRAFT",
	  "image":{"url":"https://covers.example.com/missing.jpg","alt":"Cover"},"plugin":{"tool":"play","args":{}}}`)
	out, errs := ResolvePluginImages(context.Background(), &urlImages{}, root)
	if len(errs) != 1 {
		t.Fatalf("errs = %v", errs)
	}
	for _, k := range []string{"image", "badge"} {
		if _, has := out[k]; has {
			t.Errorf("%s kept: %v", k, out)
		}
	}
	for k, want := range map[string]string{"size": "s", "style": "round", "icon": "play", "label": "Disappear"} {
		if got, _ := out[k].(string); got != want {
			t.Errorf("%s = %q, want %q: %v", k, got, want, out)
		}
	}
	if _, err := Validate(out, DefaultLimits()); err != nil {
		t.Fatalf("the stand-in does not validate: %v", err)
	}
	// Older clients get what they draw: a round button, then a plain one.
	legacy := LegacyCompactOp(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "plugin.spot.music", Root: out}})
	if _, err := Validate(LegacyMediaOp(legacy).Widget.Root, DefaultLimits()); err != nil {
		t.Fatalf("the legacy stand-in does not validate: %v", err)
	}

	big := decodeNode(t, `{"type":"action","action_id":"pick","label":"Disappear",
	  "image":{"url":"https://covers.example.com/missing.jpg","alt":"Cover"},"plugin":{"tool":"play","args":{}}}`)
	out, _ = ResolvePluginImages(context.Background(), &urlImages{}, big)
	for _, k := range []string{"image", "style", "icon", "size"} {
		if _, has := out[k]; has {
			t.Errorf("a full-size picture button kept or gained %s: %v", k, out)
		}
	}
	if _, err := Validate(out, DefaultLimits()); err != nil {
		t.Fatalf("the plain button does not validate: %v", err)
	}
}
