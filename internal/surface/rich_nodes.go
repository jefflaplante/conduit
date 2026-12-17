package surface

import (
	"fmt"
	"strings"
)

// The scene additions a page of tiles needs to read like a designed page
// (docs/rich-client.md, "Tile details, thumbnails and compact charts"):
//
//   - on a home tile a plugin draws: `detail`, a short line at the right
//     of the tile's header ("2 rooms", "today"), and `column`, the column
//     of a wide page of that plugin's tiles the tile stacks in;
//   - on a `list` item: `image` (a thumbnail before the title), `lead` (a
//     short text before the title: a time) and `value` with
//     `value_detail` (a figure at the right over a quieter line);
//   - on `action`: `sheet` {view, args}, a button that opens one of the
//     plugin's sheets, as a list row's `sheet` does (list_sheet.go);
//   - on `text`: `style` "chip", a small boxed label;
//   - on `icon`: the names of ActionIcons (a speaker) and RichIcons (a
//     flame, a dumbbell) beside the weather. A `metric`, a kv pair and a
//     list item take the same names as their `icon`;
//   - `tone` drawn on a `metric`'s value and on an `icon`, and a list
//     item's `tone` drawn on that row's icon and `value`;
//   - on `gauge`: `center` {value, label}, the text inside a ring;
//   - on `chart`: `kind` "dots", a series' own `kind`, `highlight` (the
//     one point drawn in the series' tone, the others quieter), and
//     `axis` and `legend` set false to leave them out.
//
// A client says it draws them by declaring surface.rich.v1. The others
// are sent a form made of what they already know (rich_legacy.go). The
// stored scene is never changed.
//
// A node's `tone` was always accepted on every node; clients with
// surface.rich.v1 also draw it on a `progress` bar.

const (
	// TextStyleChip is the `style` of a text node drawn as a small boxed
	// label.
	TextStyleChip = "chip"
	// ChartKindDots is the chart and series `kind` drawn as one dot per
	// point.
	ChartKindDots = "dots"
	// MaxWidgetDetail bounds a tile's header detail, in characters.
	MaxWidgetDetail = 40
	// maxListLead and maxListValue bound a row's `lead`, `value` and
	// `value_detail`, in characters: they are columns, not prose.
	maxListLead  = 16
	maxListValue = 24
)

// RichIcons are the symbols of a day's food and training: what a row or a
// reading is about, at a glance.
var RichIcons = []string{
	"flame", "fork", "drop", "cup", "pill", "scale", "target", "calendar",
	"dumbbell", "trophy", "timer", "chart-up", "bolt", "leaf",
}

// IconNames are the names an icon takes wherever a scene has one: the
// `icon` node, and the `icon` of a metric, a kv pair and (beside
// ListIcons) a list item. They are the weather symbols, the symbols of an
// action button and RichIcons. One set, so a name that works in one place
// works in the others.
var IconNames = append(append(append([]string{}, WeatherIcons...), ActionIcons...), RichIcons...)

// ListItemIcons are the names a list item's `icon` takes: ListIcons and
// IconNames.
var ListItemIcons = append(append([]string{}, ListIcons...), IconNames...)

// listImageProp is a list item's `image`: a picture named like an image
// node's, stored by the gateway, drawn as the row's thumbnail.
var listImageProp = object(false, map[string]propSpec{
	"path":       str(false),
	"url":        str(false),
	"alt":        str(false),
	"media":      str(false),
	"media_type": str(false),
	"w":          num(false),
	"h":          num(false),
})

// gaugeCenterProp is a gauge's `center`.
var gaugeCenterProp = object(false, map[string]propSpec{
	"value": str(true),
	"label": str(false),
})

// seriesKinds are the kinds one series of a chart may be drawn as.
var seriesKinds = []string{"line", "area", "bar", ChartKindDots}

// validateRichItem checks the columns of one list item.
func validateRichItem(it map[string]interface{}, ipath string) error {
	for k, limit := range map[string]int{"lead": maxListLead, "value": maxListValue, "value_detail": maxListValue} {
		if s, ok := it[k].(string); ok && len([]rune(s)) > limit {
			return verr(ipath+"."+k, "is longer than %d characters: it is a short column beside the title", limit)
		}
	}
	if _, has := it["value_detail"]; has {
		if s, _ := it["value"].(string); s == "" {
			return verr(ipath+".value_detail", "goes under a `value`: give that too")
		}
	}
	return nil
}

// validateActionSheet checks an action node that opens a sheet: it does
// that and nothing else.
func validateActionSheet(n Node, path string) error {
	if _, has := n["sheet"]; !has {
		return nil
	}
	for _, k := range []string{"plugin", "mqtt", "form", "confirm"} {
		if _, clash := n[k]; clash {
			return verr(path+"."+k, "may not be given with `sheet`: the button only opens the sheet")
		}
	}
	return nil
}

// validateActionImage checks an action node drawn as a picture: the
// picture is its shape, so it takes no `style`.
func validateActionImage(n Node, path string) error {
	if _, has := n["image"]; !has {
		return nil
	}
	if _, clash := n["style"]; clash {
		return verr(path+".style", "may not be given with `image`: the picture is the button's shape")
	}
	return nil
}

// validateRichChart checks a chart's `highlight` and series kinds.
func validateRichChart(n Node, path string) error {
	kind, _ := n["kind"].(string)
	longest := 0
	for i, s := range asObjects(n["series"]) {
		if _, has := s["kind"]; has && kind == "range" {
			return verr(fmt.Sprintf("%s.series[%d].kind", path, i), `is not for a chart of kind "range"`)
		}
		if vals, _ := s["values"].([]interface{}); len(vals) > longest {
			longest = len(vals)
		}
	}
	if h, ok := asNumber(n["highlight"]); ok && longest > 0 && int(h) >= longest {
		return verr(path+".highlight", "is %d, but the longest series has %d values (the first is 0)", int(h), longest)
	}
	return nil
}

// ActionSheet is the sheet the action node actionID under root opens. ok
// is false when there is no such node, it opens none, or nodes sharing
// the id disagree.
func ActionSheet(root Node, actionID string) (ListSheet, bool) {
	var out ListSheet
	found, mixed := false, false
	walkActionSheets(root, func(n Node, _ string) {
		if id, _ := n["action_id"].(string); id != actionID {
			return
		}
		obj, _ := n["sheet"].(map[string]interface{})
		view, _ := obj["view"].(string)
		args, _ := obj["args"].(map[string]interface{})
		s := ListSheet{View: view, Args: args}
		if found && PluginSheetID("p", s.View, s.Args) != PluginSheetID("p", out.View, out.Args) {
			mixed = true
		}
		out, found = s, true
	})
	return out, found && !mixed && out.View != ""
}

// walkActionSheets calls fn for every action node under root that opens a
// sheet.
func walkActionSheets(root Node, fn func(n Node, path string)) {
	var walk func(n Node, path string, depth int)
	walk = func(n Node, path string, depth int) {
		if n == nil || depth > 64 {
			return
		}
		if t, _ := n["type"].(string); t == "action" {
			if _, ok := n["sheet"].(map[string]interface{}); ok {
				fn(n, path)
			}
		}
		kids, _ := n["children"].([]interface{})
		for i, k := range kids {
			if child, ok := k.(map[string]interface{}); ok {
				walk(child, fmt.Sprintf("%s.children[%d]", path, i), depth+1)
			}
		}
	}
	walk(root, "root", 0)
}

// actionSheetViews names every sheet view a button under root opens.
func actionSheetViews(root Node) []ListPluginTool {
	var out []ListPluginTool
	walkActionSheets(root, func(n Node, path string) {
		obj, _ := n["sheet"].(map[string]interface{})
		view, _ := obj["view"].(string)
		out = append(out, ListPluginTool{Path: path + ".sheet", Tool: view})
	})
	return out
}

// CleanWidgetDetail is a tile's header detail as it is stored: one line,
// trimmed, at most MaxWidgetDetail characters.
func CleanWidgetDetail(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > MaxWidgetDetail {
		s = strings.TrimSpace(string(r[:MaxWidgetDetail]))
	}
	return s
}

// CleanWidgetColumn is a tile's column hint as it is stored: 1 to
// MaxHomeSpan, or 0 (none) for anything else.
func CleanWidgetColumn(n int) int {
	if n < 1 || n > MaxHomeSpan {
		return 0
	}
	return n
}
