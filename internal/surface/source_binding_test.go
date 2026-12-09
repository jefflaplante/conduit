package surface

import (
	"reflect"
	"strings"
	"testing"
)

func TestSourceValidation(t *testing.T) {
	long := "sensor." + strings.Repeat("a", 96-len("sensor."))
	attr40 := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name, node, err string
	}{
		{"metric state", `{"type":"metric","label":"Flow","source":{"entity":"sensor.water_flow"}}`, ""},
		{"metric with fallback", `{"type":"metric","label":"Flow","value":"0","source":{"entity":"sensor.water_flow"}}`, ""},
		{"gauge attribute", `{"type":"gauge","label":"Hallway","min":10,"max":30,"source":{"entity":"climate.hallway","attribute":"temperature"}}`, ""},
		{"spark state", `{"type":"spark","label":"Power","source":{"entity":"sensor.desk_plug_power"}}`, ""},
		{"spark with fallback", `{"type":"spark","values":[1,2],"source":{"entity":"sensor.desk_plug_power"}}`, ""},
		{"96 char id", `{"type":"metric","label":"x","source":{"entity":"` + long + `"}}`, ""},
		{"40 char attribute", `{"type":"metric","label":"x","source":{"entity":"sensor.a","attribute":"` + attr40 + `"}}`, ""},
		{"unknown id is valid", `{"type":"gauge","source":{"entity":"sensor.not_there_yet"}}`, ""},

		{"metric without value or source", `{"type":"metric","label":"Flow"}`, "root.value"},
		{"gauge without value or source", `{"type":"gauge"}`, "root.value"},
		{"spark without values or source", `{"type":"spark"}`, "root.values"},
		{"metric label still required", `{"type":"metric","source":{"entity":"sensor.a"}}`, "root.label"},
		{"source not object", `{"type":"metric","label":"x","source":"sensor.a"}`, "root.source"},
		{"source null", `{"type":"metric","label":"x","source":null}`, "root.source"},
		{"source empty", `{"type":"metric","label":"x","source":{}}`, "root.source.entity"},
		{"attribute only", `{"type":"metric","label":"x","source":{"attribute":"temperature"}}`, "root.source.entity"},
		{"bad entity", `{"type":"metric","label":"x","source":{"entity":"Sensor.A"}}`, "root.source.entity"},
		{"97 char id", `{"type":"metric","label":"x","source":{"entity":"` + long + `a"}}`, "root.source.entity"},
		{"entity not string", `{"type":"metric","label":"x","source":{"entity":7}}`, "root.source.entity"},
		{"empty attribute", `{"type":"metric","label":"x","source":{"entity":"sensor.a","attribute":""}}`, "root.source.attribute"},
		{"41 char attribute", `{"type":"metric","label":"x","source":{"entity":"sensor.a","attribute":"` + attr40 + `a"}}`, "root.source.attribute"},
		{"attribute charset", `{"type":"metric","label":"x","source":{"entity":"sensor.a","attribute":"Temp"}}`, "root.source.attribute"},
		{"attribute dot", `{"type":"metric","label":"x","source":{"entity":"sensor.a","attribute":"a.b"}}`, "root.source.attribute"},
		{"attribute not string", `{"type":"metric","label":"x","source":{"entity":"sensor.a","attribute":1}}`, "root.source.attribute"},
		{"unknown key", `{"type":"metric","label":"x","source":{"entity":"sensor.a","unit":"W"}}`, "root.source.unit"},
		{"bad fallback still checked", `{"type":"gauge","value":"x","source":{"entity":"sensor.a"}}`, "root.value"},
		{"not on other nodes", `{"type":"progress","value":0.5,"source":{"entity":"sensor.a"}}`, "root.source"},
		{"not on entity node", `{"type":"entity","entity":"sensor.a","source":{"entity":"sensor.a"}}`, "root.source"},
	} {
		_, err := Validate(mustNode(t, tc.node), DefaultLimits())
		switch {
		case tc.err == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.err != "" && (err == nil || !strings.HasPrefix(err.Error(), tc.err)):
			t.Errorf("%s: err = %v, want one at %s", tc.name, err, tc.err)
		}
	}
}

// A client cannot declare a node with a `source` property, so a client's
// own node can never pull device state.
func TestClientNodeCannotDeclareSource(t *testing.T) {
	defer DeclareClientNodes("client-src", nil)
	accepted, rejected, _ := DeclareClientNodes("client-src", []ClientNode{{
		Type: "reading", Summary: "a reading",
		Props: []ClientProp{{Name: "source", Kind: "string"}},
	}})
	if len(accepted) != 0 || len(rejected) != 1 || !strings.Contains(rejected[0], "reserved") {
		t.Fatalf("accepted %v rejected %v", accepted, rejected)
	}
	// Without the property it is accepted, and a scene cannot add one.
	accepted, _, _ = DeclareClientNodes("client-src", []ClientNode{{
		Type: "reading", Summary: "a reading", Props: []ClientProp{{Name: "value", Kind: "string"}},
	}})
	if len(accepted) != 1 {
		t.Fatalf("accepted %v", accepted)
	}
	_, err := Validate(mustNode(t, `{"type":"reading","value":"1","source":{"entity":"sensor.a"}}`), DefaultLimits())
	if err == nil || !strings.HasPrefix(err.Error(), "root.source") {
		t.Fatalf("err = %v", err)
	}
}

func sourceScene(t *testing.T) Node {
	return mustNode(t, `{"type":"stack","children":[
	  {"type":"entity","entity":"lock.front_door"},
	  {"type":"metric","label":"Flow","source":{"entity":"sensor.water_flow"}},
	  {"type":"gauge","source":{"entity":"climate.hallway","attribute":"temperature"}},
	  {"type":"panel","children":[{"type":"spark","source":{"entity":"sensor.desk_plug_power"}}]},
	  {"type":"spark","source":{"entity":"climate.hallway","attribute":"humidity"}},
	  {"type":"metric","label":"Lock","source":{"entity":"alarm_control_panel.house"}}]}`)
}

// Source references are kept apart from entity nodes: ShownEntities (what
// a client may command) never includes a source-only id.
func TestSourceRefsSeparateFromShownEntities(t *testing.T) {
	s := NewStore(DefaultLimits(), 0)
	if _, err := s.Apply("s", &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: sourceScene(t)}}); err != nil {
		t.Fatal(err)
	}
	ids, _ := s.ShownEntities("s")
	if !reflect.DeepEqual(ids, []string{"lock.front_door"}) {
		t.Fatalf("commandable: %v", ids)
	}
	refs := s.SourceRefs("s")
	want := []string{"alarm_control_panel.house", "climate.hallway", "sensor.desk_plug_power", "sensor.water_flow"}
	if !reflect.DeepEqual(refs.IDs, want) {
		t.Fatalf("sources: %v", refs.IDs)
	}
	// Only the spark bound to the state; the humidity spark is an attribute.
	if !reflect.DeepEqual(refs.SparkState, []string{"sensor.desk_plug_power"}) {
		t.Fatalf("spark state: %v", refs.SparkState)
	}
	if r := s.SourceRefs("other"); r.IDs != nil || r.SparkState != nil {
		t.Fatalf("unknown session: %+v", r)
	}
	// Clearing the canvas clears them.
	if _, err := s.Apply("s", &Op{Op: OpCanvasClear}); err != nil {
		t.Fatal(err)
	}
	if r := s.SourceRefs("s"); len(r.IDs) != 0 || len(r.SparkState) != 0 {
		t.Fatalf("after clear: %+v", r)
	}
}

// A scene without any source leaves the entity generation alone when a
// source is added: the commandable set did not change.
func TestSourceDoesNotMoveEntityGeneration(t *testing.T) {
	s := NewStore(DefaultLimits(), 0)
	if _, err := s.Apply("s", &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: entityScene(t, "light.a")}}); err != nil {
		t.Fatal(err)
	}
	_, g1 := s.ShownEntities("s")
	root := mustNode(t, `{"type":"stack","children":[{"type":"entity","entity":"light.a"},
	  {"type":"spark","source":{"entity":"sensor.desk_plug_power"}}]}`)
	if _, err := s.Apply("s", &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: root}}); err != nil {
		t.Fatal(err)
	}
	if _, g2 := s.ShownEntities("s"); g2 != g1 {
		t.Fatalf("generation moved %d -> %d", g1, g2)
	}
	if r := s.SourceRefs("s"); !reflect.DeepEqual(r.SparkState, []string{"sensor.desk_plug_power"}) {
		t.Fatalf("refs %+v", r)
	}
}

// Home tiles: hidden and dismissed tiles do not count, as for entity nodes.
func TestHomeSourceRefsHiddenAndDismissed(t *testing.T) {
	hub := NewHub(NewStore(DefaultLimits(), 0))
	hub.SetRefreshScheduler(&fakeRefresher{})
	put := func(w *Widget) {
		t.Helper()
		if _, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: w}); err != nil {
			t.Fatal(err)
		}
	}
	spark := func(id string) Node {
		return Node{"type": "spark", "source": map[string]interface{}{"entity": id}}
	}
	put(&Widget{ID: "power", Root: spark("sensor.desk_plug_power")})
	put(&Widget{ID: "flow", Refresh: &Refresh{Every: "1h", Instructions: "x"}, Root: spark("sensor.water_flow")})
	put(&Widget{ID: "hidden", Hidden: true, Root: spark("sensor.hidden_one")})
	if r := hub.HomeSourceRefs(); !reflect.DeepEqual(r.IDs, []string{"sensor.desk_plug_power", "sensor.water_flow"}) {
		t.Fatalf("home: %+v", r)
	}
	if _, kept, err := hub.DismissHome("flow"); err != nil || !kept {
		t.Fatalf("dismiss: %v %v", kept, err)
	}
	if r := hub.HomeSourceRefs(); !reflect.DeepEqual(r.SparkState, []string{"sensor.desk_plug_power"}) {
		t.Fatalf("after dismiss: %+v", r)
	}
	if ids, _ := hub.HomeShownEntities(); len(ids) != 0 {
		t.Fatalf("sources made home entities commandable: %v", ids)
	}
}

func TestDescribeSource(t *testing.T) {
	d := Describe([]string{"metric", "gauge", "spark"}, "")
	for _, want := range []string{"source={entity*=entity id, attribute=string}", "display only", "sensor.water_flow", "climate.hallway", "sensor.desk_plug_power"} {
		if !strings.Contains(d, want) {
			t.Errorf("Describe lacks %q", want)
		}
	}
	idx := SchemaIndex()
	for _, name := range []string{"metric", "gauge", "spark"} {
		line := idx[strings.Index(idx, "- "+name+":"):]
		line = line[:strings.Index(line, "\n")]
		if !strings.Contains(line, "(source)") {
			t.Errorf("index line %q does not mention source", line)
		}
	}
}

// countingDisk counts loads.
type countingDisk struct {
	memSurfaceDisk
	loads int
}

func (c *countingDisk) LoadSurface(key string) (*Op, error) {
	c.loads++
	return c.memSurfaceDisk.LoadSurface(key)
}

// The periodic lookup never loads a session from the persister, never
// adds one and never evicts one; SourceRefs still loads.
func TestCachedSourceRefsNeverLoadsOrEvicts(t *testing.T) {
	disk := &countingDisk{memSurfaceDisk: memSurfaceDisk{saved: map[string][]byte{}}}
	scene := func(id string) *Op {
		return &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: Node{"type": "spark", "source": map[string]interface{}{"entity": id}}}}
	}
	first := NewStore(DefaultLimits(), 1)
	first.SetPersister(disk)
	if _, err := first.Apply("saved", scene("sensor.water_flow")); err != nil {
		t.Fatal(err)
	}

	s := NewStore(DefaultLimits(), 1) // full with one session
	s.SetPersister(disk)
	if _, err := s.Apply("live", scene("sensor.desk_plug_power")); err != nil {
		t.Fatal(err)
	}
	loads := disk.loads
	for i := 0; i < 5; i++ {
		if r := s.CachedSourceRefs("saved"); r.IDs != nil {
			t.Fatalf("answered for a session not in memory: %+v", r)
		}
		if r := s.CachedSourceRefs("nowhere"); r.IDs != nil {
			t.Fatalf("unknown session: %+v", r)
		}
	}
	if disk.loads != loads {
		t.Fatalf("periodic lookup loaded %d times", disk.loads-loads)
	}
	s.mu.Lock()
	_, live := s.sessions["live"]
	n := len(s.sessions)
	s.mu.Unlock()
	if !live || n != 1 {
		t.Fatalf("store changed: live %v, %d sessions", live, n)
	}
	if r := s.CachedSourceRefs("live"); !reflect.DeepEqual(r.SparkState, []string{"sensor.desk_plug_power"}) {
		t.Fatalf("live: %+v", r)
	}
	// The snapshot path keeps its loading lookup.
	if r := s.SourceRefs("saved"); !reflect.DeepEqual(r.SparkState, []string{"sensor.water_flow"}) || disk.loads == loads {
		t.Fatalf("SourceRefs: %+v loads %d", r, disk.loads-loads)
	}
}

// The home variant answers nothing before the home screen is loaded and
// does not load it.
func TestHomeCachedSourceRefsDoesNotLoad(t *testing.T) {
	p := &memPersister{saved: []*Widget{{ID: "t", Root: Node{"type": "spark", "source": map[string]interface{}{"entity": "sensor.water_flow"}}}}}
	hub := NewHub(NewStore(DefaultLimits(), 0))
	hub.SetHomePersister(p)
	if r := hub.HomeCachedSourceRefs(); r.IDs != nil {
		t.Fatalf("before load: %+v", r)
	}
	if r := hub.HomeSourceRefs(); !reflect.DeepEqual(r.SparkState, []string{"sensor.water_flow"}) {
		t.Fatalf("load: %+v", r)
	}
	if r := hub.HomeCachedSourceRefs(); !reflect.DeepEqual(r.SparkState, []string{"sensor.water_flow"}) {
		t.Fatalf("after load: %+v", r)
	}
}
