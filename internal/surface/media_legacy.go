package surface

import (
	"encoding/json"
	"strconv"
)

// The media additions (media_nodes.go) for a client that did not declare
// surface.media.v1. It is sent a copy of the scene made of nodes it has
// always known:
//
//   - a `slider` becomes a row of a minus button, the label with the
//     value, and a plus button. Each button carries the slider's plugin
//     call with a fixed value, a twentieth of the range (in whole steps,
//     at least one) below or above the slider's, inside its range. Their
//     action ids are <slider id>.minus and <slider id>.plus, which the
//     gateway answers from the stored slider (SliderStepCall);
//   - a progress node's `playhead` is left out: the bar stands still;
//   - an action's `icon` is left out, and so is `style: "round"` with its
//     `on`: a plain button with the label.
//
// The stored scene is never changed.

// LegacyMediaOp returns op as a client without surface.media.v1 is sent
// it. It is op itself when nothing in it needs changing.
func LegacyMediaOp(op *Op) *Op {
	if op == nil {
		return nil
	}
	changed := false
	out := *op
	if op.Canvas != nil && needsMediaLegacy(op.Canvas.Root, 0) {
		c := *op.Canvas
		c.Root = legacyMediaRoot(op.Canvas.Root)
		out.Canvas, changed = &c, true
	}
	if op.Node != nil && needsMediaLegacy(op.Node, 0) {
		out.Node, changed = legacyMediaRoot(op.Node), true
	}
	if op.Widget != nil {
		if w := legacyMediaWidget(op.Widget); w != op.Widget {
			out.Widget, changed = w, true
		}
	}
	if len(op.Widgets) > 0 {
		ws := make([]*Widget, len(op.Widgets))
		differ := false
		for i, w := range op.Widgets {
			ws[i] = legacyMediaWidget(w)
			if ws[i] != w {
				differ = true
			}
		}
		if differ {
			out.Widgets, changed = ws, true
		}
	}
	if !changed {
		return op
	}
	return &out
}

func legacyMediaWidget(w *Widget) *Widget {
	if w == nil || !needsMediaLegacy(w.Root, 0) {
		return w
	}
	c := *w
	c.Root = legacyMediaRoot(w.Root)
	return &c
}

func needsMediaLegacy(n Node, depth int) bool {
	if n == nil || depth > 64 {
		return false
	}
	switch t, _ := n["type"].(string); t {
	case "slider":
		return true
	case "progress":
		if _, has := n["playhead"]; has {
			return true
		}
	case "action":
		if _, has := n["icon"]; has {
			return true
		}
		if s, _ := n["style"].(string); s == ActionStyleRound {
			return true
		}
	}
	for _, child := range asObjects(n["children"]) {
		if needsMediaLegacy(child, depth+1) {
			return true
		}
	}
	return false
}

// legacyMediaRoot returns a copy of root in the legacy form.
func legacyMediaRoot(root Node) Node {
	raw, err := json.Marshal(root)
	if err != nil {
		return root
	}
	var c Node
	if err := json.Unmarshal(raw, &c); err != nil {
		return root
	}
	return legacyMediaNode(c, 0)
}

// legacyMediaNode rewrites n (a private copy) and returns what stands in
// its place.
func legacyMediaNode(n Node, depth int) Node {
	if n == nil || depth > 64 {
		return n
	}
	switch t, _ := n["type"].(string); t {
	case "slider":
		return sliderAsButtons(n)
	case "progress":
		delete(n, "playhead")
	case "action":
		delete(n, "icon")
		if s, _ := n["style"].(string); s == ActionStyleRound {
			delete(n, "style")
			delete(n, "on")
		}
	}
	if kids, ok := n["children"].([]interface{}); ok {
		for i, k := range kids {
			if child, ok := k.(map[string]interface{}); ok {
				kids[i] = map[string]interface{}(legacyMediaNode(child, depth+1))
			}
		}
	}
	return n
}

// sliderAsButtons is the legacy form of one slider. The row keeps the
// slider's id and the properties every node takes, so a patch by id still
// finds it.
func sliderAsButtons(n Node) Node {
	s, ok := sliderOf(n)
	if !ok {
		return Node{"type": "spacer"}
	}
	lo, hi := s.legacyValues()
	button := func(suffix, label string, v float64) map[string]interface{} {
		return map[string]interface{}{
			"type": "action", "action_id": s.ID + suffix, "label": label,
			"plugin": map[string]interface{}{"tool": s.Plugin.Tool, "args": s.Args(v)},
		}
	}
	value := strconv.FormatFloat(s.Value, 'f', -1, 64)
	if s.Label != "" {
		value = s.Label + " " + value
	}
	out := Node{"type": "stack", "axis": "h", "gap": float64(8), "align": "center", "children": []interface{}{
		button(SliderMinusSuffix, "−", lo),
		map[string]interface{}{"type": "text", "value": value, "grow": float64(1)},
		button(SliderPlusSuffix, "+", hi),
	}}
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
