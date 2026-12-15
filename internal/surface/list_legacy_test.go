package surface

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestLegacyListOp(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "list_journal.json"))
	if err != nil {
		t.Fatal(err)
	}
	root := mustNode(t, string(raw))
	before, _ := json.Marshal(root)
	op := &Op{Op: OpWidgetPut, Widget: &Widget{ID: "plugin.bujo.today", Root: root}}
	got := LegacyListOp(op)
	if got == op || got.Widget == op.Widget {
		t.Fatal("a journal list was sent as it is")
	}
	if after, _ := json.Marshal(root); string(after) != string(before) {
		t.Fatal("the stored tile was changed")
	}
	// Still a scene every client accepts.
	if _, err := Validate(got.Widget.Root, DefaultLimits()); err != nil {
		t.Fatalf("the legacy form does not validate: %v", err)
	}
	list := got.Widget.Root
	icons := map[string]interface{}{}
	for _, it := range asObjects(list["items"]) {
		icons[it["id"].(string)] = it["icon"]
	}
	want := map[string]interface{}{"e1": nil, "e2": nil, "e3": nil, "e4": nil, "e5": "check", "e6": "reply", "e7": "clock", "e8": "trash"}
	if !reflect.DeepEqual(icons, want) {
		t.Fatalf("item icons = %v, want %v", icons, want)
	}
	for _, a := range asObjects(list["actions"]) {
		for _, k := range []string{"icon", "pending_icon"} {
			if s, _ := a[k].(string); s != "" && !contains(ListIcons[:16], s) {
				t.Errorf("action %v keeps %s %q", a["id"], k, s)
			}
		}
	}
	// "later" asks which month: no side offers it any more.
	first := asObjects(list["items"])[0]
	if ids, _ := stringsOf(first["trailing"]); !reflect.DeepEqual(ids, []string{"tomorrow", "strike"}) {
		t.Fatalf("an open task's trailing side = %v", ids)
	}
	if ids, _ := stringsOf(first["leading"]); !reflect.DeepEqual(ids, []string{"done"}) {
		t.Fatalf("an open task's leading side = %v", ids)
	}

	// A list with none of it goes out as it is, and so does a snapshot of
	// such tiles.
	mail := mustNode(t, `{"type":"list","id":"rows","actions":[{"id":"archive","label":"Archive","icon":"archive","local":true}],
		"items":[{"id":"m1","title":"Acme Billing","icon":"envelope"}]}`)
	plain := &Op{Op: OpSnapshot, Widgets: []*Widget{{ID: "inbox", Root: mail}, {ID: "placed"}}}
	if LegacyListOp(plain) != plain {
		t.Fatal("a mail list was copied")
	}
	mixed := &Op{Op: OpSnapshot, Widgets: []*Widget{{ID: "inbox", Root: mail}, {ID: "today", Root: root}}}
	out := LegacyListOp(mixed)
	if out == mixed || out.Widgets[0] != mixed.Widgets[0] || out.Widgets[1] == mixed.Widgets[1] {
		t.Fatal("a snapshot must copy only the tiles that change")
	}

	// The default trailing side (the first actions) loses the action too.
	def := mustNode(t, `{"type":"stack","children":[{"type":"list","id":"rows","actions":[
		{"id":"later","label":"Later","plugin":{"tool":"schedule","args":{}},"options":[{"label":"Someday","args":{}}]},
		{"id":"done","label":"Done","local":true}],
		"items":[{"id":"e1","title":"Renew the Acme certificate"}]}]}`)
	l := asObjects(LegacyListOp(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "t", Root: def}}).Widget.Root["children"])[0]
	if ids, _ := stringsOf(l["trailing"]); !reflect.DeepEqual(ids, []string{"done"}) {
		t.Fatalf("default trailing side = %v", ids)
	}
}
