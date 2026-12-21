package surface

import (
	"reflect"
	"strings"
	"testing"
)

func barsScene() Node {
	return Node{"type": "stack", "axis": "v", "children": []interface{}{
		map[string]interface{}{"type": "list", "items": []interface{}{
			map[string]interface{}{"id": "d", "title": "Vitamin D", "bar": map[string]interface{}{
				"parts": []interface{}{map[string]interface{}{"value": 0.2, "tone": "ok"}, map[string]interface{}{"value": 0.5, "tone": "accent"}},
				"marks": []interface{}{map[string]interface{}{"at": 0.4}, map[string]interface{}{"at": 0.9, "tone": "warn"}},
				"label": "18 of 20"}}}},
		map[string]interface{}{"type": "chart", "kind": "bar", "stacked": true, "limit": map[string]interface{}{"value": 100.0, "label": "Upper limit"},
			"series": []interface{}{
				map[string]interface{}{"name": "Food", "values": []interface{}{1.0, 2.0}, "tone": "ok"},
				map[string]interface{}{"name": "Supplements", "values": []interface{}{10.0, 0.0}, "tone": "accent"}}},
	}}
}

func TestBarsValidate(t *testing.T) {
	if _, err := Validate(barsScene(), DefaultLimits()); err != nil {
		t.Fatal(err)
	}
	list := func(n Node) map[string]interface{} {
		return asObjects(asObjects(n["children"])[0]["items"])[0]["bar"].(map[string]interface{})
	}
	chart := func(n Node) Node { return asObjects(n["children"])[1] }
	for want, change := range map[string]func(Node){
		"add up to":  func(n Node) { asObjects(list(n)["parts"])[0]["value"] = 0.8 },
		"takes 1 to": func(n Node) { list(n)["parts"] = []interface{}{} },
		"bar.marks": func(n Node) {
			m := asValues(list(n)["marks"])
			list(n)["marks"] = append(append([]interface{}{}, m...), m...)
		},
		`kind "bar"`:  func(n Node) { chart(n)["kind"] = "line" },
		"is below 0":  func(n Node) { asValues(asObjects(chart(n)["series"])[0]["values"])[1] = -1.0 },
		"limit.value": func(n Node) { chart(n)["limit"] = map[string]interface{}{"label": "x"} },
	} {
		n := barsScene()
		change(n)
		if _, err := Validate(n, DefaultLimits()); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("want an error with %q, got %v", want, err)
		}
	}
}

func TestBarsLegacy(t *testing.T) {
	stored := barsScene()
	op := &Op{Op: OpWidgetPut, Widget: &Widget{ID: "x", Root: stored}, Widgets: []*Widget{nil, {ID: "y", Root: stored}, {ID: "z", Root: Node{"type": "divider"}}}}
	out := LegacyBarsOp(op)
	if !reflect.DeepEqual(stored, barsScene()) {
		t.Fatal("the stored scene was changed")
	}
	for _, w := range []*Widget{out.Widget, out.Widgets[1]} {
		if _, err := Validate(w.Root, DefaultLimits()); err != nil {
			t.Fatal(err)
		}
		kids := asObjects(w.Root["children"])
		if _, has := asObjects(kids[0]["items"])[0]["bar"]; has {
			t.Error("the row kept its bar")
		}
		want := []interface{}{map[string]interface{}{"values": []interface{}{11.0, 2.0}, "tone": "ok"}}
		if _, has := kids[1]["limit"]; has || !reflect.DeepEqual(kids[1]["series"], want) {
			t.Errorf("chart %v", kids[1])
		}
	}
	if out.Widgets[2] != op.Widgets[2] || out.Widgets[0] != nil {
		t.Error("a tile that needed nothing was copied")
	}
	plain := &Op{Op: OpWidgetPut, Widget: &Widget{ID: "x", Root: Node{"type": "divider"}}}
	if LegacyBarsOp(plain) != plain || LegacyBarsOp(nil) != nil {
		t.Error("an op that needs nothing is returned as it is")
	}
}
