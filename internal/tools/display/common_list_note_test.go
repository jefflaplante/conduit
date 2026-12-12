package display

import (
	"encoding/json"
	"testing"

	"conduit/internal/surface"
)

// A session write is told that a list's actions are ignored there; a list
// without actions, and other scenes, get no note.
func TestSessionListActions(t *testing.T) {
	node := func(raw string) surface.Node {
		var n surface.Node
		if err := json.Unmarshal([]byte(raw), &n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	with := node(`{"type":"stack","children":[{"type":"list","id":"inbox","actions":[{"id":"archive","label":"Archive","effect":"remove","local":true}],"items":[{"id":"t1","title":"Acme"}]}]}`)
	without := node(`{"type":"list","items":[{"id":"t1","title":"Acme"}]}`)
	cases := []struct {
		name string
		op   *surface.Op
		want bool
	}{
		{"canvas set", &surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Root: with}}, true},
		{"canvas patch", &surface.Op{Op: surface.OpCanvasPatch, NodeID: "inbox", Node: with}, true},
		{"session widget", &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{ID: "w", Root: with}}, true},
		{"no actions", &surface.Op{Op: surface.OpCanvasSet, Canvas: &surface.Canvas{Root: without}}, false},
		{"clear", &surface.Op{Op: surface.OpCanvasClear}, false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := sessionListActions(c.op); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
