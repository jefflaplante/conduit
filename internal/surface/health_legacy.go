package surface

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"time"
)

// The health nodes (health_nodes.go) for a client that did not declare
// surface.health.v1. It is sent a copy of the scene made of nodes it has
// always known:
//
//   - `rings` becomes a grid of ring gauges, one per ring;
//   - `spans` becomes key and value pairs: each lane and its total time;
//   - a `chart` of kind "range" becomes a line chart of low, middle (when
//     given) and high;
//   - a chart's `reference` is left out.
//
// The stored scene is never changed.

// LegacyHealthOp returns op as a client without surface.health.v1 is sent
// it. It is op itself when nothing in it needs changing.
func LegacyHealthOp(op *Op) *Op {
	if op == nil {
		return nil
	}
	changed := false
	out := *op
	if op.Canvas != nil && needsHealthLegacy(op.Canvas.Root, 0) {
		c := *op.Canvas
		c.Root = legacyHealthRoot(op.Canvas.Root)
		out.Canvas, changed = &c, true
	}
	if op.Node != nil && needsHealthLegacy(op.Node, 0) {
		out.Node, changed = legacyHealthRoot(op.Node), true
	}
	if op.Widget != nil {
		if w := legacyHealthWidget(op.Widget); w != op.Widget {
			out.Widget, changed = w, true
		}
	}
	if len(op.Widgets) > 0 {
		ws := make([]*Widget, len(op.Widgets))
		differ := false
		for i, w := range op.Widgets {
			ws[i] = legacyHealthWidget(w)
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

func legacyHealthWidget(w *Widget) *Widget {
	if w == nil || !needsHealthLegacy(w.Root, 0) {
		return w
	}
	c := *w
	c.Root = legacyHealthRoot(w.Root)
	return &c
}

func needsHealthLegacy(n Node, depth int) bool {
	if n == nil || depth > 64 {
		return false
	}
	switch t, _ := n["type"].(string); t {
	case "rings", "spans":
		return true
	case "chart":
		if k, _ := n["kind"].(string); k == "range" {
			return true
		}
		if _, has := n["reference"]; has {
			return true
		}
	}
	for _, child := range asObjects(n["children"]) {
		if needsHealthLegacy(child, depth+1) {
			return true
		}
	}
	return false
}

// legacyHealthRoot returns a rewritten deep copy of root.
func legacyHealthRoot(root Node) Node {
	raw, err := json.Marshal(root)
	if err != nil {
		return root
	}
	var c Node
	if err := json.Unmarshal(raw, &c); err != nil {
		return root
	}
	return legacyHealthNode(c, 0)
}

// carried are the properties every node takes: they stay on the node that
// stands in for a rewritten one, so it keeps its place in the layout and
// its id for patches.
var carried = []string{"id", "tone", "href", "span", "grow", "width", "height", "place", "slot"}

func legacyHealthNode(n Node, depth int) Node {
	if n == nil || depth > 64 {
		return n
	}
	switch t, _ := n["type"].(string); t {
	case "rings":
		return legacyRings(n)
	case "spans":
		return legacySpans(n)
	case "chart":
		legacyChart(n)
	}
	if kids, ok := n["children"].([]interface{}); ok {
		for i, k := range kids {
			if child, ok := k.(map[string]interface{}); ok {
				kids[i] = legacyHealthNode(child, depth+1)
			}
		}
	}
	return n
}

func carry(from, to Node) Node {
	for _, k := range carried {
		if v, ok := from[k]; ok {
			to[k] = v
		}
	}
	return to
}

func legacyRings(n Node) Node {
	rings := asObjects(n["rings"])
	kids := make([]interface{}, 0, len(rings))
	for _, r := range rings {
		value, _ := asNumber(r["value"])
		goal, _ := asNumber(r["goal"])
		g := Node{"type": "gauge", "style": "ring", "label": r["label"], "value": value, "min": 0.0, "max": math.Max(goal, value)}
		if goal <= 0 && value <= 0 {
			g["max"] = 1.0
		}
		if u, ok := r["unit"].(string); ok && u != "" {
			g["unit"] = u
		}
		if t, ok := r["tone"].(string); ok {
			g["tone"] = t
		}
		kids = append(kids, g)
	}
	return carry(n, Node{"type": "grid", "columns": float64(len(kids)), "children": kids})
}

func legacySpans(n Node) Node {
	lanes := asObjects(n["lanes"])
	totals := map[string]time.Duration{}
	from, _ := time.Parse(time.RFC3339, fmt.Sprint(n["from"]))
	to, _ := time.Parse(time.RFC3339, fmt.Sprint(n["to"]))
	for _, sp := range asObjects(n["spans"]) {
		a, errA := time.Parse(time.RFC3339, fmt.Sprint(sp["from"]))
		b, errB := time.Parse(time.RFC3339, fmt.Sprint(sp["to"]))
		if errA != nil || errB != nil {
			continue
		}
		// Cut to the axis, as a client that draws them does.
		if a.Before(from) {
			a = from
		}
		if b.After(to) {
			b = to
		}
		if b.After(a) {
			lane, _ := sp["lane"].(string)
			totals[lane] += b.Sub(a)
		}
	}
	pairs := make([]interface{}, 0, len(lanes))
	for _, l := range lanes {
		id, _ := l["id"].(string)
		pair := map[string]interface{}{"k": l["label"], "v": spanTotal(totals[id])}
		if t, ok := l["tone"].(string); ok {
			pair["tone"] = t
		}
		pairs = append(pairs, pair)
	}
	return carry(n, Node{"type": "kv", "pairs": pairs})
}

// spanTotal writes a duration as "7 h 12 min", "45 min" or "0 min".
func spanTotal(d time.Duration) string {
	min := int(math.Round(d.Minutes()))
	if min < 60 {
		return strconv.Itoa(min) + " min"
	}
	if min%60 == 0 {
		return strconv.Itoa(min/60) + " h"
	}
	return fmt.Sprintf("%d h %d min", min/60, min%60)
}

// legacyChart rewrites a chart in place (it is a private copy).
func legacyChart(n Node) {
	delete(n, "reference")
	if k, _ := n["kind"].(string); k != "range" {
		return
	}
	n["kind"] = "line"
	series := asObjects(n["series"])
	out := make([]interface{}, 0, len(series)*3)
	for _, s := range series {
		name, _ := s["name"].(string)
		line := func(suffix string, values interface{}, tone interface{}) {
			l := map[string]interface{}{"values": values}
			switch {
			case name != "" && suffix != "":
				l["name"] = name + " " + suffix
			case name != "":
				l["name"] = name
			case suffix != "":
				l["name"] = suffix
			}
			if tone != nil {
				l["tone"] = tone
			}
			out = append(out, l)
		}
		line("low", s["low"], "muted")
		if v, ok := s["values"]; ok {
			line("", v, s["tone"])
		}
		line("high", s["high"], "muted")
	}
	n["series"] = out
}
