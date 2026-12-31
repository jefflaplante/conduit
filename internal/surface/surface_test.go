package surface

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func mustNode(t *testing.T, raw string) Node {
	t.Helper()
	var n Node
	if err := json.Unmarshal([]byte(raw), &n); err != nil {
		t.Fatalf("bad test JSON: %v", err)
	}
	return n
}

const dashboard = `{
  "type": "stack", "axis": "v", "gap": 12, "children": [
    {"type": "text", "value": "Cluster alpha", "style": "title"},
    {"type": "grid", "columns": 3, "children": [
      {"type": "gauge", "id": "cpu", "label": "CPU", "value": 61, "max": 100, "unit": "%", "tone": "ok"},
      {"type": "metric", "id": "p99", "label": "p99", "value": "182", "unit": "ms", "trend": "up", "tone": "warn"},
      {"type": "spark", "label": "rps", "values": [1, 2, 3, 5, 8]}
    ]},
    {"type": "status_list", "items": [
      {"label": "api", "state": "ok"},
      {"label": "worker", "state": "crit", "detail": "CrashLoopBackOff"}
    ]},
    {"type": "action", "action_id": "restart-worker", "label": "Restart worker", "confirm": "Restart?"}
  ]
}`

func TestValidateAcceptsDashboard(t *testing.T) {
	st, err := Validate(mustNode(t, dashboard), DefaultLimits())
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if st.Nodes != 8 {
		t.Errorf("Nodes = %d, want 8", st.Nodes)
	}
	if st.Depth != 3 {
		t.Errorf("Depth = %d, want 3", st.Depth)
	}
	if len(st.Actions) != 1 || st.Actions[0] != "restart-worker" {
		t.Errorf("Actions = %v", st.Actions)
	}
}

func TestValidateRejections(t *testing.T) {
	cases := []struct {
		name, raw, want string
	}{
		{"unknown type", `{"type":"iframe"}`, "unknown node type"},
		{"missing type", `{"value":"x"}`, `missing string "type"`},
		{"unknown prop", `{"type":"text","value":"x","html":"<b>"}`, "unknown property"},
		{"missing required", `{"type":"gauge","label":"x"}`, "root.value: is required"},
		{"bad enum", `{"type":"text","value":"x","style":"huge"}`, "must be one of"},
		{"bad tone", `{"type":"text","value":"x","tone":"#ff0000"}`, "root.tone"},
		{"children on leaf", `{"type":"text","value":"x","children":[]}`, "cannot have children"},
		{"range", `{"type":"progress","value":1.5}`, "between 0 and 1"},
		{"dup id", `{"type":"stack","children":[{"type":"divider","id":"a"},{"type":"divider","id":"a"}]}`, "duplicate node id"},
		{"bad id", `{"type":"divider","id":"has space"}`, "root.id"},
		{"table shape", `{"type":"table","columns":["a","b"],"rows":[["1"]]}`, "expected 2"},
		{"item field", `{"type":"status_list","items":[{"label":"x","state":"ok","url":"y"}]}`, "unknown field"},
		{"item required", `{"type":"status_list","items":[{"label":"x"}]}`, "items[0].state: is required"},
		{"non-number series", `{"type":"spark","values":[1,"2"]}`, "values[1]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Validate(mustNode(t, tc.raw), DefaultLimits())
			if err == nil {
				t.Fatalf("expected error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err, tc.want)
			}
		})
	}
}

func TestValidateLimits(t *testing.T) {
	lim := DefaultLimits()
	lim.MaxDepth = 2
	deep := `{"type":"stack","children":[{"type":"stack","children":[{"type":"divider"}]}]}`
	if _, err := Validate(mustNode(t, deep), lim); err == nil || !strings.Contains(err.Error(), "deeper") {
		t.Fatalf("depth limit not enforced: %v", err)
	}

	lim = DefaultLimits()
	lim.MaxNodes = 2
	wide := `{"type":"stack","children":[{"type":"divider"},{"type":"divider"}]}`
	if _, err := Validate(mustNode(t, wide), lim); err == nil || !strings.Contains(err.Error(), "more than 2 nodes") {
		t.Fatalf("node limit not enforced: %v", err)
	}

	lim = DefaultLimits()
	lim.MaxStringLen = 3
	lim.MaxTextLen = 3 // text.value is long text, with its own limit
	if _, err := Validate(mustNode(t, `{"type":"text","value":"toolong"}`), lim); err == nil {
		t.Fatal("string limit not enforced")
	}
}

func TestStoreCanvasLifecycle(t *testing.T) {
	s := NewStore(DefaultLimits(), 0)

	if _, err := s.Apply("s1", &Op{Op: OpCanvasPatch, NodeID: "cpu", Node: mustNode(t, `{"type":"divider"}`)}); err == nil {
		t.Fatal("patch on empty canvas should fail")
	}

	set := &Op{Op: OpCanvasSet, Canvas: &Canvas{Title: "Overview", Root: mustNode(t, dashboard)}}
	if _, err := s.Apply("s1", set); err != nil {
		t.Fatalf("set: %v", err)
	}
	if set.Rev != 1 {
		t.Fatalf("rev = %d, want 1", set.Rev)
	}
	if !s.HasAction("s1", "restart-worker") {
		t.Fatal("action not indexed")
	}

	patch := &Op{Op: OpCanvasPatch, NodeID: "cpu", Node: mustNode(t, `{"type":"gauge","value":93,"max":100,"tone":"crit"}`)}
	if _, err := s.Apply("s1", patch); err != nil {
		t.Fatalf("patch: %v", err)
	}
	if patch.Rev != 2 {
		t.Fatalf("rev = %d, want 2", patch.Rev)
	}

	snap := s.Snapshot("s1")
	raw, _ := json.Marshal(snap)
	if !strings.Contains(string(raw), `"value":93`) {
		t.Fatalf("patch not visible in snapshot: %s", raw)
	}
	// The replacement inherits the patched id so it can be patched again.
	again := &Op{Op: OpCanvasPatch, NodeID: "cpu", Node: mustNode(t, `{"type":"gauge","value":12}`)}
	if _, err := s.Apply("s1", again); err != nil {
		t.Fatalf("second patch: %v", err)
	}

	missing := &Op{Op: OpCanvasPatch, NodeID: "nope", Node: mustNode(t, `{"type":"divider"}`)}
	if _, err := s.Apply("s1", missing); err == nil || !strings.Contains(err.Error(), "ids present") {
		t.Fatalf("missing id should list ids: %v", err)
	}

	// A rejected op must not advance the revision.
	if got := s.Snapshot("s1").Rev; got != 3 {
		t.Fatalf("rev after rejected op = %d, want 3", got)
	}

	if _, err := s.Apply("s1", &Op{Op: OpCanvasClear}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if s.HasAction("s1", "restart-worker") {
		t.Fatal("action survived clear")
	}
	if s.Snapshot("s1").Canvas != nil {
		t.Fatal("canvas survived clear")
	}
}

func TestStorePatchDoesNotMutateOnInvalidReplacement(t *testing.T) {
	s := NewStore(DefaultLimits(), 0)
	if _, err := s.Apply("s1", &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: mustNode(t, dashboard)}}); err != nil {
		t.Fatal(err)
	}
	before, _ := json.Marshal(s.Snapshot("s1"))
	bad := &Op{Op: OpCanvasPatch, NodeID: "cpu", Node: mustNode(t, `{"type":"gauge"}`)}
	if _, err := s.Apply("s1", bad); err == nil {
		t.Fatal("invalid replacement accepted")
	}
	after, _ := json.Marshal(s.Snapshot("s1"))
	if string(before) != string(after) {
		t.Fatal("state changed after a rejected patch")
	}
}

func TestStoreWidgets(t *testing.T) {
	lim := DefaultLimits()
	lim.MaxWidgets = 2
	s := NewStore(lim, 0)
	put := func(id string) error {
		_, err := s.Apply("s1", &Op{Op: OpWidgetPut, Widget: &Widget{
			ID: id, Title: id, Slot: "dock",
			Root: mustNode(t, `{"type":"metric","id":"m","label":"l","value":"1"}`),
		}})
		return err
	}
	if err := put("a"); err != nil {
		t.Fatal(err)
	}
	if err := put("b"); err != nil {
		t.Fatal(err)
	}
	if err := put("c"); err == nil {
		t.Fatal("widget limit not enforced")
	}
	if err := put("a"); err != nil {
		t.Fatalf("replacing an existing widget must be allowed at the limit: %v", err)
	}
	if _, err := s.Apply("s1", &Op{Op: OpWidgetPut, Widget: &Widget{ID: "x", Slot: "moon", Root: mustNode(t, `{"type":"divider"}`)}}); err == nil {
		t.Fatal("bad slot accepted")
	}
	if _, err := s.Apply("s1", &Op{Op: OpWidgetPatch, WidgetID: "a", NodeID: "m", Node: mustNode(t, `{"type":"metric","label":"l","value":"2"}`)}); err != nil {
		t.Fatalf("widget patch: %v", err)
	}
	if _, err := s.Apply("s1", &Op{Op: OpWidgetRemove, WidgetID: "zzz"}); err == nil {
		t.Fatal("removing unknown widget should fail")
	}
	if _, err := s.Apply("s1", &Op{Op: OpWidgetRemove, WidgetID: "b"}); err != nil {
		t.Fatal(err)
	}
	snap := s.Snapshot("s1")
	if len(snap.Widgets) != 1 || snap.Widgets[0].ID != "a" {
		t.Fatalf("widgets = %+v", snap.Widgets)
	}
}

func TestStoreSessionsAreIsolatedAndEvicted(t *testing.T) {
	s := NewStore(DefaultLimits(), 2)
	for _, k := range []string{"a", "b", "c"} {
		if _, err := s.Apply(k, &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: mustNode(t, `{"type":"divider"}`)}}); err != nil {
			t.Fatal(err)
		}
	}
	if len(s.sessions) != 2 {
		t.Fatalf("sessions = %d, want 2 after eviction", len(s.sessions))
	}
	if s.Snapshot("zzz").Rev != 0 {
		t.Fatal("unknown session should snapshot at rev 0")
	}
	if _, err := s.Apply("", &Op{Op: OpCanvasClear}); err == nil {
		t.Fatal("empty session key accepted")
	}
}

func TestStoreEncodedSizeLimit(t *testing.T) {
	lim := DefaultLimits()
	lim.MaxEncodedSize = 64
	s := NewStore(lim, 0)
	big := &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: mustNode(t, `{"type":"text","value":"`+strings.Repeat("x", 200)+`"}`)}}
	if _, err := s.Apply("s1", big); err == nil || !strings.Contains(err.Error(), "bytes") {
		t.Fatalf("size limit not enforced: %v", err)
	}
}

func TestHubDelivers(t *testing.T) {
	h := NewHub(NewStore(DefaultLimits(), 0))
	res, err := h.Apply("s1", &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: mustNode(t, dashboard)}})
	if err != nil {
		t.Fatal(err)
	}
	if res.Delivered != 0 || res.Rev != 1 || res.Nodes != 8 {
		t.Fatalf("result without deliverer = %+v", res)
	}

	var gotKey string
	var gotRev uint64
	h.SetDeliverer(func(key string, op *Op) int {
		gotKey, gotRev = key, op.Rev
		return 2
	})
	res, err = h.Apply("s1", &Op{Op: OpCanvasClear})
	if err != nil {
		t.Fatal(err)
	}
	if res.Delivered != 2 || gotKey != "s1" || gotRev != 2 {
		t.Fatalf("delivery: res=%+v key=%q rev=%d", res, gotKey, gotRev)
	}

	// Rejected ops are never delivered.
	called := false
	h.SetDeliverer(func(string, *Op) int { called = true; return 1 })
	if _, err := h.Apply("s1", &Op{Op: "nope"}); err == nil || called {
		t.Fatalf("rejected op delivered (err=%v called=%v)", err, called)
	}
}

func TestSchemaDocIsDeterministicAndComplete(t *testing.T) {
	a, b := SchemaDoc(), SchemaDoc()
	if a != b {
		t.Fatal("SchemaDoc is not deterministic")
	}
	for _, name := range NodeTypes() {
		if !strings.Contains(a, "- "+name) {
			t.Errorf("SchemaDoc is missing %q", name)
		}
	}
	if !strings.Contains(a, "value*=number") {
		t.Errorf("required marker missing:\n%s", a)
	}
}

func TestLayoutPropsOnAnyNode(t *testing.T) {
	scene := `{"type":"grid","columns":12,"gap":8,"children":[
	  {"type":"panel","title":"Main","span":8,"children":[
	    {"type":"stack","axis":"h","pad":8,"children":[
	      {"type":"gauge","value":3,"width":120,"height":120,"place":"center"},
	      {"type":"spark","values":[1,2,3],"grow":2},
	      {"type":"text","value":"x","grow":0,"place":"end"}
	    ]}
	  ]},
	  {"type":"log","span":4,"height":300,"lines":[{"text":"hello"}]},
	  {"type":"grid","min_cell":160,"span":12,"children":[{"type":"metric","label":"a","value":"1"}]}
	]}`
	if _, err := Validate(mustNode(t, scene), DefaultLimits()); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for name, raw := range map[string]string{
		"span range":  `{"type":"text","value":"x","span":13}`,
		"grow range":  `{"type":"text","value":"x","grow":-1}`,
		"place enum":  `{"type":"text","value":"x","place":"middle"}`,
		"slot id":     `{"type":"text","value":"x","slot":"not ok"}`,
		"width range": `{"type":"text","value":"x","width":2}`,
	} {
		if _, err := Validate(mustNode(t, raw), DefaultLimits()); err == nil {
			t.Errorf("%s: accepted, want rejection", name)
		}
	}
	// path keeps its own required width and height.
	if _, err := Validate(mustNode(t, `{"type":"path","shapes":[{"d":"M0 0"}]}`), DefaultLimits()); err == nil {
		t.Error("path without width/height was accepted")
	}
}

func TestTemplateNode(t *testing.T) {
	scene := `{"type":"template","name":"incident","children":[
	  {"type":"text","value":"api down","slot":"headline"},
	  {"type":"timeline","slot":"timeline","events":[{"label":"paged"}]},
	  {"type":"action","slot":"actions","action_id":"ack","label":"Ack"}
	]}`
	st, err := Validate(mustNode(t, scene), DefaultLimits())
	if err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if len(st.Actions) != 1 || st.Actions[0] != "ack" {
		t.Errorf("Actions = %v, want [ack]", st.Actions)
	}
	if _, err := Validate(mustNode(t, `{"type":"template","children":[]}`), DefaultLimits()); err == nil {
		t.Error("template without a name was accepted")
	}

	// Slotted children are ordinary children: patch and action lookup see them.
	s := NewStore(DefaultLimits(), 0)
	if _, err := s.Apply("k", &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: mustNode(t, scene)}}); err != nil {
		t.Fatalf("set: %v", err)
	}
	if !s.HasAction("k", "ack") {
		t.Error("action inside a template slot is not indexed")
	}
}

func TestSanitizeTemplatesAndHubLister(t *testing.T) {
	long := strings.Repeat("x", 500)
	got := SanitizeTemplates([]Template{
		{Name: "incident", Description: long, Slots: []TemplateSlot{{Name: "headline"}, {Name: "headline"}, {Name: "bad name"}, {Name: "body", Description: long}}},
		{Name: "bad name"},
		{Name: "incident"},
		{Name: "split"},
	})
	if len(got) != 2 || got[0].Name != "incident" || got[1].Name != "split" {
		t.Fatalf("names = %+v", got)
	}
	if n := len([]rune(got[0].Description)); n != maxTemplateDescription {
		t.Errorf("description length = %d, want %d", n, maxTemplateDescription)
	}
	if len(got[0].Slots) != 2 || got[0].Slots[1].Name != "body" {
		t.Errorf("slots = %+v", got[0].Slots)
	}
	many := make([]Template, 100)
	for i := range many {
		many[i].Name = "t" + strings.Repeat("a", i%5) + string(rune('a'+i%26)) + string(rune('a'+i/26))
	}
	if n := len(SanitizeTemplates(many)); n != maxTemplates {
		t.Errorf("kept %d templates, want %d", n, maxTemplates)
	}

	hub := NewHub(NewStore(DefaultLimits(), 0))
	if hub.Templates("k") != nil {
		t.Error("Templates without a lister should be nil")
	}
	hub.SetTemplateLister(func(key string) []Template {
		if key == "k" {
			return got
		}
		return nil
	})
	if len(hub.Templates("k")) != 2 || hub.Templates("other") != nil {
		t.Error("lister result not passed through")
	}
}

func TestMarkdownAndTextFormatting(t *testing.T) {
	long := strings.Repeat("word ", 3000) // 15000 characters: long prose is allowed
	scene := Node{"type": "stack", "children": []interface{}{
		map[string]interface{}{"type": "markdown", "value": "# Title\n\n- one\n- two\n\n" + long},
		map[string]interface{}{"type": "text", "value": "Centered", "style": "title", "size": "xl", "weight": "bold", "italic": true, "align": "center"},
	}}
	if _, err := Validate(scene, DefaultLimits()); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for name, raw := range map[string]string{
		"markdown without value": `{"type":"markdown"}`,
		"bad weight":             `{"type":"text","value":"x","weight":"heavy"}`,
		"bad size":               `{"type":"text","value":"x","size":"huge"}`,
		"italic not a bool":      `{"type":"text","value":"x","italic":"yes"}`,
		"bad align":              `{"type":"text","value":"x","align":"justify"}`,
	} {
		if _, err := Validate(mustNode(t, raw), DefaultLimits()); err == nil {
			t.Errorf("%s: accepted, want rejection", name)
		}
	}
	// Long text has its own, larger limit; short strings keep theirs.
	tooLong := Node{"type": "markdown", "value": strings.Repeat("x", DefaultLimits().MaxTextLen+1)}
	if _, err := Validate(tooLong, DefaultLimits()); err == nil {
		t.Error("markdown over the text limit was accepted")
	}
	label := Node{"type": "metric", "label": strings.Repeat("x", DefaultLimits().MaxStringLen+1), "value": "1"}
	if _, err := Validate(label, DefaultLimits()); err == nil {
		t.Error("a short-string property took long text")
	}
	if doc := SchemaDoc(); !strings.Contains(doc, "- markdown: value*=text") || !strings.Contains(doc, "weight=regular|medium|bold") {
		t.Error("SchemaDoc does not describe markdown and text formatting")
	}
}

func TestHTMLNode(t *testing.T) {
	page := "<style>.card{border:1px solid var(--line);padding:8px}</style><div class=\"card\"><h2>Rollout</h2><p>Done.</p></div>"
	scene := Node{"type": "stack", "children": []interface{}{
		map[string]interface{}{"type": "html", "value": page, "height": 240},
		// Longer than prose may be.
		map[string]interface{}{"type": "html", "value": "<p>" + strings.Repeat("x", DefaultLimits().MaxTextLen+1) + "</p>"},
	}}
	if _, err := Validate(scene, DefaultLimits()); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for name, node := range map[string]Node{
		"no value":     {"type": "html"},
		"empty":        {"type": "html", "value": "  \n "},
		"not a string": {"type": "html", "value": 12},
		"too long":     {"type": "html", "value": strings.Repeat("x", DefaultLimits().MaxHTMLLen+1)},
	} {
		if _, err := Validate(node, DefaultLimits()); err == nil {
			t.Errorf("%s: accepted, want rejection", name)
		}
	}
	doc := SchemaDoc()
	if !strings.Contains(doc, "value*=html") || !strings.Contains(doc, "scripts=bool") || !strings.Contains(doc, "media:NAME") {
		t.Errorf("SchemaDoc does not describe the html node")
	}
}

func TestForecastAndCompactMetric(t *testing.T) {
	scene := Node{"type": "stack", "children": []interface{}{
		map[string]interface{}{"type": "metric", "label": "Humidity", "value": "85%", "icon": "humidity", "size": "s"},
		map[string]interface{}{"type": "forecast", "days": []interface{}{
			map[string]interface{}{"label": "Mon", "icon": "rain", "high": "48°", "low": "42°", "detail": "45%"},
			map[string]interface{}{"label": "Tue"},
		}},
	}}
	if _, err := Validate(scene, DefaultLimits()); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for name, raw := range map[string]string{
		"no days":      `{"type":"forecast"}`,
		"day no label": `{"type":"forecast","days":[{"icon":"rain"}]}`,
		"unknown icon": `{"type":"forecast","days":[{"label":"Mon","icon":"meteor-shower"}]}`,
		"metric size":  `{"type":"metric","label":"x","value":"1","size":"xl"}`,
	} {
		if _, err := Validate(mustNode(t, raw), DefaultLimits()); err == nil {
			t.Errorf("%s: accepted, want rejection", name)
		}
	}
	if doc := SchemaDoc(); !strings.Contains(doc, "- forecast: ") || !strings.Contains(doc, "A weather tile that reads well") {
		t.Error("SchemaDoc does not describe forecast or the weather tile")
	}
}

func TestChecklist(t *testing.T) {
	list := Node{"type": "checklist", "items": []interface{}{
		map[string]interface{}{"id": "milk", "label": "Buy milk", "detail": "2 litres"},
		map[string]interface{}{"id": "call", "label": "Call the plumber", "done": true, "href": "https://example.com/plumber"},
	}}
	if _, err := Validate(list, DefaultLimits()); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for name, raw := range map[string]string{
		"no items":      `{"type":"checklist"}`,
		"item no id":    `{"type":"checklist","items":[{"label":"x"}]}`,
		"item no label": `{"type":"checklist","items":[{"id":"a"}]}`,
		"done a string": `{"type":"checklist","items":[{"id":"a","label":"x","done":"yes"}]}`,
	} {
		if _, err := Validate(mustNode(t, raw), DefaultLimits()); err == nil {
			t.Errorf("%s: accepted, want rejection", name)
		}
	}
	if doc := SchemaDoc(); !strings.Contains(doc, "- checklist: ") {
		t.Error("SchemaDoc does not describe checklist")
	}
}

func TestWeatherIcons(t *testing.T) {
	scene := Node{"type": "stack", "children": []interface{}{
		map[string]interface{}{"type": "icon", "name": "partly-cloudy-night", "size": "xl", "label": "Partly cloudy"},
		map[string]interface{}{"type": "metric", "label": "Springfield", "value": "11", "unit": "°C", "icon": "rain"},
		map[string]interface{}{"type": "kv", "pairs": []interface{}{
			map[string]interface{}{"k": "Tomorrow", "v": "10° / 4°", "icon": "clear-day"},
		}},
	}}
	if _, err := Validate(scene, DefaultLimits()); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for name, raw := range map[string]string{
		"no name":        `{"type":"icon"}`,
		"unknown name":   `{"type":"icon","name":"meteor-shower"}`,
		"bad size":       `{"type":"icon","name":"rain","size":"huge"}`,
		"metric unknown": `{"type":"metric","label":"x","value":"1","icon":"meteor-shower"}`,
	} {
		if _, err := Validate(mustNode(t, raw), DefaultLimits()); err == nil {
			t.Errorf("%s: accepted, want rejection", name)
		}
	}
	seen := map[string]bool{}
	for _, name := range WeatherIcons {
		if seen[name] {
			t.Errorf("icon %q is listed twice", name)
		}
		seen[name] = true
	}
	if doc := SchemaDoc(); !strings.Contains(doc, "- icon: ") || !strings.Contains(doc, "thunderstorm") {
		t.Error("SchemaDoc does not list the icon names")
	}
}

// An html node's pictures are stored like image nodes, and the saved scene
// keeps their media ids alive.
func TestHTMLNodeImages(t *testing.T) {
	hub := NewHub(NewStore(DefaultLimits(), 0))
	images := &fakeImages{}
	hub.SetImageImporter(images)
	scene := Node{"type": "stack", "children": []interface{}{
		map[string]interface{}{
			"type": "html", "scripts": true,
			"value": "<img src=\"media:chart\"><img src=\"media:logo\">",
			"images": []interface{}{
				map[string]interface{}{"name": "chart", "path": "charts/restarts.png"},
				map[string]interface{}{"name": "logo", "url": "https://example.com/logo.png"},
			},
		},
		map[string]interface{}{"type": "image", "path": "charts/other.png"},
	}}
	n, err := hub.ResolveImages(context.Background(), scene)
	if err != nil || n != 3 {
		t.Fatalf("ResolveImages = %d, %v; want 3 images", n, err)
	}
	if _, err := Validate(scene, DefaultLimits()); err != nil {
		t.Fatalf("the resolved scene does not validate: %v", err)
	}
	html := scene["children"].([]interface{})[0].(map[string]interface{})
	for _, entry := range html["images"].([]interface{}) {
		img := entry.(map[string]interface{})
		if id, _ := img["media"].(string); id == "" || img["media_type"] == nil {
			t.Fatalf("picture %v was not stored", img)
		}
	}
	if ids := MediaIDs(scene); len(ids) != 3 {
		t.Fatalf("MediaIDs = %v, want 3", ids)
	}

	for name, entries := range map[string][]interface{}{
		"bad name":     {map[string]interface{}{"name": "not a name!", "path": "a.png"}},
		"name twice":   {map[string]interface{}{"name": "a", "path": "a.png"}, map[string]interface{}{"name": "a", "path": "b.png"}},
		"no source":    {map[string]interface{}{"name": "a"}},
		"path and url": {map[string]interface{}{"name": "a", "path": "a.png", "url": "https://example.com/a.png"}},
	} {
		bad := Node{"type": "html", "value": "<p>x</p>", "images": entries}
		if _, err := hub.ResolveImages(context.Background(), bad); err == nil {
			t.Errorf("%s: accepted, want rejection", name)
		}
	}
}

type fakeImages struct {
	paths, urls []string
	fail        error
}

func (f *fakeImages) ImportPath(_ context.Context, path string) (*ImageRef, error) {
	f.paths = append(f.paths, path)
	if f.fail != nil {
		return nil, f.fail
	}
	return &ImageRef{ID: "0123456789abcdef0123456789abcdef", MediaType: "image/png", Width: 40, Height: 30}, nil
}

func (f *fakeImages) ImportURL(_ context.Context, url string) (*ImageRef, error) {
	f.urls = append(f.urls, url)
	return &ImageRef{ID: "fedcba9876543210fedcba9876543210", MediaType: "image/svg+xml"}, nil
}

func (f *fakeImages) Lookup(id string) (*ImageRef, bool) {
	if id == "0123456789abcdef0123456789abcdef" {
		return &ImageRef{ID: id, MediaType: "image/png", Width: 40, Height: 30}, true
	}
	return nil, false
}

func TestImageNodesAreResolvedAndValidate(t *testing.T) {
	hub := NewHub(NewStore(DefaultLimits(), 0))
	scene := Node{"type": "stack", "children": []interface{}{
		map[string]interface{}{"type": "image", "path": "charts/latency.png", "alt": "Latency"},
		map[string]interface{}{"type": "panel", "title": "Logo", "children": []interface{}{
			map[string]interface{}{"type": "image", "url": "https://example.com/logo.svg", "w": float64(9), "h": float64(9)},
		}},
	}}

	// Without a media store an image is refused, not silently dropped.
	if _, err := hub.ResolveImages(context.Background(), scene); err == nil {
		t.Fatal("images were accepted without an importer")
	}

	images := &fakeImages{}
	hub.SetImageImporter(images)
	n, err := hub.ResolveImages(context.Background(), scene)
	if err != nil || n != 2 {
		t.Fatalf("resolve = %d, %v", n, err)
	}
	if len(images.paths) != 1 || images.paths[0] != "charts/latency.png" || len(images.urls) != 1 {
		t.Fatalf("imports: %+v", images)
	}
	first := scene["children"].([]interface{})[0].(map[string]interface{})
	if first["media"] != "0123456789abcdef0123456789abcdef" || first["media_type"] != "image/png" || first["w"] != float64(40) || first["h"] != float64(30) {
		t.Fatalf("first image = %v", first)
	}
	// An unknown size is not invented, and a size the agent wrote is dropped.
	second := scene["children"].([]interface{})[1].(map[string]interface{})["children"].([]interface{})[0].(map[string]interface{})
	if _, has := second["w"]; has || second["media_type"] != "image/svg+xml" {
		t.Fatalf("second image = %v", second)
	}
	if _, err := Validate(scene, DefaultLimits()); err != nil {
		t.Fatalf("a resolved scene does not validate: %v", err)
	}
	if ids := MediaIDs(scene); len(ids) != 2 {
		t.Fatalf("MediaIDs = %v", ids)
	}

	// A node sent back with only its media id is kept when the store has it.
	kept := Node{"type": "image", "media": "0123456789abcdef0123456789abcdef"}
	if _, err := hub.ResolveImages(context.Background(), kept); err != nil || kept["w"] != float64(40) {
		t.Fatalf("known media: %v %v", kept, err)
	}
	for name, bad := range map[string]Node{
		"gone":    {"type": "image", "media": "ffffffffffffffffffffffffffffffff"},
		"both":    {"type": "image", "path": "a.png", "url": "https://example.com/a.png"},
		"neither": {"type": "image", "alt": "nothing"},
	} {
		if _, err := hub.ResolveImages(context.Background(), bad); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	images.fail = errors.New("no such file")
	if _, err := hub.ResolveImages(context.Background(), Node{"type": "image", "id": "pic", "path": "missing.png"}); err == nil || !strings.Contains(err.Error(), "image pic") {
		t.Fatalf("import failure = %v", err)
	}
}

func TestLinks(t *testing.T) {
	scene := Node{"type": "stack", "children": []interface{}{
		map[string]interface{}{"type": "link", "label": "Acme ships the alpha", "href": "https://news.example.com/acme-alpha", "detail": "Example News, today"},
		map[string]interface{}{"type": "metric", "label": "Open tickets", "value": "12", "href": "https://tickets.example.com/open"},
		map[string]interface{}{"type": "image", "url": "https://example.com/a.png", "href": "https://example.com/gallery"},
		map[string]interface{}{"type": "timeline", "events": []interface{}{
			map[string]interface{}{"label": "Deploy", "href": "https://ci.example.com/run/1"},
		}},
		map[string]interface{}{"type": "status_list", "items": []interface{}{
			map[string]interface{}{"label": "api", "state": "ok", "href": "https://status.example.com/api"},
		}},
		map[string]interface{}{"type": "kv", "pairs": []interface{}{
			map[string]interface{}{"k": "Runbook", "v": "open", "href": "https://docs.example.com/runbook"},
		}},
		map[string]interface{}{"type": "table", "columns": []interface{}{"Story"},
			"rows":      []interface{}{[]interface{}{"One"}, []interface{}{"Two"}},
			"row_links": []interface{}{"https://example.com/one", ""}},
	}}
	if _, err := Validate(scene, DefaultLimits()); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for name, raw := range map[string]string{
		"link without href":   `{"type":"link","label":"x"}`,
		"relative address":    `{"type":"link","label":"x","href":"/story"}`,
		"file address":        `{"type":"text","value":"x","href":"file:///etc/passwd"}`,
		"script address":      `{"type":"text","value":"x","href":"javascript:alert(1)"}`,
		"custom scheme":       `{"type":"link","label":"x","href":"myapp://open"}`,
		"credentials in host": `{"type":"link","label":"x","href":"https://user:pw@example.com/"}`,
		"space in address":    `{"type":"link","label":"x","href":"https://example.com/a b"}`,
		"item bad address":    `{"type":"timeline","events":[{"label":"x","href":"ftp://example.com"}]}`,
		"row_links count":     `{"type":"table","columns":["a"],"rows":[["1"],["2"]],"row_links":["https://example.com"]}`,
		"row_links bad":       `{"type":"table","columns":["a"],"rows":[["1"]],"row_links":["nope"]}`,
	} {
		var n Node
		if err := json.Unmarshal([]byte(raw), &n); err != nil {
			t.Fatal(err)
		}
		if _, err := Validate(n, DefaultLimits()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if doc := SchemaDoc(); !strings.Contains(doc, "href*=url") || !strings.Contains(doc, "row_links") {
		t.Errorf("SchemaDoc does not describe links")
	}
}

// memSurfaceDisk keeps surfaces as JSON, as a database would.
type memSurfaceDisk struct {
	saved   map[string][]byte
	deletes int
}

func (m *memSurfaceDisk) SaveSurface(key string, snap *Op) error {
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	m.saved[key] = raw
	return nil
}

func (m *memSurfaceDisk) LoadSurface(key string) (*Op, error) {
	raw, ok := m.saved[key]
	if !ok {
		return nil, nil
	}
	var op Op
	if err := json.Unmarshal(raw, &op); err != nil {
		return nil, err
	}
	return &op, nil
}

func (m *memSurfaceDisk) DeleteSurface(key string) error {
	delete(m.saved, key)
	m.deletes++
	return nil
}

func TestSurfaceSurvivesARestart(t *testing.T) {
	disk := &memSurfaceDisk{saved: map[string][]byte{}}
	first := NewStore(DefaultLimits(), 0)
	first.SetPersister(disk)

	canvas := &Op{Op: OpCanvasSet, Canvas: &Canvas{Title: "Report", Root: Node{"type": "stack", "children": []interface{}{
		map[string]interface{}{"type": "text", "id": "t1", "value": "before"},
		map[string]interface{}{"type": "action", "action_id": "rerun", "label": "Run again"},
	}}}}
	if _, err := first.Apply("s1", canvas); err != nil {
		t.Fatal(err)
	}
	if _, err := first.Apply("s1", &Op{Op: OpWidgetPut, Widget: &Widget{ID: "w1", Root: Node{"type": "text", "value": "pinned"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := first.Apply("s1", &Op{Op: OpCanvasPatch, NodeID: "t1", Node: Node{"type": "text", "value": "after"}}); err != nil {
		t.Fatal(err)
	}

	// A new store, as after a restart, reads the session when asked.
	second := NewStore(DefaultLimits(), 0)
	second.SetPersister(disk)
	snap := second.Snapshot("s1")
	if snap.Canvas == nil || snap.Canvas.Title != "Report" || len(snap.Widgets) != 1 || snap.Rev != 3 {
		t.Fatalf("restored snapshot = %+v", snap)
	}
	raw, _ := json.Marshal(snap.Canvas.Root)
	if !strings.Contains(string(raw), "after") || strings.Contains(string(raw), "before") {
		t.Fatalf("the patch was not saved: %s", raw)
	}
	if !second.HasAction("s1", "rerun") {
		t.Fatal("the restored canvas's action is not accepted")
	}
	// The next op is newer than anything a client saw before the restart.
	next := &Op{Op: OpCanvasPatch, NodeID: "t1", Node: Node{"type": "text", "value": "later"}}
	if _, err := second.Apply("s1", next); err != nil || next.Rev != 4 {
		t.Fatalf("op after restart: rev %d, err %v", next.Rev, err)
	}

	// A session nobody drew on costs nothing and is not kept.
	if snap := second.Snapshot("never"); snap.Rev != 0 || snap.Canvas != nil {
		t.Fatalf("unknown session = %+v", snap)
	}
	if _, kept := disk.saved["never"]; kept {
		t.Fatal("an empty session was saved")
	}

	// Clearing everything forgets the session on disk too.
	if _, err := second.Apply("s1", &Op{Op: OpCanvasClear}); err != nil {
		t.Fatal(err)
	}
	if _, err := second.Apply("s1", &Op{Op: OpWidgetClear}); err != nil {
		t.Fatal(err)
	}
	if _, kept := disk.saved["s1"]; kept {
		t.Fatal("an emptied session is still saved")
	}

	// What no longer validates is left out, not served.
	disk.saved["old"] = []byte(`{"op":"snapshot","rev":7,"canvas":{"root":{"type":"no-such-node"}},"widgets":[{"id":"ok","root":{"type":"text","value":"fine"}}]}`)
	third := NewStore(DefaultLimits(), 0)
	third.SetPersister(disk)
	if snap := third.Snapshot("old"); snap.Canvas != nil || len(snap.Widgets) != 1 || snap.Rev != 7 {
		t.Fatalf("stale snapshot = %+v", snap)
	}
}

// Every node type has a line in the index, and the notes and guides name
// only things that exist, so the index cannot drift from the schema.
func TestSchemaIndexCoversEveryNode(t *testing.T) {
	index := SchemaIndex()
	if index != SchemaIndex() {
		t.Fatal("SchemaIndex is not deterministic")
	}
	for _, name := range NodeTypes() {
		if nodeSummaries[name] == "" {
			t.Errorf("node type %q has no summary", name)
		}
		if strings.Contains(index, "\n- "+name) == pluginOnlyNodes[name] {
			t.Errorf("SchemaIndex lists what the agent may place, and only that: %q", name)
		}
	}
	for name := range nodeSummaries {
		if _, ok := specs[name]; !ok {
			t.Errorf("summary for unknown node type %q", name)
		}
	}
	for name := range nodeNotes {
		if _, ok := specs[name]; !ok {
			t.Errorf("notes for unknown node type %q", name)
		}
	}
	for _, name := range GuideNames() {
		if !strings.Contains(index, name) {
			t.Errorf("SchemaIndex does not name guide %q", name)
		}
	}
	if len(index)*2 > len(SchemaDoc()) {
		t.Errorf("SchemaIndex (%d) should be well under half of SchemaDoc (%d)", len(index), len(SchemaDoc()))
	}
	got := Describe([]string{"gauge", " gauge ", "bogus"}, "nope")
	if strings.Count(got, "- gauge: ") != 1 || !strings.Contains(got, "Not node types: bogus") || !strings.Contains(got, "No guide named nope") {
		t.Errorf("Describe = %q", got)
	}
}
