package surface

import (
	"fmt"
	"regexp"
	"strings"
)

// Plugin tiles and the `plugin` list action handler (docs/plugins.md).
//
// A plugin tile is a home tile the gateway draws itself from a plugin's
// view: its id is plugin.<plugin>.<view>, and only the gateway's plugin
// drawer writes it (Op.PluginDraw). The agent cannot put, patch or remove
// one, and the owner cannot share one with members.
//
// In such a tile, and only there, a list action may name the handler
//
//	"plugin": {"tool": "complete", "args": {"id": "{{item.ref}}"}}
//
// which calls that tool of the tile's own plugin, with no agent turn. Its
// string arguments may use {{item.id}}, {{item.ref}} and {{op_id}} like an
// mqtt binding. A plugin tile's actions are `local` or `plugin`: a plugin
// never reaches MQTT, a chain or the agent through a swipe.

// PluginTilePrefix starts the id of every plugin tile.
const PluginTilePrefix = "plugin."

const (
	// maxListPluginArgs bounds a plugin action's arguments, and
	// maxListPluginArgLen one string argument.
	maxListPluginArgs   = 16
	maxListPluginArgLen = 1000
)

// pluginWordRe is a plugin, tool or view name as the plugin protocol
// allows it (internal/config/plugins.go).
var pluginWordRe = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)

// PluginTileID is the home tile id of a plugin's view.
func PluginTileID(plugin, view string) string {
	return PluginTilePrefix + plugin + "." + view
}

// ParsePluginTileID splits a plugin tile id into plugin and view. A sheet's
// id (plugin.<plugin>.<view>.<key>) is one too.
func ParsePluginTileID(id string) (plugin, view string, ok bool) {
	rest, found := strings.CutPrefix(id, PluginTilePrefix)
	if !found {
		return "", "", false
	}
	plugin, view, ok = strings.Cut(rest, ".")
	if ok && strings.Contains(view, ".") {
		// A sheet of the plugin's (list_sheet.go) is its tile too.
		plugin, view, _, ok = ParsePluginSheetID(id)
		return plugin, view, ok
	}
	if !ok || !pluginWordRe.MatchString(plugin) || !pluginWordRe.MatchString(view) {
		return "", "", false
	}
	return plugin, view, true
}

// IsPluginTile reports whether id is in the plugin tiles' reserved range.
func IsPluginTile(id string) bool { return strings.HasPrefix(id, PluginTilePrefix) }

// ListPluginCall is a list action's `plugin` handler, with its templates
// as written.
type ListPluginCall struct {
	Tool string
	Args map[string]interface{}
}

// validateListPlugin checks a list action's `plugin`.
func validateListPlugin(val interface{}, path string) error {
	obj, ok := val.(map[string]interface{})
	if !ok {
		return verr(path, `must be an object {"tool": ..., "args": {...}}`)
	}
	for k := range obj {
		if k != "tool" && k != "args" {
			return verr(path+"."+k, "unknown field (allowed: tool, args)")
		}
	}
	tool, _ := obj["tool"].(string)
	if !pluginWordRe.MatchString(tool) {
		return verr(path+".tool", "must be the name of one of the plugin's tools (lower-case letters, digits and _)")
	}
	raw, present := obj["args"]
	if !present {
		return nil
	}
	return validatePluginArgs(raw, path+".args")
}

// validatePluginArgs checks the arguments of a plugin call: up to
// maxListPluginArgs of them, each a string (which may carry the row
// templates), a number, true, false or null.
func validatePluginArgs(raw interface{}, path string) error {
	args, ok := raw.(map[string]interface{})
	if !ok {
		return verr(path, "must be an object")
	}
	if len(args) > maxListPluginArgs {
		return verr(path, "has %d arguments, at most %d", len(args), maxListPluginArgs)
	}
	for k, v := range args {
		apath := path + "." + k
		if !pluginWordRe.MatchString(k) {
			return verr(apath, "is not an argument name (lower-case letters, digits and _)")
		}
		switch x := v.(type) {
		case string:
			if len(x) > maxListPluginArgLen {
				return verr(apath, "is longer than %d bytes", maxListPluginArgLen)
			}
			if _, err := pluginTemplateRefs(x); err != nil {
				return verr(apath, "%s", err.Error())
			}
		case bool, nil:
		default:
			if _, ok := asNumber(v); !ok {
				return verr(apath, "must be a string, number, true, false or null")
			}
		}
	}
	return nil
}

// pluginTemplateRefs is listTemplateRefs for a plugin argument, which may
// also carry the user's typed text ({{input.text}}, list_input.go).
func pluginTemplateRefs(s string) ([]string, error) {
	var out []string
	for {
		start := strings.Index(s, "{{")
		if start < 0 {
			return out, nil
		}
		end := strings.Index(s[start:], "}}")
		if end < 0 {
			return nil, fmt.Errorf("has {{ with no closing }}")
		}
		name := s[start+2 : start+end]
		field, isForm := strings.CutPrefix(name, formVarPrefix)
		switch {
		case name == ListInputVar, name == FlapAlignVar, contains(ListTemplateVars, name):
		case isForm && pluginWordRe.MatchString(field):
			// Checked against the action's `form` by validateFormUse.
		default:
			return nil, fmt.Errorf("uses {{%s}}: only {{item.id}}, {{item.ref}}, {{op_id}}, {{input.text}} and a form's {{form.<name>}} are filled in, written exactly so", clipTemplateName(name))
		}
		out = append(out, name)
		s = s[start+end+2:]
	}
}

// listActionPlugin returns the plugin handler of a validated list action,
// or nil.
func listActionPlugin(a map[string]interface{}) *ListPluginCall {
	obj, ok := a["plugin"].(map[string]interface{})
	if !ok {
		return nil
	}
	tool, _ := obj["tool"].(string)
	if tool == "" {
		return nil
	}
	args, _ := obj["args"].(map[string]interface{})
	return &ListPluginCall{Tool: tool, Args: args}
}

// usesRef reports whether the call's arguments name {{item.ref}}.
func (c *ListPluginCall) usesRef() bool {
	for _, v := range c.Args {
		if s, ok := v.(string); ok && strings.Contains(s, "{{item.ref}}") {
			return true
		}
	}
	return false
}

// ExpandListPlugin is a plugin action's arguments for one row, with the
// templates filled in; input is the user's typed text, already cleaned. It fails when a value is not id-like or the row has
// no ref and an argument uses one.
func ExpandListPlugin(c ListPluginCall, itemID, ref, opID, input string, form map[string]string) (map[string]interface{}, error) {
	if !ValidID(itemID) {
		return nil, fmt.Errorf("item id is not an id")
	}
	if ref != "" && !ValidListRef(ref) {
		return nil, fmt.Errorf("item ref is not a ref")
	}
	if ref == "" && c.usesRef() {
		return nil, fmt.Errorf("the row has no ref")
	}
	// One pass: typed text that looks like a template stays text.
	return expandArgs(c.Args, form, "item.id", itemID, "item.ref", ref, "op_id", opID, ListInputVar, input), nil
}

// ListPluginTool is one list action that calls a plugin tool.
type ListPluginTool struct {
	Path string // "root.children[0].actions[2].plugin"
	Tool string
}

// ListPluginTools returns every plugin tool something under root calls: a
// list action, a list's compose line, an action node.
func ListPluginTools(root Node) []ListPluginTool {
	var out []ListPluginTool
	walkListActions(root, func(a map[string]interface{}, path string) {
		if c := listActionPlugin(a); c != nil {
			out = append(out, ListPluginTool{Path: path + ".plugin", Tool: c.Tool})
		}
	})
	walkPluginCalls(root, func(holder map[string]interface{}, path string) {
		if c := listActionPlugin(holder); c != nil {
			out = append(out, ListPluginTool{Path: path + ".plugin", Tool: c.Tool})
		}
	})
	return out
}

// walkListActions calls fn for every action of every list under root.
func walkListActions(root Node, fn func(a map[string]interface{}, path string)) {
	var walk func(n Node, path string, depth int)
	walk = func(n Node, path string, depth int) {
		if n == nil || depth > 64 {
			return
		}
		if t, _ := n["type"].(string); t == "list" {
			actions, _ := n["actions"].([]interface{})
			for i, raw := range actions {
				if a, ok := raw.(map[string]interface{}); ok {
					fn(a, fmt.Sprintf("%s.actions[%d]", path, i))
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

// checkListPlugins applies the plugin tile rules to a written scene:
// without a drawing plugin no action may call one; in a plugin's tile
// every action is local or calls the plugin.
func checkListPlugins(root Node, drawer string) error {
	var err error
	walkListActions(root, func(a map[string]interface{}, path string) {
		if err != nil {
			return
		}
		_, hasPlugin := a["plugin"]
		switch {
		case drawer == "" && hasPlugin:
			err = verr(path+".plugin", "is only for a tile the gateway draws from a plugin's view (plugins.entries[].tiles in the owner's config); use `local`, `agent`, `mqtt` or `chain`")
		case drawer != "" && !hasPlugin:
			if local, _ := a["local"].(bool); !local {
				err = verr(path, "in a plugin's tile an action is `local: true` or calls one of the plugin's own tools with `plugin`")
			}
		}
	})
	if err == nil && drawer == "" {
		walkPluginCalls(root, func(_ map[string]interface{}, path string) {
			if err == nil {
				err = verr(path+".plugin", "is only for a tile the gateway draws from a plugin's view (plugins.entries[].tiles in the owner's config)")
			}
		})
		walkListItems(root, func(it map[string]interface{}, path string) {
			if _, has := it["sheet"]; has && err == nil {
				err = verr(path+".sheet", "is only for a tile the gateway draws from a plugin's view: a row there opens another view of the same plugin")
			}
		})
		walkActionSheets(root, func(_ Node, path string) {
			if err == nil {
				err = verr(path+".sheet", "is only for a tile the gateway draws from a plugin's view: a button there opens another view of the same plugin")
			}
		})
	}
	return err
}

// pluginTileOpID is the tile an op on the home screen writes, when it is
// a plugin tile.
func pluginTileOpID(op *Op) string {
	id := op.WidgetID
	if op.Op == OpWidgetPut && op.Widget != nil {
		id = op.Widget.ID
	}
	if IsPluginTile(id) {
		return id
	}
	return ""
}

// checkPluginTileOp refuses an op on a plugin tile from anyone but the
// gateway: a put, patch or remove that is neither the plugin drawer's (for
// its own plugin's tiles) nor a restatement of the user's own change.
func checkPluginTileOp(op *Op) error {
	id := pluginTileOpID(op)
	if id == "" {
		if op.PluginDraw != "" {
			return fmt.Errorf("surface: a plugin draw must write a plugin tile")
		}
		return nil
	}
	if op.Restated {
		return nil
	}
	if op.PluginDraw == "" {
		return verr("widget.id", "%q is a plugin tile: the gateway draws it from the plugin, so it cannot be written, patched or removed here. The owner lists plugin tiles in plugins.entries[].tiles and can close one on the home screen", id)
	}
	plugin, _, ok := ParsePluginTileID(id)
	if !ok || plugin != op.PluginDraw {
		return fmt.Errorf("surface: plugin %q may not write tile %q", op.PluginDraw, id)
	}
	return nil
}
