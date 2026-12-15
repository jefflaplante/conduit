package surface

import "fmt"

// More ways to run a row's actions than a swipe, and the look of a row
// that is a bullet in a journal. All of it is optional and none of it adds
// a handler: every gesture runs an action the list declares, through the
// same queue as a swipe (gateway/list_actions.go).
//
//	{"type": "list", "id": "today",
//	 "actions": [
//	   {"id": "done", "label": "Done", "icon": "bujo-done", "pending_icon": "bujo-done",
//	    "plugin": {"tool": "complete", "args": {"id": "{{item.ref}}"}}},
//	   {"id": "later", "label": "Later", "icon": "bujo-scheduled",
//	    "plugin": {"tool": "schedule", "args": {"id": "{{item.ref}}"}},
//	    "options": [{"label": "Next week", "args": {"date": "2026-01-08"}},
//	                {"label": "Someday", "args": {}}]},
//	   {"id": "priority", "label": "Priority", "icon": "bujo-priority",
//	    "plugin": {"tool": "signify", "args": {"id": "{{item.ref}}", "signifier": "priority"}}}],
//	 "trailing": ["done"], "leading": ["later"], "menu": ["priority"], "slider": ["done", "later"],
//	 "items": [{"id": "e1", "ref": "7d1ff01f", "title": "Renew the Acme certificate",
//	            "icon": "bujo-task", "tap": "done", "signifiers": ["bujo-priority"]}]}
//
//   - an item's `tap` is the action a tap on its icon runs;
//   - a list's `menu` is more actions for the menu a held row shows, after
//     those of the row's sides. An item's own `menu` replaces it for that
//     row ([] for none);
//   - a list's `slider` is the stops of the row's slider, in order: the
//     user drags the row's icon along the row and lets go on a stop. A row
//     has the stops it offers some other way (a side, its tap, its menu);
//   - an action's `pending_icon` is the icon its row shows while the
//     action waits and runs, in place of the row's own (effect keep);
//   - an action's `options` are choices the user is given after the
//     gesture. The chosen one's args are laid over the action's plugin
//     args, so only an action with a `plugin` handler has them. The
//     client sends the choice as `option` (its index) in
//     surface_item_action.
//
// A row's `signifiers` are icons drawn before its own, `struck` draws a
// line through its title, and `indent` (0 to ListMaxIndent) nests it.

const (
	// ListMaxOptions is the most choices an action has.
	ListMaxOptions = 8
	// ListMaxOptionLabel bounds a choice's label.
	ListMaxOptionLabel = 60
	// ListMaxSlider is the most stops a list's slider has.
	ListMaxSlider = 5
	// ListMaxMenu is the most actions a `menu` adds.
	ListMaxMenu = 8
	// ListMaxSignifiers is the most signifiers a row shows.
	ListMaxSignifiers = 3
	// ListMaxIndent is the deepest a row nests.
	ListMaxIndent = 2
)

// Refusal code of a row action whose `option` is missing or names no
// choice of the action (surface_item_result.code).
const ItemCodeBadOption = "bad_option"

// ListOption is one choice of an action.
type ListOption struct {
	Label string
	Args  map[string]interface{}
}

// validateListIcons checks an item's `signifiers`.
func validateListIcons(val interface{}, path string) error {
	arr, ok := val.([]interface{})
	if !ok {
		return verr(path, "must be an array of icon names")
	}
	if len(arr) > ListMaxSignifiers {
		return verr(path, "has %d signifiers, a row shows at most %d", len(arr), ListMaxSignifiers)
	}
	seen := map[string]struct{}{}
	for i, x := range arr {
		s, _ := x.(string)
		ipath := fmt.Sprintf("%s[%d]", path, i)
		if !contains(ListIcons, s) {
			return verr(ipath, "is not a list icon")
		}
		if _, dup := seen[s]; dup {
			return verr(ipath, "names %q twice", s)
		}
		seen[s] = struct{}{}
	}
	return nil
}

// validateListOptions checks an action's `options`.
func validateListOptions(val interface{}, path string) error {
	arr, ok := val.([]interface{})
	if !ok || len(arr) == 0 {
		return verr(path, `must be an array of choices, each {"label": ..., "args": {...}}`)
	}
	if len(arr) > ListMaxOptions {
		return verr(path, "has %d choices, at most %d", len(arr), ListMaxOptions)
	}
	for i, x := range arr {
		opath := fmt.Sprintf("%s[%d]", path, i)
		obj, ok := x.(map[string]interface{})
		if !ok {
			return verr(opath, "must be an object")
		}
		for k := range obj {
			if k != "label" && k != "args" {
				return verr(opath+"."+k, "unknown field (allowed: label, args)")
			}
		}
		label, _ := obj["label"].(string)
		if label == "" || len([]rune(label)) > ListMaxOptionLabel {
			return verr(opath+".label", "is required, up to %d characters", ListMaxOptionLabel)
		}
		if raw, present := obj["args"]; present {
			if err := validatePluginArgs(raw, opath+".args"); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateListGestures checks a list's menu and slider, and what its
// actions' pending_icon and options go with. declared are the action ids.
func validateListGestures(n Node, path string, declared map[string]struct{}) error {
	actions, _ := n["actions"].([]interface{})
	for i, raw := range actions {
		a, _ := raw.(map[string]interface{})
		apath := fmt.Sprintf("%s.actions[%d]", path, i)
		if _, has := a["pending_icon"]; has {
			if effect, _ := a["effect"].(string); effect != "" && effect != "keep" {
				return verr(apath+".pending_icon", "is only for effect \"keep\": the row stays and shows it while the action runs")
			}
		}
		if raw, has := a["options"]; has {
			c := listActionPlugin(a)
			if c == nil {
				return verr(apath+".options", "is only for an action with a `plugin` handler: the chosen args are laid over the plugin's")
			}
			// With any choice laid over them the arguments still fit.
			for j, o := range listOptions(raw) {
				if len(c.withArgs(o.Args).Args) > maxListPluginArgs {
					return verr(fmt.Sprintf("%s.options[%d].args", apath, j), "makes more than %d arguments with the action's own", maxListPluginArgs)
				}
			}
		}
	}
	if err := checkActionIDs(n["menu"], path+".menu", ListMaxMenu, declared); err != nil {
		return err
	}
	return checkActionIDs(n["slider"], path+".slider", ListMaxSlider, declared)
}

// validateItemGestures checks an item's tap and menu.
func validateItemGestures(it map[string]interface{}, path string, declared map[string]struct{}) error {
	if tap, has := it["tap"].(string); has {
		if _, ok := declared[tap]; !ok {
			return verr(path+".tap", "names no action in `actions`: %q", tap)
		}
	}
	return checkActionIDs(it["menu"], path+".menu", ListMaxMenu, declared)
}

// checkActionIDs checks a list of action ids: at most limit, each
// declared, none twice. A missing list is fine.
func checkActionIDs(val interface{}, path string, limit int, declared map[string]struct{}) error {
	ids, present := val.([]interface{})
	if !present {
		return nil
	}
	if len(ids) > limit {
		return verr(path, "has %d actions, at most %d", len(ids), limit)
	}
	seen := map[string]struct{}{}
	for j, x := range ids {
		id, _ := x.(string)
		ipath := fmt.Sprintf("%s[%d]", path, j)
		if _, ok := declared[id]; !ok {
			return verr(ipath, "names no action in `actions`: %q", id)
		}
		if _, dup := seen[id]; dup {
			return verr(ipath, "names %q twice", id)
		}
		seen[id] = struct{}{}
	}
	return nil
}

// listOptions reads an action's validated `options`.
func listOptions(val interface{}) []ListOption {
	arr, _ := val.([]interface{})
	if len(arr) == 0 {
		return nil
	}
	out := make([]ListOption, 0, len(arr))
	for _, x := range arr {
		obj, _ := x.(map[string]interface{})
		label, _ := obj["label"].(string)
		args, _ := obj["args"].(map[string]interface{})
		out = append(out, ListOption{Label: label, Args: args})
	}
	return out
}

// withArgs is the call with args laid over its own.
func (c ListPluginCall) withArgs(args map[string]interface{}) ListPluginCall {
	out := ListPluginCall{Tool: c.Tool, Args: make(map[string]interface{}, len(c.Args)+len(args))}
	for k, v := range c.Args {
		out.Args[k] = v
	}
	for k, v := range args {
		out.Args[k] = v
	}
	return out
}

// Choose settles which of the action's options the user picked: option is
// the index the client sent, nil for none. An action with options needs
// one of them, and one without takes none. On success the chosen args are
// laid over the plugin call.
func (d *ListActionDecl) Choose(option *int) bool {
	if len(d.Options) == 0 {
		return option == nil
	}
	if option == nil || *option < 0 || *option >= len(d.Options) || d.Plugin == nil {
		return false
	}
	call := d.Plugin.withArgs(d.Options[*option].Args)
	d.Plugin = &call
	return true
}

// rowOffers reports whether the row offers the action: on one of its
// sides, as its tap, or in its hold menu. The row's own sides and menu,
// where it names them, replace the list's.
func rowOffers(list, item map[string]interface{}, actionID string) bool {
	for _, side := range []string{"leading", "trailing"} {
		ids, own := stringsOf(item[side])
		if !own {
			ids = listSide(list, side)
		}
		if contains(ids, actionID) {
			return true
		}
	}
	if tap, _ := item["tap"].(string); tap == actionID {
		return true
	}
	menu, own := stringsOf(item["menu"])
	if !own {
		menu, _ = stringsOf(list["menu"])
	}
	return contains(menu, actionID)
}
