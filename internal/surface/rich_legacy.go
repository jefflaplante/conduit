package surface

import (
	"encoding/json"
	"strings"
)

// The rich additions (rich_nodes.go) for a client that did not declare
// surface.rich.v1. It is sent a copy of the scene made of what it has
// always known:
//
//   - a tile's `detail` and `column` are left out;
//   - a list item's `image` is left out; its `value` and `value_detail`
//     become its `meta` ("1,240 kcal · 42 g P"), or join the subtitle when
//     the row has a meta already; its `lead` becomes the `meta` when that
//     is still free, and otherwise starts the subtitle;
//   - an action that opens a `sheet` becomes a list row that opens the
//     same sheet; buttons side by side become rows of one list;
//   - a text of style "chip" is drawn as a label;
//   - an icon that is not a weather symbol is left out, and so is the
//     `icon` of a metric or a kv pair that is not one, and the `icon` of a
//     list item that is not one of ListIcons. A `tone` was always
//     accepted, so it is sent as it is and such a client ignores it;
//   - a gauge's `center` is left out; a gauge without a label is labelled
//     with it;
//   - a chart of kind "dots" becomes a line chart, and a series' `kind`,
//     `highlight`, `axis` and `legend` are left out.
//
// The stored scene is never changed.

// legacySheetListPrefix starts the id of the list a row of sheet buttons
// becomes. A client opens its rows by item id, which is the button's
// action id (gateway/plugin_sheets.go).
const legacySheetListPrefix = "sheets."

// LegacyRichOp returns op as a client without surface.rich.v1 is sent it.
// It is op itself when nothing in it needs changing.
func LegacyRichOp(op *Op) *Op {
	if op == nil {
		return nil
	}
	changed := false
	out := *op
	if op.Canvas != nil && needsRichLegacy(op.Canvas.Root, 0) {
		c := *op.Canvas
		c.Root = legacyRichRoot(op.Canvas.Root)
		out.Canvas, changed = &c, true
	}
	if op.Node != nil && needsRichLegacy(op.Node, 0) {
		out.Node, changed = legacyRichRoot(op.Node), true
	}
	if op.Widget != nil {
		if w := legacyRichWidget(op.Widget); w != op.Widget {
			out.Widget, changed = w, true
		}
	}
	if len(op.Widgets) > 0 {
		ws := make([]*Widget, len(op.Widgets))
		differ := false
		for i, w := range op.Widgets {
			ws[i] = legacyRichWidget(w)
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

func legacyRichWidget(w *Widget) *Widget {
	if w == nil {
		return w
	}
	scene := needsRichLegacy(w.Root, 0)
	if !scene && w.Detail == "" && w.Column == 0 {
		return w
	}
	c := *w
	c.Detail, c.Column = "", 0
	if scene {
		c.Root = legacyRichRoot(w.Root)
	}
	return &c
}

func needsRichLegacy(n Node, depth int) bool {
	if n == nil || depth > 64 {
		return false
	}
	switch t, _ := n["type"].(string); t {
	case "list":
		for _, it := range asObjects(n["items"]) {
			for _, k := range []string{"image", "lead", "value", "value_detail"} {
				if _, has := it[k]; has {
					return true
				}
			}
			if richOnlyIcon(it, ListIcons) {
				return true
			}
		}
	case "metric":
		if richOnlyIcon(n, WeatherIcons) {
			return true
		}
	case "kv":
		for _, pair := range asObjects(n["pairs"]) {
			if richOnlyIcon(pair, WeatherIcons) {
				return true
			}
		}
	case "action":
		if _, has := n["sheet"]; has {
			return true
		}
		if _, has := n["image"]; has {
			return true
		}
	case "text":
		if s, _ := n["style"].(string); s == TextStyleChip {
			return true
		}
	case "icon":
		if name, _ := n["name"].(string); !contains(WeatherIcons, name) {
			return true
		}
	case "gauge":
		if _, has := n["center"]; has {
			return true
		}
	case "chart":
		if k, _ := n["kind"].(string); k == ChartKindDots {
			return true
		}
		for _, k := range []string{"highlight", "axis", "legend"} {
			if _, has := n[k]; has {
				return true
			}
		}
		for _, s := range asObjects(n["series"]) {
			if _, has := s["kind"]; has {
				return true
			}
		}
	}
	for _, child := range asObjects(n["children"]) {
		if needsRichLegacy(child, depth+1) {
			return true
		}
	}
	return false
}

// richOnlyIcon reports whether obj has an `icon` that is not one of known,
// the names its place took before surface.rich.v1.
func richOnlyIcon(obj map[string]interface{}, known []string) bool {
	name, ok := obj["icon"].(string)
	return ok && !contains(known, name)
}

// legacyRichRoot returns a rewritten deep copy of root.
func legacyRichRoot(root Node) Node {
	raw, err := json.Marshal(root)
	if err != nil {
		return root
	}
	var c Node
	if err := json.Unmarshal(raw, &c); err != nil {
		return root
	}
	out := legacyRichNode(c, 0)
	if out == nil {
		return carry(c, Node{"type": "spacer"})
	}
	return out
}

// legacyRichNode rewrites n (a private copy) and returns what stands in
// its place, nil for a node that is left out.
func legacyRichNode(n Node, depth int) Node {
	if n == nil || depth > 64 {
		return n
	}
	switch t, _ := n["type"].(string); t {
	case "list":
		for _, it := range asObjects(n["items"]) {
			legacyRichItem(it)
		}
	case "metric":
		if richOnlyIcon(n, WeatherIcons) {
			delete(n, "icon")
		}
	case "kv":
		for _, pair := range asObjects(n["pairs"]) {
			if richOnlyIcon(pair, WeatherIcons) {
				delete(pair, "icon")
			}
		}
	case "action":
		// A button drawn as a picture becomes a plain button: its label
		// says what it is.
		delete(n, "image")
		if _, has := n["sheet"]; has {
			return sheetButtonsAsList([]Node{n})
		}
	case "text":
		if s, _ := n["style"].(string); s == TextStyleChip {
			n["style"] = "label"
		}
	case "icon":
		if name, _ := n["name"].(string); !contains(WeatherIcons, name) {
			return nil
		}
	case "gauge":
		if c, ok := n["center"].(map[string]interface{}); ok {
			delete(n, "center")
			if l, _ := n["label"].(string); l == "" {
				value, _ := c["value"].(string)
				label, _ := c["label"].(string)
				if text := strings.TrimSpace(value + " " + label); text != "" {
					n["label"] = text
				}
			}
		}
	case "chart":
		if k, _ := n["kind"].(string); k == ChartKindDots {
			n["kind"] = "line"
		}
		for _, k := range []string{"highlight", "axis", "legend"} {
			delete(n, k)
		}
		for _, s := range asObjects(n["series"]) {
			delete(s, "kind")
		}
	}
	kids, ok := n["children"].([]interface{})
	if !ok {
		return n
	}
	kept := make([]interface{}, 0, len(kids))
	var run []Node // sheet buttons side by side, not yet written
	flush := func() {
		if len(run) > 0 {
			kept = append(kept, map[string]interface{}(sheetButtonsAsList(run)))
			run = nil
		}
	}
	for _, k := range kids {
		child, ok := k.(map[string]interface{})
		if !ok {
			flush()
			kept = append(kept, k)
			continue
		}
		if t, _ := child["type"].(string); t == "action" {
			if _, has := child["sheet"]; has {
				run = append(run, child)
				continue
			}
		}
		flush()
		if rep := legacyRichNode(child, depth+1); rep != nil {
			kept = append(kept, map[string]interface{}(rep))
		}
	}
	flush()
	n["children"] = kept
	return n
}

// legacyRichItem folds a row's columns into the fields every list client
// draws.
func legacyRichItem(it map[string]interface{}) {
	delete(it, "image")
	if richOnlyIcon(it, ListIcons) {
		delete(it, "icon")
	}
	text := func(k string) string {
		s, _ := it[k].(string)
		delete(it, k)
		return strings.TrimSpace(s)
	}
	lead := text("lead")
	value := text("value")
	if d := text("value_detail"); d != "" && value != "" {
		value += " · " + d
	}
	// before puts s at the start of the subtitle, after at its end.
	join := func(s string, before bool) {
		sub, _ := it["subtitle"].(string)
		switch {
		case sub == "":
			it["subtitle"] = s
		case before:
			it["subtitle"] = s + " · " + sub
		default:
			it["subtitle"] = sub + " · " + s
		}
	}
	meta, _ := it["meta"].(string)
	if value != "" {
		if meta == "" {
			it["meta"], meta = value, value
		} else {
			join(value, false)
		}
	}
	if lead != "" {
		if meta == "" {
			it["meta"] = lead
		} else {
			join(lead, true)
		}
	}
}

// sheetButtonsAsList is the legacy form of one or more buttons that open
// sheets: a list with a row for each. The list keeps the first button's
// place in the layout; a row's id is its button's action id.
func sheetButtonsAsList(buttons []Node) Node {
	items := make([]interface{}, 0, len(buttons))
	for _, b := range buttons {
		row := map[string]interface{}{"id": b["action_id"], "title": b["label"], "sheet": b["sheet"]}
		if t, ok := b["tone"].(string); ok {
			row["tone"] = t
		}
		items = append(items, row)
	}
	first := buttons[0]
	out := Node{"type": "list", "items": items}
	for _, k := range carried {
		if k == "id" || k == "tone" || k == "href" {
			continue
		}
		if v, ok := first[k]; ok && len(buttons) == 1 {
			out[k] = v
		}
	}
	id, _ := first["action_id"].(string)
	if id = legacySheetListPrefix + id; len(id) > 64 {
		id = id[:64]
	}
	out["id"] = id
	return out
}

// LegacySheetRow is the sheet behind the row itemID of the list nodeID as
// a client without surface.rich.v1 was sent it: the list a button that
// opens a sheet became. The stored scene holds the button, so the row is
// found by the button's action id.
func LegacySheetRow(root Node, nodeID, itemID string) (ListSheet, bool) {
	if !strings.HasPrefix(nodeID, legacySheetListPrefix) {
		return ListSheet{}, false
	}
	return ActionSheet(root, itemID)
}
