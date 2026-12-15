package surface

import (
	"encoding/json"
	"strings"
)

// Flapboards for a client that did not declare surface.flap.v1. Such a
// client skips a node type it does not know, which would leave a board's
// tile empty, so it is sent the board as text instead: the rows in a
// monospaced text node, one line per row, with the caption under it.
// The stored scene is never changed: the client is sent a copy.

// flapChars is the character each code shows, for codes that are a
// character. Colors and the device's symbol are handled in flapRune.
const flapChars = " ABCDEFGHIJKLMNOPQRSTUVWXYZ1234567890!@#$()*- +&=;: '\"%,.  /? "

// flapRune is how a code reads in text: its character, a filled square
// for a color, a heart or degree sign for 62.
func flapRune(code int, device string) rune {
	switch {
	case code == 62:
		if device == FlapDeviceFlagship {
			return '°'
		}
		return '♥'
	case code == 70:
		return ' '
	case code >= 63 && code <= FlapMaxCode:
		return '■'
	case code >= 0 && code < len(flapChars):
		return rune(flapChars[code])
	}
	return ' '
}

// FlapRows is a flapboard node's cells as text, one string per row, every
// row its full width.
func FlapRows(n Node) []string {
	device, _ := n["device"].(string)
	cells, _ := n["cells"].([]interface{})
	out := make([]string, 0, len(cells))
	for _, raw := range cells {
		row, _ := raw.([]interface{})
		var sb strings.Builder
		for _, c := range row {
			code, _ := flapCode(c)
			sb.WriteRune(flapRune(code, device))
		}
		out = append(out, sb.String())
	}
	return out
}

// LegacyFlapOp returns op as a client without surface.flap.v1 is sent it.
// It is op itself when it holds no flapboard.
func LegacyFlapOp(op *Op) *Op {
	if op == nil {
		return nil
	}
	changed := false
	out := *op
	if op.Canvas != nil && hasFlapboard(op.Canvas.Root, 0) {
		c := *op.Canvas
		c.Root = legacyFlapRoot(c.Root)
		out.Canvas, changed = &c, true
	}
	if op.Widget != nil {
		if w := legacyFlapWidget(op.Widget); w != op.Widget {
			out.Widget, changed = w, true
		}
	}
	if len(op.Widgets) > 0 {
		ws := make([]*Widget, len(op.Widgets))
		for i, w := range op.Widgets {
			ws[i] = legacyFlapWidget(w)
			if ws[i] != w {
				changed = true
			}
		}
		if changed {
			out.Widgets = ws
		}
	}
	if hasFlapboard(op.Node, 0) {
		out.Node, changed = legacyFlapRoot(op.Node), true
	}
	if !changed {
		return op
	}
	return &out
}

func legacyFlapWidget(w *Widget) *Widget {
	if w == nil || !hasFlapboard(w.Root, 0) {
		return w
	}
	c := *w
	c.Root = legacyFlapRoot(w.Root)
	return &c
}

func hasFlapboard(n Node, depth int) bool {
	if n == nil || depth > 64 {
		return false
	}
	if t, _ := n["type"].(string); t == "flapboard" {
		return true
	}
	for _, child := range asObjects(n["children"]) {
		if hasFlapboard(child, depth+1) {
			return true
		}
	}
	return false
}

// legacyFlapRoot returns a copy of root with every flapboard as text.
func legacyFlapRoot(root Node) Node {
	raw, err := json.Marshal(root)
	if err != nil {
		return root
	}
	var c Node
	if err := json.Unmarshal(raw, &c); err != nil {
		return root
	}
	return legacyFlapNode(c, 0)
}

func legacyFlapNode(n Node, depth int) Node {
	if n == nil || depth > 64 {
		return n
	}
	if t, _ := n["type"].(string); t == "flapboard" {
		return flapAsText(n)
	}
	if kids, ok := n["children"].([]interface{}); ok {
		for i, k := range kids {
			if child, ok := k.(map[string]interface{}); ok {
				kids[i] = map[string]interface{}(legacyFlapNode(child, depth+1))
			}
		}
	}
	return n
}

// flapAsText is the text form of one flapboard. The node keeps its id and
// the properties every node takes, so a patch by id still finds it.
func flapAsText(n Node) Node {
	board := Node{"type": "text", "style": "mono", "value": strings.Join(FlapRows(n), "\n")}
	caption, _ := n["caption"].(string)
	var out Node
	if caption == "" {
		out = board
	} else {
		out = Node{"type": "stack", "axis": "v", "gap": float64(4), "children": []interface{}{
			map[string]interface{}(board),
			map[string]interface{}{"type": "text", "style": "caption", "value": caption},
		}}
	}
	for _, k := range []string{"id", "tone", "href"} {
		if v, ok := n[k]; ok {
			out[k] = v
		}
	}
	for k := range layoutProps {
		if v, ok := n[k]; ok {
			out[k] = v
		}
	}
	return out
}
