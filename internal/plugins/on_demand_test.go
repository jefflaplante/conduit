package plugins

import (
	"context"
	"strings"
	"testing"

	"conduit/internal/config"
)

func onDemandFixture(t *testing.T) *OnDemandTool {
	t.Helper()
	schema := func(props map[string]any, req ...any) map[string]any {
		return map[string]any{"type": "object", "additionalProperties": false, "properties": props, "required": req}
	}
	str := map[string]any{"type": "string"}
	p := &Plugin{
		Entry: config.PluginEntry{Name: "acme", OnDemand: true},
		Manifest: &Manifest{Name: "acme", Description: "Acme.", Tools: []Tool{
			{Name: "add", Description: "Add a task. It goes last.", Effect: "write",
				InputSchema: schema(map[string]any{"text": str, "count": map[string]any{"type": "integer"},
					"list": map[string]any{"type": "string", "enum": []any{"home", "work"}}}, "text")},
			{Name: "wipe", Description: "Remove everything.", Effect: "write", Origins: []string{OriginTap, OriginCLI}, InputSchema: schema(nil)},
			{Name: "tick", Description: "Timer.", Effect: "write", Origins: []string{OriginTimer, OriginCLI}, InputSchema: schema(nil)},
		}},
	}
	listed := &Plugin{Entry: config.PluginEntry{Name: "other"}, Manifest: &Manifest{Name: "other", Tools: []Tool{{Name: "x", InputSchema: schema(nil)}}}}
	tool, ok := NewOnDemand([]*Plugin{listed, p})
	if !ok {
		t.Fatal("no tool")
	}
	if _, ok := NewOnDemand([]*Plugin{listed}); ok {
		t.Fatal("a tool without an on_demand entry")
	}
	return tool
}

func TestOnDemandNamesOnlyWhatTheAgentCanUse(t *testing.T) {
	d := onDemandFixture(t).Description()
	if !strings.HasSuffix(d, "\nacme_add, acme_wipe") {
		t.Fatalf("description = %q", d)
	}
}

func TestOnDemandDescribe(t *testing.T) {
	tool := onDemandFixture(t)
	for name, tc := range map[string]struct {
		tools any
		ok    bool
		want  []string
	}{
		"a tool":      {[]any{"acme_add"}, true, []string{"acme_add: Add a task. It goes last.\nParameters: {", `"required":["text"]`}},
		"approval":    {[]any{"acme_wipe"}, true, []string{"The owner is asked to approve each call"}},
		"a plugin":    {"acme", true, []string{"acme_add: Add a task.\nacme_wipe: Remove everything."}},
		"some":        {[]any{"acme_add", "acme_gone"}, true, []string{"acme_add:", `no tool "acme_gone" here. acme has: acme_add, acme_wipe.`}},
		"unknown":     {[]any{"nope"}, false, []string{"The plugins are: acme."}},
		"nothing":     {nil, false, []string{"describe needs tools"}},
		"not for you": {[]any{"acme_tick"}, false, []string{"no tool"}},
	} {
		res, err := tool.Execute(context.Background(), map[string]any{"action": "describe", "tools": tc.tools})
		if err != nil || res.Success != tc.ok {
			t.Fatalf("%s: %+v %v", name, res, err)
		}
		for _, w := range tc.want {
			if !strings.Contains(res.Content+res.Error, w) {
				t.Errorf("%s: %q lacks %q", name, res.Content+res.Error, w)
			}
		}
		if strings.Contains(res.Content, "additionalProperties") {
			t.Errorf("%s: additionalProperties sent", name)
		}
	}
}

// Models often name the one tool they want under tool.
func TestOnDemandDescribe_ToolForTools(t *testing.T) {
	text, ok := onDemandFixture(t).Answer(map[string]any{"action": "describe", "tool": "acme_add"})
	if !ok || !strings.Contains(text, "acme_add: Add a task.") {
		t.Fatalf("%v %q", ok, text)
	}
}

func TestOnDemandUnwrap(t *testing.T) {
	tool := onDemandFixture(t)
	call := func(name string, args any) map[string]any {
		return map[string]any{"action": "call", "tool": name, "args": args}
	}
	for _, args := range []map[string]any{
		call("acme_add", map[string]any{"text": "milk", "count": 2.0, "list": "home"}),
		call("acme_add", `{"text":"milk"}`),
		call("acme_wipe", nil),
	} {
		name, inner, ok := tool.Unwrap(args)
		if !ok || name != args["tool"] || (name == "acme_add" && inner["text"] != "milk") {
			t.Errorf("%v: %q %v %v", args, name, inner, ok)
		}
	}
	for want, args := range map[string]map[string]any{
		"Missing text":                        call("acme_add", nil),
		"There is no parameter txt":           call("acme_add", map[string]any{"text": "a", "txt": "b"}),
		"count must be of type integer":       call("acme_add", map[string]any{"text": "a", "count": 1.5}),
		"list must be one of home, work":      call("acme_add", map[string]any{"text": "a", "list": "car"}),
		"args is not an object":               call("acme_add", "milk"),
		"go inside args":                      {"action": "call", "tool": "acme_add", "text": "milk"},
		`There is no tool "acme_tick"`:        call("acme_tick", nil),
		"action must be describe or call":     {"tool": "acme_add"},
		"Call acme_wipe by its own name here": nil,
	} {
		if args == nil { // valid, so only a caller past the engine gets an answer
			args = call("acme_wipe", nil)
		} else if _, _, ok := tool.Unwrap(args); ok {
			t.Errorf("%v: unwrapped", args)
		}
		res, _ := tool.Execute(context.Background(), args)
		if res.Success || !strings.Contains(res.Error, want) {
			t.Errorf("%v: %+v, want %q", args, res, want)
		}
		if strings.HasSuffix(want, "call") == false && strings.Contains(want, "acme_") == strings.Contains(res.Error, "Parameters: {") {
			t.Errorf("%s: parameters shown or missing: %q", want, res.Error)
		}
	}
}
