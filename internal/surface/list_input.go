package surface

import (
	"fmt"
	"strings"
	"unicode"
)

// Typed text and buttons in a plugin's tile (docs/plugins.md). Three more
// ways a tap reaches one of the tile's own plugin tools with no agent turn:
//
//	{"type": "list", "id": "today",
//	 "compose": {"placeholder": "Log a task",
//	             "plugin": {"tool": "log", "args": {"text": "{{input.text}}"}}},
//	 "actions": [{"id": "rewrite", "label": "Rewrite", "effect": "keep",
//	              "input": {"placeholder": "Write it out again"},
//	              "plugin": {"tool": "migrate", "args": {"id": "{{item.ref}}", "rewrite": "{{input.text}}"}}}],
//	 "items": [...]}
//	{"type": "action", "action_id": "day-close", "label": "Close the day",
//	 "plugin": {"tool": "review_close", "args": {"kind": "day"}}}
//
//   - a list's `compose` is a line the user types into under the rows. The
//     client sends the text in surface_compose; the gateway fills it in as
//     {{input.text}} and queues the call like a row's action, with no undo
//     window. It is answered with a surface_item_result, and how it stands
//     reaches clients as the state of the row ComposeItemID, which no real
//     row can be called;
//   - an action's `input` asks the user for a line of text before the
//     action runs. The client sends it as `text` in surface_item_action;
//   - an `action` node's `plugin` makes the button call the tool (a tap is
//     a surface_event as for any button). Its args are fixed: no template.
//     `style: "square"` draws it as a small square (a tracker's day) and
//     `on` fills it in.
//
// The text is the owner's own, typed on their device. It is cleaned
// (CleanListInput) and only ever becomes the value of one argument of a
// plugin call, never part of a topic, a payload or a prompt.

const (
	// ListInputVar is the template a plugin argument uses for typed text.
	ListInputVar = "input.text"
	// ListMaxInput is the most characters of typed text.
	ListMaxInput = 500
	// ListMaxPlaceholder bounds the hint a text field shows while empty.
	ListMaxPlaceholder = 80
	// ComposeItemID is the row id under which a list's compose line is
	// queued and its state reported. Item ids start with a letter or a
	// digit, so no row has it.
	ComposeItemID = "_compose"
	// ComposeAction is the action name of a queued compose line.
	ComposeAction = "compose"
	// ActionStyleSquare is the `style` of an action node drawn as a small
	// square.
	ActionStyleSquare = "square"
)

const listInputTemplate = "{{" + ListInputVar + "}}"

// Refusal code of a row action or compose line whose text is missing,
// empty once cleaned or too long (surface_item_result.code).
const ItemCodeBadInput = "bad_input"

// CleanListInput is typed text as a plugin is given it: control characters
// are dropped (a tab or line break becomes a space), and the ends are
// trimmed. ok is false when nothing is left or it is longer than
// ListMaxInput characters.
func CleanListInput(s string) (string, bool) {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\t' || r == '\n' || r == '\r':
			b.WriteRune(' ')
		case unicode.IsControl(r) || r == unicode.ReplacementChar:
		case unicode.Is(unicode.Cf, r) && r != '‍':
			// Invisible formatting (bidi overrides, zero-width marks),
			// keeping the joiner emoji sequences need.
		default:
			b.WriteRune(r)
		}
	}
	out := strings.TrimSpace(b.String())
	if out == "" || len([]rune(out)) > ListMaxInput {
		return "", false
	}
	return out, true
}

// argsUse reports which of the row templates the string arguments of a
// plugin call under raw use: the row's (item.id, item.ref) and the typed
// text.
func argsUse(raw interface{}) (row, input bool) {
	obj, _ := raw.(map[string]interface{})
	args, _ := obj["args"].(map[string]interface{})
	for _, v := range args {
		s, _ := v.(string)
		refs, _ := pluginTemplateRefs(s)
		for _, name := range refs {
			switch name {
			case ListInputVar:
				input = true
			case "item.id", "item.ref":
				row = true
			}
		}
	}
	return row, input
}

// validatePlaceholder checks the optional hint of a text field.
func validatePlaceholder(obj map[string]interface{}, path string) error {
	raw, present := obj["placeholder"]
	if !present {
		return nil
	}
	s, ok := raw.(string)
	if !ok || len([]rune(s)) > ListMaxPlaceholder {
		return verr(path+".placeholder", "must be a string of up to %d characters", ListMaxPlaceholder)
	}
	return nil
}

// validateListInput checks an action's `input`.
func validateListInput(val interface{}, path string) error {
	obj, ok := val.(map[string]interface{})
	if !ok {
		return verr(path, `must be an object, such as {"placeholder": "Write it out again"}`)
	}
	for k := range obj {
		if k != "placeholder" {
			return verr(path+"."+k, "unknown field (allowed: placeholder)")
		}
	}
	return validatePlaceholder(obj, path)
}

// validateListCompose checks a list's `compose`.
func validateListCompose(val interface{}, path string) error {
	obj, ok := val.(map[string]interface{})
	if !ok {
		return verr(path, `must be an object {"placeholder": ..., "plugin": {"tool": ..., "args": {...}}}`)
	}
	for k := range obj {
		if k != "placeholder" && k != "plugin" && k != "icon" {
			return verr(path+"."+k, "unknown field (allowed: placeholder, icon, plugin)")
		}
	}
	if err := validatePlaceholder(obj, path); err != nil {
		return err
	}
	// The bullet every line typed here becomes, for a client that would
	// otherwise guess it from how the line starts.
	if raw, has := obj["icon"]; has {
		if icon, _ := raw.(string); !contains(ListIcons, icon) {
			return verr(path+".icon", "must be one of the list icons")
		}
	}
	raw, present := obj["plugin"]
	if !present {
		return verr(path+".plugin", "is required: the tool the typed line is given to")
	}
	if err := validateListPlugin(raw, path+".plugin"); err != nil {
		return err
	}
	row, input := argsUse(raw)
	switch {
	case row:
		return verr(path+".plugin.args", "may not use {{item.id}} or {{item.ref}}: a compose line has no row")
	case !input:
		return verr(path+".plugin.args", "must give the typed line to the tool: use {{input.text}} in one argument")
	}
	for _, ref := range argRefs(obj) {
		if ref == FlapAlignVar || strings.HasPrefix(ref, formVarPrefix) {
			return verr(path+".plugin.args", "may not use {{%s}}: a compose line has only {{input.text}} and {{op_id}}", ref)
		}
	}
	return nil
}

// validateActionPlugin checks an action node's `plugin`: a list action's,
// with fixed arguments, but for the values of the node's own `form`.
func validateActionPlugin(val interface{}, path string) error {
	if err := validateListPlugin(val, path); err != nil {
		return err
	}
	obj, _ := val.(map[string]interface{})
	args, _ := obj["args"].(map[string]interface{})
	for k, v := range args {
		s, _ := v.(string)
		refs, _ := pluginTemplateRefs(s)
		for _, ref := range refs {
			if !strings.HasPrefix(ref, formVarPrefix) {
				return verr(path+".args."+k, "may not use {{%s}}: a button's arguments are fixed, but for the fields of its `form` ({{form.<name>}})", ref)
			}
		}
	}
	return nil
}

// validateActionInput checks, for one list action, that `input` and
// {{input.text}} go together and belong to a plugin call.
func validateActionInput(a map[string]interface{}, apath string) error {
	_, hasInput := a["input"]
	_, uses := argsUse(a["plugin"])
	switch {
	case hasInput && !uses:
		return verr(apath+".input", "is only for an action whose `plugin` args use {{input.text}}")
	case uses && !hasInput:
		return verr(apath+".plugin.args", "uses {{input.text}}: give the action an `input` so the user is asked for it")
	}
	for _, ref := range argRefs(a) {
		if ref == FlapAlignVar {
			return verr(apath+".plugin.args", "may not use {{%s}}: it is only for a flapboard's compose", ref)
		}
	}
	opts, _ := a["options"].([]interface{})
	if _, hasForm := a["form"]; hasForm && len(opts) > 0 {
		return verr(apath+".form", "may not be given with `options`: an action asks for one or the other")
	}
	for i, o := range opts {
		obj, _ := o.(map[string]interface{})
		for _, ref := range argRefs(map[string]interface{}{"plugin": obj}) {
			if ref == ListInputVar || ref == FlapAlignVar || strings.HasPrefix(ref, formVarPrefix) {
				return verr(fmt.Sprintf("%s.options[%d].args", apath, i), "may not use {{%s}}", ref)
			}
		}
	}
	return nil
}

// ListCompose is a list's compose line.
type ListCompose struct {
	Plugin ListPluginCall
}

// HomeCompose finds the compose line of the list nodeID under root.
func HomeCompose(root Node, nodeID string) (ListCompose, bool) {
	list, ok := findList(root, nodeID, 0)
	if !ok {
		return ListCompose{}, false
	}
	obj, _ := list["compose"].(map[string]interface{})
	c := listActionPlugin(obj)
	if c == nil {
		return ListCompose{}, false
	}
	return ListCompose{Plugin: *c}, true
}

// ExpandCompose is a compose line's arguments with the typed text (already
// cleaned) and the op id filled in.
func ExpandCompose(c ListPluginCall, text, opID string) map[string]interface{} {
	out := make(map[string]interface{}, len(c.Args))
	for k, v := range c.Args {
		if s, ok := v.(string); ok {
			v = strings.NewReplacer(listInputTemplate, text, "{{op_id}}", opID).Replace(s)
		}
		out[k] = v
	}
	return out
}

// ActionPlugin is the plugin call of the action node actionID under root.
// found reports whether such a node is there; the call is nil when it has
// none or when nodes sharing the id disagree.
func ActionPlugin(root Node, actionID string) (call *ListPluginCall, found bool) {
	mixed := false
	var walk func(n Node, depth int)
	walk = func(n Node, depth int) {
		if n == nil || depth > 64 {
			return
		}
		if t, _ := n["type"].(string); t == "action" {
			if id, _ := n["action_id"].(string); id == actionID {
				c := listActionPlugin(n)
				switch {
				case !found:
					found, call = true, c
				case (call == nil) != (c == nil) || (c != nil && !samePluginCall(*call, *c)):
					mixed = true
				}
			}
		}
		kids, _ := n["children"].([]interface{})
		for _, k := range kids {
			if child, ok := k.(map[string]interface{}); ok {
				walk(child, depth+1)
			}
		}
	}
	walk(root, 0)
	if mixed {
		return nil, found
	}
	return call, found
}

func samePluginCall(a, b ListPluginCall) bool {
	if a.Tool != b.Tool || len(a.Args) != len(b.Args) {
		return false
	}
	for k, v := range a.Args {
		if w, ok := b.Args[k]; !ok || fmt.Sprint(v) != fmt.Sprint(w) {
			return false
		}
	}
	return true
}

// walkPluginCalls calls fn for every plugin call under root that is not a
// list action's: a list's compose line, an action node's and a slider's.
func walkPluginCalls(root Node, fn func(holder map[string]interface{}, path string)) {
	var walk func(n Node, path string, depth int)
	walk = func(n Node, path string, depth int) {
		if n == nil || depth > 64 {
			return
		}
		switch t, _ := n["type"].(string); t {
		case "list":
			if c, ok := n["compose"].(map[string]interface{}); ok {
				fn(c, path+".compose")
			}
		case "action", "slider":
			if _, ok := n["plugin"]; ok {
				fn(n, path)
			}
		case "flapboard":
			for i, a := range flapComposeActions(n) {
				fn(a, fmt.Sprintf("%s.compose.actions[%d]", path, i))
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
