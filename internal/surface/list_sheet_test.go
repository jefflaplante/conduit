package surface

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPluginSheetIDs(t *testing.T) {
	a := PluginSheetID("bujo", "collection", map[string]interface{}{"name": "gifts", "page": "2"})
	b := PluginSheetID("bujo", "collection", map[string]interface{}{"page": "2", "name": "gifts"})
	if a != b {
		t.Fatalf("the same arguments gave %q and %q", a, b)
	}
	if c := PluginSheetID("bujo", "collection", map[string]interface{}{"name": "bills"}); c == a {
		t.Fatal("other arguments gave the same id")
	}
	if PluginSheetID("bujo", "collection", nil) != PluginSheetID("bujo", "collection", map[string]interface{}{}) {
		t.Fatal("no arguments and empty arguments differ")
	}
	plugin, view, key, ok := ParsePluginSheetID(a)
	if !ok || plugin != "bujo" || view != "collection" || len(key) != 12 {
		t.Fatalf("ParsePluginSheetID(%q) = %q %q %q %v", a, plugin, view, key, ok)
	}
	if !ValidID(a) {
		t.Fatalf("%q is not a widget id", a)
	}
	// A sheet is its plugin's tile to the row handlers, and nothing else is a sheet.
	if p, v, ok := ParsePluginTileID(a); !ok || p != "bujo" || v != "collection" {
		t.Fatalf("ParsePluginTileID(%q) = %q %q %v", a, p, v, ok)
	}
	for _, id := range []string{"plugin.bujo.collection", "plugin.bujo.collection.xyz", "plugin.bujo.collection.0123456789ab.more", "inbox", "plugin.bujo.Col.0123456789ab"} {
		if IsPluginSheet(id) {
			t.Errorf("%q counts as a sheet", id)
		}
	}
	if _, _, ok := ParsePluginTileID("plugin.bujo.collection.notakey"); ok {
		t.Error("a malformed sheet id counts as a plugin tile")
	}
}

func sheetList(item string) Node {
	var n Node
	raw := `{"type":"list","id":"rows","items":[` + item + `]}`
	if err := json.Unmarshal([]byte(raw), &n); err != nil {
		panic(err)
	}
	return n
}

func TestListSheetValidation(t *testing.T) {
	hub := NewHub(NewStore(DefaultLimits(), 8))
	put := func(id, drawer, item string) error {
		_, err := hub.ApplyHome(&Op{Op: OpWidgetPut, PluginDraw: drawer, BuiltinOnly: drawer != "",
			Widget: &Widget{ID: id, Title: "T", Root: sheetList(item)}})
		return err
	}
	good := `{"id":"gifts","title":"Gifts","sheet":{"view":"collection","args":{"name":"gifts"}},"input_text":"Gifts"}`
	if err := put("plugin.bujo.collections", "bujo", good); err != nil {
		t.Fatalf("a plugin tile's sheet row: %v", err)
	}
	if got, ok := ListItemSheet(sheetList(good), "rows", "gifts"); !ok || got.View != "collection" || got.Args["name"] != "gifts" {
		t.Fatalf("ListItemSheet = %+v %v", got, ok)
	}
	if _, ok := ListItemSheet(sheetList(good), "rows", "other"); ok {
		t.Fatal("a row that is not there opens a sheet")
	}
	if vs := ListSheetViews(sheetList(good)); len(vs) != 1 || vs[0].Tool != "collection" {
		t.Fatalf("ListSheetViews = %+v", vs)
	}
	// Only in a plugin's tile.
	if err := put("mine", "", good); err == nil || !strings.Contains(err.Error(), "sheet") {
		t.Fatalf("a sheet row on an ordinary tile: %v", err)
	}
	for name, item := range map[string]string{
		"no view":      `{"id":"a","title":"A","sheet":{"args":{}}}`,
		"bad view":     `{"id":"a","title":"A","sheet":{"view":"Not A View"}}`,
		"extra field":  `{"id":"a","title":"A","sheet":{"view":"collection","tool":"x"}}`,
		"nested args":  `{"id":"a","title":"A","sheet":{"view":"collection","args":{"a":{"b":1}}}}`,
		"template":     `{"id":"a","title":"A","sheet":{"view":"collection","args":{"a":"{{item.id}}"}}}`,
		"empty prefix": `{"id":"a","title":"A","input_text":""}`,
		"long prefix":  `{"id":"a","title":"A","input_text":"` + strings.Repeat("x", ListMaxInput+1) + `"}`,
	} {
		if err := put("plugin.bujo.collections", "bujo", item); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// A sheet is written by its plugin's drawer only, and no snapshot holds it.
	id := PluginSheetID("bujo", "collection", map[string]interface{}{"name": "gifts"})
	if err := put(id, "", `{"id":"a","title":"A"}`); err == nil {
		t.Fatal("a sheet was written without the plugin drawer")
	}
	if err := put(id, "other", `{"id":"a","title":"A"}`); err == nil {
		t.Fatal("a sheet was written by another plugin")
	}
	if err := put(id, "bujo", `{"id":"a","title":"A"}`); err != nil {
		t.Fatalf("the drawer's sheet: %v", err)
	}
	if _, ok := hub.HomeWidget(id); !ok {
		t.Fatal("the sheet is not stored")
	}
	for _, paged := range []bool{true, false} {
		snap, err := hub.HomeSnapshotFor(paged)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range snap.Widgets {
			if w.ID == id {
				t.Fatalf("a snapshot (paged %v) holds the sheet", paged)
			}
		}
	}
	snap, _ := hub.HomeSnapshot()
	for _, w := range snap.Widgets {
		if w.ID == id {
			t.Fatal("HomeSnapshot holds the sheet")
		}
	}
}
