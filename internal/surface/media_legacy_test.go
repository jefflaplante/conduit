package surface

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestLegacyMediaOp(t *testing.T) {
	root := decodeNode(t, mediaScene)
	before, _ := json.Marshal(root)
	op := &Op{Op: OpWidgetPut, Widget: &Widget{ID: "plugin.acme.now", Title: "Now", Root: root}}
	out := LegacyMediaOp(op)
	if out == op || out.Widget == op.Widget {
		t.Fatal("a scene with media nodes went out as stored")
	}
	if after, _ := json.Marshal(root); string(after) != string(before) {
		t.Fatal("the stored scene was changed")
	}
	// What an older client is sent is a scene it has always known, and in
	// a plugin's tile still.
	if _, err := Validate(out.Widget.Root, DefaultLimits()); err != nil {
		t.Fatalf("the legacy form does not validate: %v", err)
	}
	raw, _ := json.Marshal(out.Widget.Root)
	got := string(raw)
	for _, gone := range []string{`"slider"`, "playhead", `"icon"`, "round", `"on"`, "input.value"} {
		if strings.Contains(got, gone) {
			t.Errorf("the legacy form still has %s: %s", gone, got)
		}
	}
	kids := asObjects(out.Widget.Root["children"])
	// The bar stands still, at the value the plugin gave.
	if bar := kids[1]; bar["type"] != "progress" || bar["value"] != 0.46 || bar["id"] != "bar" {
		t.Errorf("progress = %v", bar)
	}
	// Round buttons are plain ones, with their label and their call.
	pause := asObjects(kids[2]["children"])[1]
	want := `{"action_id":"pause","label":"Pause","plugin":{"args":{"action":"pause"},"tool":"transport"},"type":"action"}`
	if b, _ := json.Marshal(pause); string(b) != want {
		t.Errorf("pause = %s", b)
	}
	// The slider: minus, the label with the value, plus; a twentieth of
	// the range each way. It keeps its id, tone and place.
	row, _ := json.Marshal(kids[3])
	want = `{"align":"center","axis":"h","children":[` +
		`{"action_id":"vol-kitchen.minus","label":"−","plugin":{"args":{"fade":false,"level":29,"room":"Kitchen"},"tool":"volume"},"type":"action"},` +
		`{"grow":1,"type":"text","value":"Kitchen volume 34"},` +
		`{"action_id":"vol-kitchen.plus","label":"+","plugin":{"args":{"fade":false,"level":39,"room":"Kitchen"},"tool":"volume"},"type":"action"}],` +
		`"gap":8,"id":"vol-kitchen","span":2,"tone":"accent","type":"stack"}`
	if string(row) != want {
		t.Errorf("slider row = %s", row)
	}

	// Nothing to change: the op itself, not a copy.
	plain := &Op{Op: OpWidgetPut, Widget: &Widget{ID: "w", Root: decodeNode(t, `{"type":"stack","children":[
		{"type":"progress","value":0.5},{"type":"action","action_id":"a","label":"A","style":"square","on":true}]}`)}}
	if LegacyMediaOp(plain) != plain {
		t.Error("a scene without media nodes was copied")
	}
	if LegacyMediaOp(nil) != nil {
		t.Error("nil op")
	}

	// Snapshots, canvases and patches are covered too.
	snap := &Op{Op: OpSnapshot, Canvas: &Canvas{Root: decodeNode(t, mediaScene)},
		Widgets: []*Widget{{ID: "a", Root: decodeNode(t, `{"type":"text","value":"x"}`)}, {ID: "b", Root: decodeNode(t, mediaScene)}}}
	ls := LegacyMediaOp(snap)
	if ls.Widgets[0] != snap.Widgets[0] || ls.Widgets[1] == snap.Widgets[1] || ls.Canvas == snap.Canvas {
		t.Error("snapshot: the wrong parts were rewritten")
	}
	patch := &Op{Op: OpWidgetPatch, WidgetID: "b", NodeID: "bar", Node: decodeNode(t,
		`{"type":"progress","id":"bar","value":0.5,"playhead":{"position_ms":1,"duration_ms":2,"playing":false,"as_of":"2026-01-06T03:10:00Z"}}`)}
	if lp := LegacyMediaOp(patch); lp == patch || lp.Node["playhead"] != nil {
		t.Error("patch: the playhead went out")
	}
}

// The legacy buttons stay inside the range, move at least one step, and
// are answered from the stored slider.
func TestSliderLegacySteps(t *testing.T) {
	slider := func(props string) Node {
		return decodeNode(t, `{"type":"stack","children":[{"type":"slider","id":"v",`+props+`,
			"plugin":{"tool":"volume","args":{"room":"Office","level":"{{input.value}}"}}}]}`)
	}
	cases := []struct {
		props       string
		minus, plus float64
	}{
		{`"value":34`, 29, 39},                             // 0..100 step 1: big is 5
		{`"value":2`, 0, 7},                                // clamped at the bottom
		{`"value":98`, 93, 100},                            // and at the top
		{`"value":4,"min":0,"max":10,"step":2`, 2, 6},      // a twentieth is under a step: one step
		{`"value":50,"min":0,"max":100,"step":10`, 40, 60}, // 5 rounds to 10
		{`"value":0.5,"min":0,"max":1,"step":0.05`, 0.45, 0.55},
	}
	for _, c := range cases {
		root := slider(c.props)
		for suffix, want := range map[string]float64{SliderMinusSuffix: c.minus, SliderPlusSuffix: c.plus} {
			call, ok := SliderStepCall(root, "v"+suffix)
			if !ok || call.Tool != "volume" || call.Args["level"] != want || call.Args["room"] != "Office" {
				t.Errorf("%s %s: call = %+v, %v; want level %v", c.props, suffix, call, ok, want)
			}
		}
		// The buttons the legacy form shows carry the same values.
		row := legacyMediaRoot(root)["children"].([]interface{})[0].(map[string]interface{})
		btns := asObjects(row["children"])
		if got := btns[0]["plugin"].(map[string]interface{})["args"].(map[string]interface{})["level"]; got != c.minus {
			t.Errorf("%s: legacy minus = %v, want %v", c.props, got, c.minus)
		}
	}
	root := slider(`"value":34`)
	for _, id := range []string{"v", "v.minus.plus", "w.minus", "v.reset", ".plus"} {
		if call, ok := SliderStepCall(root, id); ok {
			t.Errorf("SliderStepCall(%q) = %+v", id, call)
		}
	}
	// A slider with no label shows its value alone.
	row := legacyMediaRoot(root)["children"].([]interface{})[0].(map[string]interface{})
	if text := asObjects(row["children"])[1]["value"]; text != "34" {
		t.Errorf("unlabelled slider text = %v", text)
	}
}
