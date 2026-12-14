package surface

import (
	"reflect"
	"strings"
	"testing"
)

func TestEntityNodeValidation(t *testing.T) {
	long := "light." + strings.Repeat("a", 96-len("light."))
	for _, tc := range []struct {
		name, node, err string
	}{
		{"minimal", `{"type":"entity","entity":"light.kitchen_ceiling"}`, ""},
		{"all props", `{"type":"entity","id":"e1","tone":"accent","span":2,"entity":"cover.garage_door","label":"Garage","show":"buttons"}`, ""},
		{"every show", `{"type":"entity","entity":"sensor.water_flow","show":"value"}`, ""},
		{"96 chars", `{"type":"entity","entity":"` + long + `"}`, ""},
		{"unknown id is valid", `{"type":"entity","entity":"switch.not_there_yet"}`, ""},
		{"missing entity", `{"type":"entity","label":"x"}`, "root.entity"},
		{"97 chars", `{"type":"entity","entity":"` + long + `a"}`, "root.entity"},
		{"upper case", `{"type":"entity","entity":"Light.kitchen"}`, "root.entity"},
		{"digit in domain", `{"type":"entity","entity":"light2.kitchen"}`, "root.entity"},
		{"no dot", `{"type":"entity","entity":"kitchen"}`, "root.entity"},
		{"two dots", `{"type":"entity","entity":"light.kitchen.ceiling"}`, "root.entity"},
		{"empty object", `{"type":"entity","entity":"light."}`, "root.entity"},
		{"space", `{"type":"entity","entity":"light.kitchen ceiling"}`, "root.entity"},
		{"not a string", `{"type":"entity","entity":42}`, "root.entity"},
		{"icon", `{"type":"entity","entity":"switch.coffee_machine","icon":"cup"}`, ""},
		{"style and control", `{"type":"entity","entity":"light.a","style":"dense","control":"classic","icon":"pendant"}`, ""},
		{"bad icon", `{"type":"entity","entity":"light.a","icon":"lamp"}`, "root.icon"},
		{"list icon is not an entity icon", `{"type":"entity","entity":"light.a","icon":"archive"}`, "root.icon"},
		{"icon not string", `{"type":"entity","entity":"light.a","icon":3}`, "root.icon"},
		{"bad style", `{"type":"entity","entity":"light.a","style":"card"}`, "root.style"},
		{"style upper case", `{"type":"entity","entity":"light.a","style":"Tile"}`, "root.style"},
		{"bad control", `{"type":"entity","entity":"light.a","control":"modern"}`, "root.control"},
		{"control null", `{"type":"entity","entity":"light.a","control":null}`, "root.control"},
		{"bad show", `{"type":"entity","entity":"light.a","show":"dial"}`, "root.show"},
		{"label not string", `{"type":"entity","entity":"light.a","label":7}`, "root.label"},
		{"label too long", `{"type":"entity","entity":"light.a","label":"` + strings.Repeat("x", 2001) + `"}`, "root.label"},
		{"leaf", `{"type":"entity","entity":"light.a","children":[]}`, "root.children"},
		{"unknown prop", `{"type":"entity","entity":"light.a","value":"on"}`, "root.value"},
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

// The node count bounds entity nodes like any other.
func TestEntityNodesCountTowardNodeLimit(t *testing.T) {
	lim := DefaultLimits()
	lim.MaxNodes = 3
	n := mustNode(t, `{"type":"stack","children":[
	  {"type":"entity","entity":"light.a"},{"type":"entity","entity":"light.b"},{"type":"entity","entity":"light.c"}]}`)
	if _, err := Validate(n, lim); err == nil {
		t.Fatal("four nodes accepted with a limit of three")
	}
}

func entityScene(t *testing.T, ids ...string) Node {
	t.Helper()
	var kids []interface{}
	for _, id := range ids {
		kids = append(kids, map[string]interface{}{"type": "entity", "entity": id})
	}
	return Node{"type": "stack", "children": kids}
}

func shown(t *testing.T, s *Store, key string) ([]string, uint64) {
	t.Helper()
	return s.ShownEntities(key)
}

func TestShownEntitiesCanvasWidgetsAndTemplates(t *testing.T) {
	s := NewStore(DefaultLimits(), 0)
	if ids, gen := shown(t, s, "s1"); ids != nil || gen != 0 {
		t.Fatalf("empty session: %v %d", ids, gen)
	}
	canvas := mustNode(t, `{"type":"template","name":"two_up","children":[
	  {"type":"panel","slot":"left","children":[{"type":"entity","entity":"light.kitchen_ceiling"}]},
	  {"type":"stack","slot":"right","children":[{"type":"grid","children":[
	    {"type":"entity","entity":"cover.garage_door","show":"buttons"},
	    {"type":"entity","entity":"light.kitchen_ceiling"}]}]}]}`)
	if _, err := s.Apply("s1", &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: canvas}}); err != nil {
		t.Fatal(err)
	}
	ids, gen1 := shown(t, s, "s1")
	if !reflect.DeepEqual(ids, []string{"cover.garage_door", "light.kitchen_ceiling"}) || gen1 == 0 {
		t.Fatalf("canvas: %v gen %d", ids, gen1)
	}

	// A widget adds its ids; an op that leaves the set alone keeps the gen.
	if _, err := s.Apply("s1", &Op{Op: OpWidgetPut, Widget: &Widget{ID: "w", Root: entityScene(t, "sensor.water_flow")}}); err != nil {
		t.Fatal(err)
	}
	ids, gen2 := shown(t, s, "s1")
	if len(ids) != 3 || gen2 == gen1 {
		t.Fatalf("widget: %v gen %d (was %d)", ids, gen2, gen1)
	}
	if _, err := s.Apply("s1", &Op{Op: OpWidgetPut, Widget: &Widget{ID: "w2", Root: Node{"type": "text", "value": "hi"}}}); err != nil {
		t.Fatal(err)
	}
	if _, gen := shown(t, s, "s1"); gen != gen2 {
		t.Fatalf("an op without entities changed the gen: %d -> %d", gen2, gen)
	}

	// A hidden widget does not count.
	if _, err := s.Apply("s1", &Op{Op: OpWidgetPut, Widget: &Widget{ID: "w", Hidden: true, Root: entityScene(t, "sensor.water_flow")}}); err != nil {
		t.Fatal(err)
	}
	ids, gen3 := shown(t, s, "s1")
	if len(ids) != 2 || gen3 == gen2 {
		t.Fatalf("hidden widget: %v gen %d", ids, gen3)
	}

	// Clearing the canvas drops its ids.
	if _, err := s.Apply("s1", &Op{Op: OpCanvasClear}); err != nil {
		t.Fatal(err)
	}
	if ids, gen := shown(t, s, "s1"); ids != nil || gen == gen3 {
		t.Fatalf("after clear: %v gen %d", ids, gen)
	}
}

// A patch that swaps one entity node for another changes the set; one that
// keeps the id does not.
func TestShownEntitiesPatch(t *testing.T) {
	s := NewStore(DefaultLimits(), 0)
	root := mustNode(t, `{"type":"stack","children":[{"type":"entity","id":"n","entity":"light.a"}]}`)
	if _, err := s.Apply("s", &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: root}}); err != nil {
		t.Fatal(err)
	}
	_, g1 := s.ShownEntities("s")
	if _, err := s.Apply("s", &Op{Op: OpCanvasPatch, NodeID: "n", Node: Node{"type": "entity", "entity": "light.a", "label": "A"}}); err != nil {
		t.Fatal(err)
	}
	if _, g := s.ShownEntities("s"); g != g1 {
		t.Fatal("same id, new gen")
	}
	if _, err := s.Apply("s", &Op{Op: OpCanvasPatch, NodeID: "n", Node: Node{"type": "entity", "entity": "light.b"}}); err != nil {
		t.Fatal(err)
	}
	if ids, g := s.ShownEntities("s"); g == g1 || !reflect.DeepEqual(ids, []string{"light.b"}) {
		t.Fatalf("after swap: %v %d", ids, g)
	}
}

// Generations come from one store-wide counter, so two sessions never share
// one for different sets, and a session restored after eviction gets a new
// one.
func TestShownEntitiesGenerationsAreUnique(t *testing.T) {
	s := NewStore(DefaultLimits(), 1)
	for _, k := range []string{"a", "b"} {
		if _, err := s.Apply(k, &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: entityScene(t, "light.x")}}); err != nil {
			t.Fatal(err)
		}
	}
	_, ga := s.ShownEntities("a") // evicted: nothing
	_, gb := s.ShownEntities("b")
	if ga != 0 || gb == 0 {
		t.Fatalf("ga %d gb %d", ga, gb)
	}
	if _, err := s.Apply("a", &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: entityScene(t, "light.x")}}); err != nil {
		t.Fatal(err)
	}
	if _, g := s.ShownEntities("a"); g == gb || g == 0 {
		t.Fatalf("reused gen %d", g)
	}
}

func TestHomeShownEntitiesHiddenAndDismissed(t *testing.T) {
	hub := NewHub(NewStore(DefaultLimits(), 0))
	hub.SetRefreshScheduler(&fakeRefresher{})
	put := func(w *Widget) {
		t.Helper()
		if _, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: w}); err != nil {
			t.Fatal(err)
		}
	}
	put(&Widget{ID: "lights", Root: entityScene(t, "light.a", "light.b")})
	put(&Widget{ID: "garage", Refresh: &Refresh{Every: "1h", Instructions: "x"}, Root: entityScene(t, "cover.garage_door")})
	put(&Widget{ID: "secret", Hidden: true, Root: entityScene(t, "lock.front_door")})
	ids, g1 := hub.HomeShownEntities()
	if !reflect.DeepEqual(ids, []string{"cover.garage_door", "light.a", "light.b"}) {
		t.Fatalf("home: %v", ids)
	}

	// Dismissing a scheduled tile keeps it, but its entities are no longer shown.
	if _, kept, err := hub.DismissHome("garage"); err != nil || !kept {
		t.Fatalf("dismiss: kept %v err %v", kept, err)
	}
	ids, g2 := hub.HomeShownEntities()
	if !reflect.DeepEqual(ids, []string{"light.a", "light.b"}) || g2 == g1 {
		t.Fatalf("after dismiss: %v gen %d (was %d)", ids, g2, g1)
	}
	// Its next change brings it back.
	put(&Widget{ID: "garage", Root: entityScene(t, "cover.garage_door")})
	if ids, _ := hub.HomeShownEntities(); len(ids) != 3 {
		t.Fatalf("after refresh: %v", ids)
	}
	// Removing a tile drops its entities.
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetRemove, WidgetID: "lights"}); err != nil {
		t.Fatal(err)
	}
	if ids, _ := hub.HomeShownEntities(); !reflect.DeepEqual(ids, []string{"cover.garage_door"}) {
		t.Fatalf("after remove: %v", ids)
	}
}

// Entities in widgets restored from storage are indexed too.
func TestShownEntitiesAfterRestore(t *testing.T) {
	p := &memPersister{saved: []*Widget{{ID: "t", Root: entityScene(t, "switch.desk_lamp")}}}
	hub := NewHub(NewStore(DefaultLimits(), 0))
	hub.SetHomePersister(p)
	if ids, g := hub.HomeShownEntities(); !reflect.DeepEqual(ids, []string{"switch.desk_lamp"}) || g == 0 {
		t.Fatalf("restored: %v %d", ids, g)
	}
}

func TestDescribeEntityAndHomeGuide(t *testing.T) {
	d := Describe([]string{"entity"}, "home")
	for _, want := range []string{"- entity: ", "entity*=entity id", "show=auto|toggle|slider|value|buttons", "Guide home: "} {
		if !strings.Contains(d, want) {
			t.Errorf("Describe lacks %q:\n%s", want, d)
		}
	}
	if !strings.Contains(SchemaIndex(), "- entity: ") {
		t.Error("SchemaIndex lacks entity")
	}
}

// Every name in the three closed lists validates, and the lists are what
// the contract says (docs/rich-client.md, home contract v1.8): a client
// draws from the same names.
func TestEntityIconStyleControlLists(t *testing.T) {
	wantIcons := "bulb pendant plug cup tv speaker sofa bed car garage door lock shield thermo fan blinds drop bolt washer tree gauge sparkles play"
	if got := strings.Join(EntityIcons, " "); got != wantIcons {
		t.Errorf("EntityIcons = %s", got)
	}
	if got := strings.Join(EntityStyles, " "); got != "auto rows dense tile pill" {
		t.Errorf("EntityStyles = %s", got)
	}
	if got := strings.Join(EntityControlSets, " "); got != "default classic" {
		t.Errorf("EntityControlSets = %s", got)
	}
	for prop, list := range map[string][]string{"icon": EntityIcons, "style": EntityStyles, "control": EntityControlSets} {
		for _, v := range list {
			n := Node{"type": "entity", "entity": "light.guest_room", prop: v}
			if _, err := Validate(n, DefaultLimits()); err != nil {
				t.Errorf("%s %q: %v", prop, v, err)
			}
		}
	}
	// The props are the entity node's own: a metric's icon is still a
	// weather symbol, and no other node takes style or control.
	for _, node := range []string{
		`{"type":"metric","label":"x","value":"1","icon":"bulb"}`,
		`{"type":"metric","label":"x","value":"1","style":"dense"}`,
		`{"type":"action","id":"a","label":"x","control":"classic"}`,
	} {
		if _, err := Validate(mustNode(t, node), DefaultLimits()); err == nil {
			t.Errorf("accepted %s", node)
		}
	}
}

// Describe tells the agent the three props and their values, and the home
// guide says when to use them.
func TestDescribeEntityIconStyleControl(t *testing.T) {
	d := Describe([]string{"entity"}, "")
	for _, want := range []string{"icon=", "style=", "control=", "`icon` replaces", "`style` is how much room", "`control` picks", "sparkles", "classic", "pill"} {
		if !strings.Contains(d, want) {
			t.Errorf("Describe(entity) lacks %q:\n%s", want, d)
		}
	}
	if g := Describe(nil, "home"); !strings.Contains(g, "`style`") || !strings.Contains(g, "`icon`") {
		t.Errorf("guide home lacks style or icon:\n%s", g)
	}
}

// The props stay on the node in the copy a household member is shown, which
// validates again.
func TestEntityStylePropsSurviveMemberView(t *testing.T) {
	root := Node{"type": "stack", "children": []interface{}{
		Node{"type": "entity", "id": "row", "entity": "sensor.guest_temp", "icon": "thermo", "style": "pill", "control": "classic"},
	}}
	member := ViewForMember(root, grantsGuest)
	if _, err := Validate(member, DefaultLimits()); err != nil {
		t.Fatalf("member copy does not validate: %v", err)
	}
	row := findNode(member, "row")
	if row["icon"] != "thermo" || row["style"] != "pill" || row["control"] != "classic" {
		t.Fatalf("member copy = %+v", row)
	}
}
