package plugins

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strings"

	"conduit/internal/tools/types"
)

// On-demand plugins (entry `on_demand`; docs/plugins.md, "What the model is
// sent"). The parameters of a plugin's tools are most of what a request
// carries, and most turns call none of them. The one tool Plugin names the
// tools of the on-demand plugins, describes them when asked and calls them.
//
// The tool list never changes during a conversation: a tool added when it
// is first needed would move everything after it and lose the provider's
// prefix cache. What `describe` returns is a tool result, at the end of the
// conversation, where it costs nothing to the prefix.
//
// The execution engine replaces a `call` by a call of the named tool before
// anything else sees it (tools/execution_unwrap.go), so the policy,
// approvals, the turn ledger and the untrusted envelope treat it exactly as
// they do a listed tool.

// OnDemandName is the tool's name.
const OnDemandName = "Plugin"

// maxDescribe bounds the tools one describe answers in full.
const maxDescribe = 12

// ToolInfo is what the model is told about a tool.
type ToolInfo struct {
	Name        string
	Description string
	Parameters  map[string]any
}

// OnDemandTool is the tool Plugin.
type OnDemandTool struct {
	plugins []string // in order
	byName  map[string]ToolInfo
	names   map[string][]string // plugin -> its tools, in the manifest's order
}

// NewOnDemand returns the tool over the on_demand entries among ps, or
// false when there is none.
func NewOnDemand(ps []*Plugin) (*OnDemandTool, bool) {
	var infos []ToolInfo
	for _, p := range ps {
		if !p.Entry.OnDemand {
			continue
		}
		for _, t := range p.Tools() {
			if pt := t.(*PluginTool); pt.ForAgent() {
				infos = append(infos, ToolInfo{Name: pt.Name(), Description: pt.Description(), Parameters: pt.Parameters()})
			}
		}
	}
	return NewOnDemandFrom(infos)
}

// NewOnDemandFrom is NewOnDemand over tools already named <plugin>_<tool>.
// The prompt evaluation answers `describe` and checks calls with it.
func NewOnDemandFrom(infos []ToolInfo) (*OnDemandTool, bool) {
	t := &OnDemandTool{byName: map[string]ToolInfo{}, names: map[string][]string{}}
	for _, i := range infos {
		plugin, _, _ := strings.Cut(i.Name, "_")
		if t.names[plugin] == nil {
			t.plugins = append(t.plugins, plugin)
		}
		t.names[plugin] = append(t.names[plugin], i.Name)
		t.byName[i.Name] = i
	}
	sort.Strings(t.plugins)
	return t, len(infos) > 0
}

// Tools are the tools it stands for, in the order it names them.
func (t *OnDemandTool) Tools() []ToolInfo {
	var out []ToolInfo
	for _, p := range t.plugins {
		for _, name := range t.names[p] {
			out = append(out, t.byName[name])
		}
	}
	return out
}

// Name implements types.Tool.
func (t *OnDemandTool) Name() string { return OnDemandName }

// Description implements types.Tool.
func (t *OnDemandTool) Description() string {
	var b strings.Builder
	b.WriteString("Use the plugin tools named here; they are not in the tool list. `call` runs `tool` with `args`. " +
		"`describe` returns the parameters of the tools in `tools`: do that before the first call of a tool in a conversation, " +
		"for every tool you expect to need at once. Tools:")
	for _, p := range t.plugins {
		b.WriteString("\n" + strings.Join(t.names[p], ", "))
	}
	return b.String()
}

// Parameters implements types.Tool.
func (t *OnDemandTool) Parameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"action": map[string]interface{}{"type": "string", "enum": []string{"describe", "call"}},
			"tools": map[string]interface{}{
				"type":        "array",
				"items":       map[string]interface{}{"type": "string"},
				"description": "describe: tool names. A plugin's name (the part before the first _) gives one line on each of its tools.",
			},
			"tool": map[string]interface{}{"type": "string", "description": "call: the tool."},
			"args": map[string]interface{}{"type": "object", "description": "call: the tool's own parameters."},
		},
		"required": []string{"action"},
	}
}

// ReadOnly: what runs under this name only describes. A call runs under
// the called tool's name.
func (t *OnDemandTool) ReadOnly() bool { return true }

// Unwrap returns the call a `call` stands for. It is false for everything
// Execute must answer: a describe, or a call that cannot be made.
func (t *OnDemandTool) Unwrap(args map[string]interface{}) (string, map[string]interface{}, bool) {
	info, inner, refusal := t.resolve(args)
	return info.Name, inner, refusal == ""
}

// Execute implements types.Tool: describe, and why a call was not made.
func (t *OnDemandTool) Execute(_ context.Context, args map[string]interface{}) (*types.ToolResult, error) {
	text, ok := t.Answer(args)
	if !ok {
		return &types.ToolResult{Success: false, Error: text}, nil
	}
	return &types.ToolResult{Success: true, Content: text}, nil
}

// Answer is the text of a describe, or, with false, why the call cannot be
// made. A refusal over arguments carries the tool's parameters, so the next
// attempt needs no describe.
func (t *OnDemandTool) Answer(args map[string]interface{}) (string, bool) {
	if args["action"] == "describe" {
		names := stringValues(args["tools"])
		if len(names) == 0 {
			names = stringValues(args["tool"]) // a common slip, and what it means is clear
		}
		return t.describe(names)
	}
	info, _, refusal := t.resolve(args)
	if refusal == "" {
		// Only a caller that skips the engine gets here (a saved chain): it
		// must name the tool, so that the policy judges the right one.
		refusal = "Call " + info.Name + " by its own name here."
	}
	return refusal, false
}

func (t *OnDemandTool) resolve(args map[string]interface{}) (ToolInfo, map[string]interface{}, string) {
	if args["action"] != "call" {
		return ToolInfo{}, nil, "action must be describe or call."
	}
	name, _ := args["tool"].(string)
	info, ok := t.byName[name]
	if !ok {
		return ToolInfo{}, nil, t.unknown(name)
	}
	inner := map[string]interface{}{}
	switch v := args["args"].(type) {
	case nil:
	case map[string]interface{}:
		inner = v
	case string: // some models send the object as text
		if strings.TrimSpace(v) != "" && json.Unmarshal([]byte(v), &inner) != nil {
			return info, nil, "args is not an object. Nothing ran.\n" + info.text()
		}
	default:
		return info, nil, "args is not an object. Nothing ran.\n" + info.text()
	}
	for k := range args {
		if k != "action" && k != "tool" && k != "args" && k != "tools" {
			return info, nil, "The tool's parameters go inside args. Nothing ran.\n" + info.text()
		}
	}
	if bad := checkArgs(info.Parameters, inner); bad != "" {
		return info, nil, bad + ". Nothing ran.\n" + info.text()
	}
	return info, inner, ""
}

func (t *OnDemandTool) unknown(name string) string {
	plugin, _, _ := strings.Cut(name, "_")
	if names := t.names[plugin]; names != nil {
		return fmt.Sprintf("There is no tool %q here. %s has: %s.", name, plugin, strings.Join(names, ", "))
	}
	return fmt.Sprintf("There is no tool %q here. The plugins are: %s.", name, strings.Join(t.plugins, ", "))
}

func (t *OnDemandTool) describe(names []string) (string, bool) {
	if len(names) == 0 {
		return "describe needs tools: tool names, or a plugin's name for one line on each of its tools.", false
	}
	var parts, missing []string
	full := 0
	for _, n := range names {
		if of := t.names[n]; of != nil {
			lines := make([]string, len(of))
			for i, tool := range of {
				lines[i] = tool + ": " + firstSentence(t.byName[tool].Description)
			}
			parts = append(parts, strings.Join(lines, "\n"))
			continue
		}
		info, ok := t.byName[n]
		switch {
		case !ok:
			missing = append(missing, t.unknown(n))
		case full == maxDescribe:
			missing = append(missing, fmt.Sprintf("%s: not described, at most %d at a time.", n, maxDescribe))
		default:
			full++
			parts = append(parts, info.text())
		}
	}
	return strings.Join(append(parts, missing...), "\n\n"), len(parts) > 0
}

// text is a tool as the model reads it: name, description, parameters.
func (i ToolInfo) text() string {
	params, _ := json.Marshal(i.Parameters) // sorted keys
	return i.Name + ": " + i.Description + "\nParameters: " + string(params)
}

func firstSentence(s string) string {
	if first, _, ok := strings.Cut(s, ". "); ok {
		return first + "."
	}
	return s
}

func stringValues(v any) []string {
	switch l := v.(type) {
	case string:
		return []string{l}
	case []string:
		return l
	case []any:
		var out []string
		for _, e := range l {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// checkArgs says what is wrong with args by the top level of schema, "" for
// nothing. The plugin checks for itself as well; this is so that a model
// that guessed is shown the parameters at once.
func checkArgs(schema, args map[string]any) string {
	for _, name := range stringValues(schema["required"]) {
		if args[name] == nil {
			return "Missing " + name
		}
	}
	props, _ := schema["properties"].(map[string]any)
	more, set := schema["additionalProperties"]
	open := len(props) == 0 || set && more != false
	keys := make([]string, 0, len(args))
	for k := range args {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		spec, ok := props[k].(map[string]any)
		if !ok {
			if open {
				continue
			}
			return "There is no parameter " + k
		}
		if want, _ := spec["type"].(string); args[k] != nil && !isType(args[k], want) {
			return k + " must be of type " + want
		}
		if enum := stringValues(spec["enum"]); len(enum) > 0 && args[k] != nil {
			if s, _ := args[k].(string); !contains(enum, s) {
				return k + " must be one of " + strings.Join(enum, ", ")
			}
		}
	}
	return ""
}

func isType(v any, want string) bool {
	var ok bool
	switch want {
	case "string":
		_, ok = v.(string)
	case "boolean":
		_, ok = v.(bool)
	case "number":
		switch v.(type) {
		case float64, int, int64:
			ok = true
		}
	case "integer":
		switch n := v.(type) {
		case float64:
			ok = n == math.Trunc(n)
		case int, int64:
			ok = true
		}
	case "array":
		_, ok = v.([]any)
	case "object":
		_, ok = v.(map[string]any)
	default:
		return true
	}
	return ok
}
