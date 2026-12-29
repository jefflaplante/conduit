package surface

import (
	"reflect"
	"testing"
)

func TestHouseNode(t *testing.T) {
	for _, c := range []struct {
		node Node
		ok   bool
	}{
		{Node{"type": "house"}, true},
		{Node{"type": "house", "house": "cabin", "view": "blueprint", "floor": "ground"}, true},
		{Node{"type": "house", "view": "vr"}, false},
		{Node{"type": "house", "house": "../x"}, false},
		{Node{"type": "house", "plan": map[string]interface{}{}}, false},
		{Node{"type": "house", "children": []interface{}{}}, false},
	} {
		s := NewStore(DefaultLimits(), 0)
		_, err := s.Apply("s", &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: c.node}})
		if (err == nil) != c.ok {
			t.Errorf("%v: %v", c.node, err)
		}
	}
}

func TestShownHouses(t *testing.T) {
	s := NewStore(DefaultLimits(), 0)
	put := func(id string, hidden bool, root Node) {
		if _, err := s.Apply("s", &Op{Op: OpWidgetPut, Widget: &Widget{ID: id, Hidden: hidden, Root: root}}); err != nil {
			t.Fatal(err)
		}
	}
	put("a", false, Node{"type": "stack", "children": []interface{}{map[string]interface{}{"type": "house"}}})
	put("b", true, Node{"type": "house", "house": "cabin"})
	if got := s.ShownHouses("s"); !reflect.DeepEqual(got, []string{"home"}) {
		t.Fatalf("shown = %v", got)
	}
	put("b", false, Node{"type": "house", "house": "cabin"})
	if got := s.ShownHouses("s"); !reflect.DeepEqual(got, []string{"cabin", "home"}) {
		t.Fatalf("shown = %v", got)
	}
}
