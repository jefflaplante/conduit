package surface

import (
	"reflect"
	"strings"
	"testing"
)

const pluginTileList = `{"type":"list","id":"today",
 "actions":[
  {"id":"done","label":"Done","icon":"check","effect":"remove","plugin":{"tool":"complete","args":{"id":"{{item.ref}}","note":"op {{op_id}}","n":2,"all":false}}},
  {"id":"hide","label":"Hide","local":true,"effect":"remove"}],
 "trailing":["done","hide"],
 "items":[{"id":"e1","title":"Water plants","ref":"a1b2c3d4"}]}`

func pluginTilePut(id, drawer, root string, t *testing.T) *Op {
	return &Op{Op: OpWidgetPut, PluginDraw: drawer, Widget: &Widget{ID: id, Title: "Today", Root: mustNode(t, root)}}
}

func TestPluginTileIDs(t *testing.T) {
	if id := PluginTileID("acme", "today"); id != "plugin.acme.today" {
		t.Fatalf("PluginTileID = %q", id)
	}
	for id, want := range map[string]bool{
		"plugin.acme.today": true, "plugin.acme": false, "plugin.Acme.today": false,
		"plugin.acme.to.day": false, "news": false, "plugin..today": false,
	} {
		if _, _, ok := ParsePluginTileID(id); ok != want {
			t.Errorf("ParsePluginTileID(%q) ok = %v, want %v", id, ok, want)
		}
	}
}

func TestPluginTileWrites(t *testing.T) {
	hub := NewHub(NewStore(DefaultLimits(), 0))
	id := PluginTileID("acme", "today")

	// The agent (no drawer) can neither write nor remove a plugin tile.
	if _, err := hub.ApplyHome(pluginTilePut(id, "", `{"type":"text","text":"hi"}`, t)); err == nil || !strings.Contains(err.Error(), "plugin tile") {
		t.Fatalf("agent put: err = %v", err)
	}
	// Another plugin cannot write it; a drawer cannot write a plain tile.
	if _, err := hub.ApplyHome(pluginTilePut(id, "other", pluginTileList, t)); err == nil {
		t.Fatal("another plugin's draw was accepted")
	}
	if _, err := hub.ApplyHome(pluginTilePut("news", "acme", `{"type":"text","text":"hi"}`, t)); err == nil {
		t.Fatal("a plugin draw of a plain tile was accepted")
	}
	// The drawer writes it, with plugin and local actions.
	if _, err := hub.ApplyHome(pluginTilePut(id, "acme", pluginTileList, t)); err != nil {
		t.Fatalf("draw: %v", err)
	}
	for _, op := range []*Op{
		{Op: OpWidgetRemove, WidgetID: id},
		{Op: OpWidgetPatch, WidgetID: id, NodeID: "today", Node: mustNode(t, `{"type":"text","id":"today","text":"x"}`)},
	} {
		if _, err := hub.ApplyHome(op); err == nil {
			t.Errorf("agent %s of a plugin tile was accepted", op.Op)
		}
	}

	// Its row actions carry the plugin call.
	decl, code := hub.HomeListAction(id, "today", "e1", "done", nil)
	want := &ListPluginCall{Tool: "complete", Args: map[string]interface{}{"id": "{{item.ref}}", "note": "op {{op_id}}", "n": float64(2), "all": false}}
	if code != "" || !reflect.DeepEqual(decl.Plugin, want) || decl.Ref != "a1b2c3d4" {
		t.Fatalf("HomeListAction = %+v %q", decl, code)
	}
	args, err := ExpandListPlugin(*decl.Plugin, "e1", decl.Ref, "0f0e", "", nil)
	if err != nil || args["id"] != "a1b2c3d4" || args["note"] != "op 0f0e" || args["n"] != float64(2) {
		t.Fatalf("ExpandListPlugin = %v, %v", args, err)
	}
	if _, err := ExpandListPlugin(*decl.Plugin, "e1", "", "0f0e", "", nil); err == nil {
		t.Error("expanded {{item.ref}} for a row with no ref")
	}

	// Closing it keeps it (dismissed), like a scheduled tile: the gateway
	// would only draw it again.
	if _, kept, err := hub.DismissHome(id); err != nil || !kept {
		t.Fatalf("DismissHome: kept=%v err=%v", kept, err)
	}
	if w, ok := hub.HomeWidget(id); !ok || !w.Dismissed {
		t.Fatalf("after dismiss: %+v %v", w, ok)
	}
	if _, err := hub.ShareHome(id, true); err == nil {
		t.Error("a plugin tile was shared with members")
	}
	if _, _, err := hub.SaveTileView(id, ViewInput{Name: "mine"}); err == nil {
		t.Error("a plugin tile was saved as a view")
	}
}

func TestPluginHandlerOnlyInPluginTiles(t *testing.T) {
	hub := NewHub(NewStore(DefaultLimits(), 0))
	// Anywhere else a plugin action is refused: the agent's home tile...
	if _, err := hub.ApplyHome(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "mine", Root: mustNode(t, pluginTileList)}}); err == nil || !strings.Contains(err.Error(), "only for a tile the gateway draws") {
		t.Fatalf("agent tile with a plugin action: err = %v", err)
	}
	// ...and a session canvas.
	if _, err := hub.Apply("s1", &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: mustNode(t, pluginTileList)}}); err == nil {
		t.Fatal("canvas with a plugin action was accepted")
	}
	// In a plugin's tile, an action reaches nothing but the plugin.
	for name, action := range map[string]string{
		"mqtt":  `{"id":"x","label":"X","mqtt":{"topic":"a/b","payload":"1"}}`,
		"agent": `{"id":"x","label":"X","agent":true}`,
	} {
		root := `{"type":"list","id":"l","actions":[` + action + `],"trailing":["x"],"items":[{"id":"i","title":"T"}]}`
		if _, err := hub.ApplyHome(pluginTilePut(PluginTileID("acme", "v"), "acme", root, t)); err == nil {
			t.Errorf("%s action in a plugin tile was accepted", name)
		}
	}
}

func TestValidateListPlugin(t *testing.T) {
	for name, v := range map[string]string{
		"no tool":     `{"args":{}}`,
		"bad tool":    `{"tool":"Complete"}`,
		"extra field": `{"tool":"complete","when":"now"}`,
		"nested arg":  `{"tool":"complete","args":{"id":{"x":1}}}`,
		"list arg":    `{"tool":"complete","args":{"ids":["a"]}}`,
		"bad arg":     `{"tool":"complete","args":{"Id":"x"}}`,
		"template":    `{"tool":"complete","args":{"id":"{{item.title}}"}}`,
	} {
		node := mustNode(t, `{"x":`+v+`}`)
		if err := validateListPlugin(node["x"], "p"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A row without a ref is refused when an action passes {{item.ref}}.
	root := strings.Replace(pluginTileList, `,"ref":"a1b2c3d4"`, "", 1)
	if _, err := NewHub(NewStore(DefaultLimits(), 0)).ApplyHome(pluginTilePut(PluginTileID("acme", "today"), "acme", root, t)); err == nil || !strings.Contains(err.Error(), "ref") {
		t.Fatalf("row without ref: err = %v", err)
	}
}
