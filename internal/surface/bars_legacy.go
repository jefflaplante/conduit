package surface

import "encoding/json"

// The bar additions (bars_nodes.go) for a client that did not declare
// surface.bars.v1: a list item's `bar` and a chart's `limit` are left out,
// and a stacked chart is one series, the total of each point. The stored
// scene is never changed.

// LegacyBarsOp returns op as a client without surface.bars.v1 is sent it.
// It is op itself when nothing in it needs changing.
func LegacyBarsOp(op *Op) *Op {
	return rewriteOp(op, needsBarsLegacy, legacyBarsNode)
}

func needsBarsLegacy(n Node) bool {
	switch t, _ := n["type"].(string); t {
	case "list":
		for _, it := range asObjects(n["items"]) {
			if _, has := it["bar"]; has {
				return true
			}
		}
	case "chart":
		_, stacked := n["stacked"]
		_, limit := n["limit"]
		return stacked || limit
	}
	return false
}

func legacyBarsNode(n Node) {
	switch t, _ := n["type"].(string); t {
	case "list":
		for _, it := range asObjects(n["items"]) {
			delete(it, "bar")
		}
	case "chart":
		stacked, _ := n["stacked"].(bool)
		delete(n, "stacked")
		delete(n, "limit")
		if !stacked {
			return
		}
		var total []interface{}
		var tone interface{}
		for _, s := range asObjects(n["series"]) {
			if tone == nil {
				tone = s["tone"]
			}
			for i, v := range asValues(s["values"]) {
				f, _ := asNumber(v)
				if i == len(total) {
					total = append(total, 0.0)
				}
				total[i] = total[i].(float64) + f
			}
		}
		one := map[string]interface{}{"values": total}
		if tone != nil {
			one["tone"] = tone
		}
		n["series"] = []interface{}{one}
	}
}

// rewriteOp returns op with fix applied to every node that needs it, in
// copies of the scenes it carries, or op itself when no node does.
func rewriteOp(op *Op, needs func(Node) bool, fix func(Node)) *Op {
	if op == nil {
		return nil
	}
	out, changed := *op, false
	if op.Canvas != nil {
		if root, ok := rewriteScene(op.Canvas.Root, needs, fix); ok {
			c := *op.Canvas
			c.Root = root
			out.Canvas, changed = &c, true
		}
	}
	if root, ok := rewriteScene(op.Node, needs, fix); ok {
		out.Node, changed = root, true
	}
	widget := func(w *Widget) (*Widget, bool) {
		if w == nil {
			return w, false
		}
		root, ok := rewriteScene(w.Root, needs, fix)
		if !ok {
			return w, false
		}
		c := *w
		c.Root = root
		return &c, true
	}
	if w, ok := widget(op.Widget); ok {
		out.Widget, changed = w, true
	}
	var ws []*Widget
	for i, w := range op.Widgets {
		if c, ok := widget(w); ok {
			if ws == nil {
				ws = append([]*Widget(nil), op.Widgets...)
			}
			ws[i] = c
		}
	}
	if ws != nil {
		out.Widgets, changed = ws, true
	}
	if !changed {
		return op
	}
	return &out
}

// rewriteScene returns a rewritten deep copy of root, and whether any node
// needed it.
func rewriteScene(root Node, needs func(Node) bool, fix func(Node)) (Node, bool) {
	if !anyNode(root, needs, 0) {
		return root, false
	}
	raw, err := json.Marshal(root)
	if err != nil {
		return root, false
	}
	var c Node
	if err := json.Unmarshal(raw, &c); err != nil {
		return root, false
	}
	var walk func(n Node, depth int)
	walk = func(n Node, depth int) {
		if n == nil || depth > 64 {
			return
		}
		fix(n)
		for _, k := range asObjects(n["children"]) {
			walk(k, depth+1)
		}
	}
	walk(c, 0)
	return c, true
}

func anyNode(n Node, is func(Node) bool, depth int) bool {
	if n == nil || depth > 64 {
		return false
	}
	if is(n) {
		return true
	}
	for _, k := range asObjects(n["children"]) {
		if anyNode(k, is, depth+1) {
			return true
		}
	}
	return false
}
