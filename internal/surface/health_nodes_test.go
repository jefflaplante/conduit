package surface

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

// Every figure here is invented.

const healthScene = `{"type":"stack","children":[
  {"type":"rings","id":"day","size":"m","span":6,"rings":[
    {"label":"Move","value":460,"goal":500,"unit":"kcal","tone":"crit"},
    {"label":"Exercise","value":30,"goal":30,"unit":"min","tone":"ok"},
    {"label":"Stand","value":11,"goal":12,"unit":"h","tone":"info"}]},
  {"type":"spans","id":"night","from":"2026-01-05T22:30:00-08:00","to":"2026-01-06T06:30:00-08:00",
   "lanes":[{"id":"awake","label":"Awake","tone":"warn"},{"id":"rem","label":"REM"},{"id":"core","label":"Core"},{"id":"deep","label":"Deep","tone":"accent"}],
   "spans":[
     {"lane":"awake","from":"2026-01-05T22:30:00-08:00","to":"2026-01-05T22:45:00-08:00"},
     {"lane":"core","from":"2026-01-05T22:45:00-08:00","to":"2026-01-06T02:45:00-08:00"},
     {"lane":"deep","from":"2026-01-06T02:45:00-08:00","to":"2026-01-06T03:45:00-08:00"},
     {"lane":"rem","from":"2026-01-06T03:45:00-08:00","to":"2026-01-06T05:57:00-08:00"},
     {"lane":"core","from":"2026-01-06T05:57:00-08:00","to":"2026-01-06T07:00:00-08:00"}],
   "ticks":["10:30 PM","2:30 AM","6:30 AM"]},
  {"type":"chart","id":"hr","kind":"range","title":"Heart rate","x_labels":["Mon","Tue","Wed"],
   "series":[{"name":"bpm","low":[48,50,47],"values":[61,64,60],"high":[122,141,118],"tone":"crit"}],
   "reference":{"value":52,"label":"Resting"}},
  {"type":"chart","id":"steps","kind":"bar","series":[{"values":[8200,9100,7600]}],"reference":{"value":8000}}
]}`

func decodeNode(t *testing.T, s string) Node {
	t.Helper()
	var n Node
	if err := json.Unmarshal([]byte(s), &n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestHealthNodesValidate(t *testing.T) {
	if _, err := Validate(decodeNode(t, healthScene), DefaultLimits()); err != nil {
		t.Fatalf("the health scene was refused: %v", err)
	}
	doc := SchemaDoc()
	for _, want := range []string{"- rings", "- spans", "range", "reference={label=string, value*=number}"} {
		if !strings.Contains(doc, want) {
			t.Errorf("the schema doc does not mention %q", want)
		}
	}
}

func TestHealthNodesRejections(t *testing.T) {
	ring := `{"label":"Move","value":1,"goal":2}`
	lanes := `"lanes":[{"id":"a","label":"A"}],"from":"2026-01-05T22:00:00Z","to":"2026-01-06T06:00:00Z"`
	cases := map[string]string{
		"no rings":                `{"type":"rings","rings":[]}`,
		"four rings":              `{"type":"rings","rings":[` + ring + `,` + ring + `,` + ring + `,` + ring + `]}`,
		"ring without a goal":     `{"type":"rings","rings":[{"label":"Move","value":1}]}`,
		"negative value":          `{"type":"rings","rings":[{"label":"Move","value":-1,"goal":2}]}`,
		"unknown ring field":      `{"type":"rings","rings":[{"label":"Move","value":1,"goal":2,"color":"red"}]}`,
		"unknown size":            `{"type":"rings","size":"xl","rings":[` + ring + `]}`,
		"no lanes":                `{"type":"spans","lanes":[],"from":"2026-01-05T22:00:00Z","to":"2026-01-06T06:00:00Z","spans":[]}`,
		"seven lanes":             `{"type":"spans","lanes":[{"id":"a","label":"A"},{"id":"b","label":"B"},{"id":"c","label":"C"},{"id":"d","label":"D"},{"id":"e","label":"E"},{"id":"f","label":"F"},{"id":"g","label":"G"}],"from":"2026-01-05T22:00:00Z","to":"2026-01-06T06:00:00Z","spans":[]}`,
		"two lanes, one id":       `{"type":"spans","lanes":[{"id":"a","label":"A"},{"id":"a","label":"B"}],"from":"2026-01-05T22:00:00Z","to":"2026-01-06T06:00:00Z","spans":[]}`,
		"a time with no zone":     `{"type":"spans","lanes":[{"id":"a","label":"A"}],"from":"2026-01-05T22:00:00","to":"2026-01-06T06:00:00Z","spans":[]}`,
		"axis backwards":          `{"type":"spans","lanes":[{"id":"a","label":"A"}],"from":"2026-01-06T06:00:00Z","to":"2026-01-05T22:00:00Z","spans":[]}`,
		"span on no lane":         `{"type":"spans",` + lanes + `,"spans":[{"lane":"b","from":"2026-01-05T23:00:00Z","to":"2026-01-06T00:00:00Z"}]}`,
		"span backwards":          `{"type":"spans",` + lanes + `,"spans":[{"lane":"a","from":"2026-01-06T00:00:00Z","to":"2026-01-05T23:00:00Z"}]}`,
		"nine ticks":              `{"type":"spans",` + lanes + `,"spans":[],"ticks":["1","2","3","4","5","6","7","8","9"]}`,
		"spans cannot be tapped":  `{"type":"spans",` + lanes + `,"spans":[{"lane":"a","from":"2026-01-05T23:00:00Z","to":"2026-01-06T00:00:00Z","href":"https://example.com"}]}`,
		"range without high":      `{"type":"chart","kind":"range","series":[{"low":[1,2]}]}`,
		"range lengths differ":    `{"type":"chart","kind":"range","series":[{"low":[1,2],"high":[3]}]}`,
		"range middle differs":    `{"type":"chart","kind":"range","series":[{"low":[1,2],"high":[3,4],"values":[2]}]}`,
		"high below low":          `{"type":"chart","kind":"range","series":[{"low":[5],"high":[3]}]}`,
		"line with low":           `{"type":"chart","kind":"line","series":[{"values":[1],"low":[1],"high":[2]}]}`,
		"line without values":     `{"type":"chart","series":[{"name":"a"}]}`,
		"reference without value": `{"type":"chart","series":[{"values":[1]}],"reference":{"label":"Goal"}}`,
		"reference as a list":     `{"type":"chart","series":[{"values":[1]}],"reference":[{"value":1}]}`,
		"reference extra field":   `{"type":"chart","series":[{"values":[1]}],"reference":{"value":1,"tone":"ok"}}`,
	}
	for name, scene := range cases {
		if _, err := Validate(decodeNode(t, scene), DefaultLimits()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// 200 spans are taken, 201 are not.
	many := func(n int) Node {
		spans := make([]interface{}, n)
		for i := range spans {
			spans[i] = map[string]interface{}{"lane": "a", "from": "2026-01-05T23:00:00Z", "to": "2026-01-05T23:01:00Z"}
		}
		return Node{"type": "spans", "lanes": []interface{}{map[string]interface{}{"id": "a", "label": "A"}},
			"from": "2026-01-05T22:00:00Z", "to": "2026-01-06T06:00:00Z", "spans": spans}
	}
	if _, err := Validate(many(200), DefaultLimits()); err != nil {
		t.Errorf("200 spans refused: %v", err)
	}
	if _, err := Validate(many(201), DefaultLimits()); err == nil {
		t.Error("201 spans accepted")
	}
}

func TestLegacyHealthOp(t *testing.T) {
	root := decodeNode(t, healthScene)
	before, _ := json.Marshal(root)
	op := &Op{Op: OpWidgetPut, Widget: &Widget{ID: "today", Root: root}}
	out := LegacyHealthOp(op)
	if out == op || out.Widget == op.Widget {
		t.Fatal("the op was not copied")
	}
	if after, _ := json.Marshal(root); string(after) != string(before) {
		t.Fatal("the stored scene was changed")
	}
	legacy := out.Widget.Root
	// What an older client is sent is a scene it accepts.
	if _, err := Validate(legacy, DefaultLimits()); err != nil {
		t.Fatalf("the legacy form does not validate: %v", err)
	}
	if needsHealthLegacy(legacy, 0) {
		t.Fatal("the legacy form still has health nodes")
	}
	kids := asObjects(legacy["children"])

	// Rings: three ring gauges side by side, keeping the node's id and span.
	rings := kids[0]
	if rings["type"] != "grid" || rings["id"] != "day" || rings["span"] != 6.0 || rings["columns"] != 3.0 {
		t.Fatalf("rings became %v", rings)
	}
	gauges := asObjects(rings["children"])
	want := Node{"type": "gauge", "style": "ring", "label": "Move", "value": 460.0, "min": 0.0, "max": 500.0, "unit": "kcal", "tone": "crit"}
	if len(gauges) != 3 || !reflect.DeepEqual(Node(gauges[0]), want) {
		t.Fatalf("first gauge is %v", gauges[0])
	}

	// Spans: the time on each lane, cut to the axis (the last core span
	// runs 30 minutes past it), lanes in their order.
	night := kids[1]
	if night["type"] != "kv" || night["id"] != "night" {
		t.Fatalf("spans became %v", night)
	}
	got := []string{}
	for _, p := range asObjects(night["pairs"]) {
		got = append(got, p["k"].(string)+"="+p["v"].(string))
	}
	if s := strings.Join(got, ","); s != "Awake=15 min,REM=2 h 12 min,Core=4 h 33 min,Deep=1 h" {
		t.Fatalf("lane totals are %q", s)
	}
	if asObjects(night["pairs"])[0]["tone"] != "warn" {
		t.Fatal("a lane's tone was lost")
	}

	// A range chart: low, middle and high as lines, and no reference.
	hr := kids[2]
	if hr["kind"] != "line" || hr["reference"] != nil || hr["title"] != "Heart rate" {
		t.Fatalf("the range chart became %v", hr)
	}
	names := []string{}
	for _, s := range asObjects(hr["series"]) {
		names = append(names, s["name"].(string))
	}
	if s := strings.Join(names, ","); s != "bpm low,bpm,bpm high" {
		t.Fatalf("series are %q", s)
	}
	if mid := asObjects(hr["series"])[1]; mid["tone"] != "crit" || len(mid["values"].([]interface{})) != 3 {
		t.Fatalf("the middle line is %v", mid)
	}
	// Any other chart only loses its reference line.
	if steps := kids[3]; steps["kind"] != "bar" || steps["reference"] != nil || len(asObjects(steps["series"])) != 1 {
		t.Fatalf("the bar chart became %v", steps)
	}
}

func TestLegacyHealthOpEveryCarrier(t *testing.T) {
	rings := func() Node {
		return Node{"type": "rings", "rings": []interface{}{map[string]interface{}{"label": "Move", "value": 0.0, "goal": 0.0}}}
	}
	plain := Node{"type": "text", "text": "hello"}
	// Nothing to change: the same op comes back.
	for _, op := range []*Op{
		nil,
		{Op: OpSnapshot},
		{Op: OpWidgetPut, Widget: &Widget{ID: "a", Root: plain}},
		{Op: OpSnapshot, Canvas: &Canvas{Root: plain}, Widgets: []*Widget{{ID: "a", Root: plain}}},
	} {
		if LegacyHealthOp(op) != op {
			t.Errorf("an op with no health nodes was copied: %+v", op)
		}
	}
	// A snapshot: canvas and widgets. An untouched widget is shared.
	other := &Widget{ID: "b", Root: plain}
	snap := &Op{Op: OpSnapshot, Canvas: &Canvas{Title: "T", Root: Node{"type": "panel", "children": []interface{}{rings()}}},
		Widgets: []*Widget{{ID: "a", Root: rings()}, other}}
	out := LegacyHealthOp(snap)
	if out.Canvas.Title != "T" || asObjects(out.Canvas.Root["children"])[0]["type"] != "grid" {
		t.Fatalf("canvas became %+v", out.Canvas)
	}
	if out.Widgets[0].Root["type"] != "grid" || out.Widgets[1] != other {
		t.Fatalf("widgets became %+v", out.Widgets)
	}
	// An empty ring still makes a gauge the validator takes.
	if _, err := Validate(out.Widgets[0].Root, DefaultLimits()); err != nil {
		t.Fatalf("an empty ring's gauge: %v", err)
	}
	// A patch's replacement node.
	patch := LegacyHealthOp(&Op{Op: OpCanvasPatch, NodeID: "x", Node: rings()})
	if patch.Node["type"] != "grid" {
		t.Fatalf("patch node became %v", patch.Node)
	}
}
