package surface

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Sheets (docs/plugins.md, "Sheets"): a row of a plugin's tile can open
// another view of the same plugin, drawn with the row's arguments, over the
// home screen:
//
//	{"id": "gifts", "title": "Gifts", "icon": "folder",
//	 "sheet": {"view": "collection", "args": {"name": "gifts"}}}
//
// The gateway runs the view when the user opens the row and keeps the scene
// as a widget of its own, the sheet, for as long as a client has it open.
// A sheet's id is plugin.<plugin>.<view>.<key>, the key made from the
// arguments, so it is a plugin tile in everything but where it is shown:
// only the gateway's plugin drawer writes it, its rows call the plugin's
// tools, and it is drawn again when a call changes its view. It is never
// part of the home screen: it is sent only to the clients that opened it,
// is not saved, and no snapshot the hub gives out holds it.
//
// An item's `input_text` is what the field of an action's `input` starts
// with for that row, when the row's title is not the text to edit.

// SheetMaxOpen is the most sheets kept open at once, over all clients.
const SheetMaxOpen = 4

// pluginSheetKeyRe is the last part of a sheet's id.
var pluginSheetKeyRe = regexp.MustCompile(`^[0-9a-f]{12}$`)

// ListSheet is the sheet a row opens.
type ListSheet struct {
	View string
	Args map[string]interface{}
}

// PluginSheetID is the id of the sheet a plugin's view makes with args.
// The same view and arguments always give the same id.
func PluginSheetID(plugin, view string, args map[string]interface{}) string {
	if args == nil {
		args = map[string]interface{}{}
	}
	raw, _ := json.Marshal(args) // map keys are written in order
	sum := sha256.Sum256(raw)
	return PluginTilePrefix + plugin + "." + view + "." + hex.EncodeToString(sum[:])[:12]
}

// ParsePluginSheetID splits a sheet's id.
func ParsePluginSheetID(id string) (plugin, view, key string, ok bool) {
	rest, found := strings.CutPrefix(id, PluginTilePrefix)
	if !found {
		return "", "", "", false
	}
	parts := strings.Split(rest, ".")
	if len(parts) != 3 || !pluginWordRe.MatchString(parts[0]) || !pluginWordRe.MatchString(parts[1]) ||
		!pluginSheetKeyRe.MatchString(parts[2]) {
		return "", "", "", false
	}
	return parts[0], parts[1], parts[2], true
}

// IsPluginSheet reports whether id is a sheet's.
func IsPluginSheet(id string) bool {
	_, _, _, ok := ParsePluginSheetID(id)
	return ok
}

// validateListSheet checks an item's `sheet`.
func validateListSheet(val interface{}, path string) error {
	obj, ok := val.(map[string]interface{})
	if !ok {
		return verr(path, `must be an object {"view": ..., "args": {...}}`)
	}
	for k := range obj {
		if k != "view" && k != "args" {
			return verr(path+"."+k, "unknown field (allowed: view, args)")
		}
	}
	view, _ := obj["view"].(string)
	if !pluginWordRe.MatchString(view) {
		return verr(path+".view", "must be the name of one of the plugin's sheet views (lower-case letters, digits and _)")
	}
	raw, present := obj["args"]
	if !present {
		return nil
	}
	if err := validatePluginArgs(raw, path+".args"); err != nil {
		return err
	}
	args, _ := raw.(map[string]interface{})
	for k, v := range args {
		if s, ok := v.(string); ok && strings.Contains(s, "{{") {
			return verr(path+".args."+k, "may not use a template: a sheet's arguments are fixed")
		}
	}
	return nil
}

// validateListInputText checks an item's `input_text`.
func validateListInputText(val interface{}, path string) error {
	s, ok := val.(string)
	if !ok || s == "" || len([]rune(s)) > ListMaxInput {
		return verr(path, "must be a string of 1 to %d characters", ListMaxInput)
	}
	return nil
}

// ListItemSheet is the sheet the row itemID of the list nodeID under root
// opens. ok is false when there is no such row or it opens none.
func ListItemSheet(root Node, nodeID, itemID string) (ListSheet, bool) {
	list, ok := findList(root, nodeID, 0)
	if !ok {
		return ListSheet{}, false
	}
	items, _ := list["items"].([]interface{})
	for _, raw := range items {
		it, _ := raw.(map[string]interface{})
		if id, _ := it["id"].(string); id != itemID {
			continue
		}
		obj, ok := it["sheet"].(map[string]interface{})
		if !ok {
			return ListSheet{}, false
		}
		view, _ := obj["view"].(string)
		args, _ := obj["args"].(map[string]interface{})
		return ListSheet{View: view, Args: args}, view != ""
	}
	return ListSheet{}, false
}

// walkListItems calls fn for every item of every list under root.
func walkListItems(root Node, fn func(it map[string]interface{}, path string)) {
	var walk func(n Node, path string, depth int)
	walk = func(n Node, path string, depth int) {
		if n == nil || depth > 64 {
			return
		}
		if t, _ := n["type"].(string); t == "list" {
			items, _ := n["items"].([]interface{})
			for i, raw := range items {
				if it, ok := raw.(map[string]interface{}); ok {
					fn(it, fmt.Sprintf("%s.items[%d]", path, i))
				}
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

// ListSheetViews names every sheet view a row or a button under root
// opens.
func ListSheetViews(root Node) []ListPluginTool {
	out := actionSheetViews(root)
	walkListItems(root, func(it map[string]interface{}, path string) {
		if obj, ok := it["sheet"].(map[string]interface{}); ok {
			view, _ := obj["view"].(string)
			out = append(out, ListPluginTool{Path: path + ".sheet", Tool: view})
		}
	})
	return out
}

// withoutSheets is a snapshot without the sheets: what the home screen is.
func withoutSheets(op *Op) *Op {
	if op == nil || op.Op != OpSnapshot {
		return op
	}
	has := false
	for _, w := range op.Widgets {
		if w != nil && IsPluginSheet(w.ID) {
			has = true
			break
		}
	}
	if !has {
		return op
	}
	out := *op
	out.Widgets = nil
	for _, w := range op.Widgets {
		if w == nil || !IsPluginSheet(w.ID) {
			out.Widgets = append(out.Widgets, w)
		}
	}
	return &out
}
