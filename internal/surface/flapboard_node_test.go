package surface

import (
	"encoding/json"
	"strings"
	"testing"
)

func flapNode(t *testing.T, src string) Node {
	t.Helper()
	var n Node
	if err := json.Unmarshal([]byte(src), &n); err != nil {
		t.Fatal(err)
	}
	return n
}

// HELLO on a 1 x 5 board, and a 2 x 3 with a heart and a red flap.
const (
	flapHello = `{"type":"flapboard","rows":1,"cols":5,"cells":[[8,5,12,12,15]]}`
	flapSmall = `{"type":"flapboard","id":"b","rows":2,"cols":3,"device":"note","cells":[[63,0,62],[27,36,60]],"caption":"You · since 9:41 AM","detail":"More."}`
)

func TestFlapboardValidates(t *testing.T) {
	for _, src := range []string{flapHello, flapSmall,
		`{"type":"flapboard","rows":1,"cols":1,"cells":[[71]],"device":"flagship","span":2}`,
	} {
		if _, err := Validate(flapNode(t, src), DefaultLimits()); err != nil {
			t.Errorf("%s: %v", src, err)
		}
	}
	// A board of the largest size.
	row := "[" + strings.TrimSuffix(strings.Repeat("0,", FlapMaxCols), ",") + "]"
	big := `{"type":"flapboard","rows":6,"cols":22,"cells":[` + strings.TrimSuffix(strings.Repeat(row+",", FlapMaxRows), ",") + `]}`
	if _, err := Validate(flapNode(t, big), DefaultLimits()); err != nil {
		t.Errorf("6 x 22: %v", err)
	}
	// Built in: a member's scene may hold one.
	lim := DefaultLimits()
	lim.BuiltinOnly = true
	if _, err := Validate(flapNode(t, flapHello), lim); err != nil {
		t.Errorf("builtin only: %v", err)
	}
	// Inside a container.
	if _, err := Validate(Node{"type": "stack", "children": []interface{}{map[string]interface{}(flapNode(t, flapHello))}}, DefaultLimits()); err != nil {
		t.Errorf("in a stack: %v", err)
	}
}

func TestFlapboardRefused(t *testing.T) {
	tests := map[string]struct{ src, want string }{
		"no cells":          {`{"type":"flapboard","rows":1,"cols":5}`, "cells: is required"},
		"no rows":           {`{"type":"flapboard","cols":5,"cells":[[8,5,12,12,15]]}`, "rows: is required"},
		"no cols":           {`{"type":"flapboard","rows":1,"cells":[[8,5,12,12,15]]}`, "cols: is required"},
		"rows 0":            {`{"type":"flapboard","rows":0,"cols":5,"cells":[[8,5,12,12,15]]}`, "rows"},
		"rows 7":            {`{"type":"flapboard","rows":7,"cols":1,"cells":[[0],[0],[0],[0],[0],[0],[0]]}`, "rows"},
		"cols 23":           {`{"type":"flapboard","rows":1,"cols":23,"cells":[[0]]}`, "cols"},
		"rows 1.5":          {`{"type":"flapboard","rows":1.5,"cols":5,"cells":[[8,5,12,12,15]]}`, "rows"},
		"fewer rows":        {`{"type":"flapboard","rows":2,"cols":5,"cells":[[8,5,12,12,15]]}`, "has 1 rows, expected 2"},
		"a short row":       {`{"type":"flapboard","rows":2,"cols":3,"cells":[[1,2,3],[1,2]]}`, "cells[1]: has 2 cells, expected 3"},
		"a long row":        {`{"type":"flapboard","rows":1,"cols":3,"cells":[[1,2,3,4]]}`, "has 4 cells, expected 3"},
		"code 72":           {`{"type":"flapboard","rows":1,"cols":2,"cells":[[1,72]]}`, "cells[0][1]"},
		"code -1":           {`{"type":"flapboard","rows":1,"cols":2,"cells":[[-1,1]]}`, "cells[0][0]"},
		"code 1.5":          {`{"type":"flapboard","rows":1,"cols":2,"cells":[[1.5,1]]}`, "cells[0][0]"},
		"a letter":          {`{"type":"flapboard","rows":1,"cols":2,"cells":[["A",1]]}`, "cells[0][0]"},
		"text for cells":    {`{"type":"flapboard","rows":1,"cols":5,"cells":"HELLO"}`, "cells"},
		"a row of text":     {`{"type":"flapboard","rows":1,"cols":5,"cells":["HELLO"]}`, "cells[0]"},
		"an empty board":    {`{"type":"flapboard","rows":1,"cols":1,"cells":[]}`, "cells"},
		"an empty row":      {`{"type":"flapboard","rows":1,"cols":1,"cells":[[]]}`, "cells[0]"},
		"an unknown device": {`{"type":"flapboard","rows":1,"cols":1,"cells":[[0]],"device":"tv"}`, "device"},
		"children":          {`{"type":"flapboard","rows":1,"cols":1,"cells":[[0]],"children":[]}`, "cannot have children"},
		"an unknown field":  {`{"type":"flapboard","rows":1,"cols":1,"cells":[[0]],"text":"HI"}`, "unknown property"},
	}
	for name, tt := range tests {
		_, err := Validate(flapNode(t, tt.src), DefaultLimits())
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v, want an error naming %q", name, err, tt.want)
		}
	}
}

func TestFlapRows(t *testing.T) {
	if got := FlapRows(flapNode(t, flapSmall)); strings.Join(got, "|") != "■ ♥|10?" {
		t.Errorf("note: %q", got)
	}
	flagship := flapNode(t, flapSmall)
	flagship["device"] = "flagship"
	if got := FlapRows(flagship); strings.Join(got, "|") != "■ °|10?" {
		t.Errorf("flagship: %q", got)
	}
	// Every code reads as one character, so rows keep their width.
	all := make([]interface{}, 0, FlapMaxCode+1)
	for c := 0; c <= FlapMaxCode; c++ {
		all = append(all, float64(c))
	}
	rows := FlapRows(Node{"type": "flapboard", "cells": []interface{}{all}})
	if n := len([]rune(rows[0])); n != FlapMaxCode+1 {
		t.Errorf("%d characters for %d codes: %q", n, FlapMaxCode+1, rows[0])
	}
	want := " ABCDEFGHIJKLMNOPQRSTUVWXYZ1234567890!@#$()*- +&=;: '\"%,.  /? ♥■■■■■■■ ■"
	if rows[0] != want {
		t.Errorf("table:\n got %q\nwant %q", rows[0], want)
	}
}

func TestLegacyFlapOp(t *testing.T) {
	board := flapNode(t, flapSmall)
	board["span"] = float64(2)
	other := Node{"type": "text", "value": "hi"}
	nested := Node{"type": "stack", "children": []interface{}{map[string]interface{}(flapNode(t, flapHello)), map[string]interface{}(other)}}

	// Nothing to change: the op itself comes back.
	plain := &Op{Op: OpWidgetPut, Widget: &Widget{ID: "w", Root: other}}
	if LegacyFlapOp(plain) != plain || LegacyFlapOp(nil) != nil {
		t.Error("an op without a flapboard was copied")
	}

	op := &Op{Op: OpSnapshot, Rev: 7,
		Canvas:  &Canvas{Title: "c", Root: nested},
		Widgets: []*Widget{{ID: "a", Root: board}, {ID: "b", Root: other}},
	}
	got := LegacyFlapOp(op)
	if got == op || got.Rev != 7 || got.Widgets[1] != op.Widgets[1] {
		t.Fatalf("copy: %+v", got)
	}
	// With a caption: a stack of the rows and the caption, keeping the id
	// and the layout properties.
	a := got.Widgets[0].Root
	kids, _ := a["children"].([]interface{})
	if a["type"] != "stack" || a["id"] != "b" || a["span"] != float64(2) || len(kids) != 2 {
		t.Fatalf("with a caption: %v", a)
	}
	rows, caption := kids[0].(map[string]interface{}), kids[1].(map[string]interface{})
	if rows["type"] != "text" || rows["style"] != "mono" || rows["value"] != "■ ♥\n10?" || caption["value"] != "You · since 9:41 AM" {
		t.Errorf("rows %v caption %v", rows, caption)
	}
	// Without: one text node, in place.
	ckids := got.Canvas.Root["children"].([]interface{})
	if first := ckids[0].(map[string]interface{}); first["type"] != "text" || first["value"] != "HELLO" {
		t.Errorf("nested: %v", first)
	}
	if second := ckids[1].(map[string]interface{}); second["value"] != "hi" {
		t.Errorf("sibling: %v", second)
	}
	// The stored scene is untouched, and what is sent validates.
	if board["type"] != "flapboard" || nested["children"].([]interface{})[0].(map[string]interface{})["type"] != "flapboard" {
		t.Error("the stored scene was changed")
	}
	for name, root := range map[string]Node{"widget": a, "canvas": got.Canvas.Root} {
		if _, err := Validate(root, DefaultLimits()); err != nil {
			t.Errorf("%s: the text form does not validate: %v", name, err)
		}
	}

	// A patch's replacement node and a single widget.
	patch := LegacyFlapOp(&Op{Op: OpWidgetPatch, WidgetID: "a", NodeID: "b", Node: board})
	if patch.Node["type"] != "stack" || patch.Node["id"] != "b" {
		t.Errorf("patch: %v", patch.Node)
	}
	put := LegacyFlapOp(&Op{Op: OpWidgetPut, Widget: &Widget{ID: "a", Title: "Board", Root: flapNode(t, flapHello)}})
	if put.Widget.Title != "Board" || put.Widget.Root["value"] != "HELLO" {
		t.Errorf("put: %+v", put.Widget)
	}
}
