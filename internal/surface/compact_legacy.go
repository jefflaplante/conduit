package surface

import "encoding/json"

// The compact additions (compact_nodes.go) for a client that did not
// declare surface.compact.v1. It is sent a copy of the scene made of what
// it has always known:
//
//   - a link (`style: "link"`) is a plain button with the same label;
//   - a small round button is a round button of the usual size, filled in
//     (`on`) when its `fill` was "solid"; its ring is not drawn;
//   - a small picture button is the usual picture button, its label under
//     the picture, and its `badge` is left out;
//   - a row's `wrap`, a text's `lines`, a list's `image_size` and a
//     slider's `width` are left out.
//
// The stored scene is never changed.

// LegacyCompactOp returns op as a client without surface.compact.v1 is
// sent it. It is op itself when nothing in it needs changing.
func LegacyCompactOp(op *Op) *Op {
	if op == nil {
		return nil
	}
	changed := false
	out := *op
	if op.Canvas != nil && needsCompactLegacy(op.Canvas.Root, 0) {
		c := *op.Canvas
		c.Root = legacyCompactRoot(op.Canvas.Root)
		out.Canvas, changed = &c, true
	}
	if op.Node != nil && needsCompactLegacy(op.Node, 0) {
		out.Node, changed = legacyCompactRoot(op.Node), true
	}
	if op.Widget != nil && needsCompactLegacy(op.Widget.Root, 0) {
		w := *op.Widget
		w.Root = legacyCompactRoot(op.Widget.Root)
		out.Widget, changed = &w, true
	}
	if len(op.Widgets) > 0 {
		var ws []*Widget
		for i, w := range op.Widgets {
			if w == nil || !needsCompactLegacy(w.Root, 0) {
				if ws != nil {
					ws[i] = w
				}
				continue
			}
			if ws == nil {
				ws = make([]*Widget, len(op.Widgets))
				copy(ws, op.Widgets[:i])
			}
			c := *w
			c.Root = legacyCompactRoot(w.Root)
			ws[i] = &c
		}
		if ws != nil {
			out.Widgets, changed = ws, true
		}
	}
	if !changed {
		return op
	}
	return &out
}

func needsCompactLegacy(n Node, depth int) bool {
	if n == nil || depth > 64 {
		return false
	}
	switch t, _ := n["type"].(string); t {
	case "action":
		if s, _ := n["style"].(string); s == ActionStyleLink {
			return true
		}
		for _, k := range []string{"size", "fill", "badge"} {
			if _, has := n[k]; has {
				return true
			}
		}
	case "stack":
		if _, has := n["wrap"]; has {
			return true
		}
	case "text":
		if _, has := n["lines"]; has {
			return true
		}
	case "list":
		if _, has := n["image_size"]; has {
			return true
		}
	case "slider":
		if _, has := n["width"]; has {
			return true
		}
	}
	for _, child := range asObjects(n["children"]) {
		if needsCompactLegacy(child, depth+1) {
			return true
		}
	}
	return false
}

// legacyCompactRoot returns a rewritten deep copy of root.
func legacyCompactRoot(root Node) Node {
	raw, err := json.Marshal(root)
	if err != nil {
		return root
	}
	var c Node
	if err := json.Unmarshal(raw, &c); err != nil {
		return root
	}
	legacyCompactNode(c, 0)
	return c
}

// legacyCompactNode rewrites n, a private copy, in place.
func legacyCompactNode(n Node, depth int) {
	if n == nil || depth > 64 {
		return
	}
	switch t, _ := n["type"].(string); t {
	case "action":
		if s, _ := n["style"].(string); s == ActionStyleLink {
			delete(n, "style")
		}
		if fill, has := n["fill"]; has {
			if fill == ActionFillSolid {
				n["on"] = true
			} else {
				delete(n, "on")
			}
		} else if s, _ := n["size"].(string); s == ActionSizeSmall {
			// The ring alone is not the usual round's filled state.
			delete(n, "on")
		}
		delete(n, "fill")
		delete(n, "size")
		delete(n, "badge")
	case "stack":
		delete(n, "wrap")
	case "text":
		delete(n, "lines")
	case "list":
		delete(n, "image_size")
	case "slider":
		delete(n, "width")
	}
	for _, child := range asObjects(n["children"]) {
		legacyCompactNode(child, depth+1)
	}
}
