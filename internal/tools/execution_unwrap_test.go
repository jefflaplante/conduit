package tools

import (
	"context"
	"testing"
	"time"

	"conduit/internal/ai"
	"conduit/internal/config"
	"conduit/internal/tools/types"
)

// wrapTool stands for acme_add when its call names it.
type wrapTool struct{ inner, own int }

func (w *wrapTool) Name() string                       { return "Plugin" }
func (w *wrapTool) Description() string                { return "wrap" }
func (w *wrapTool) Parameters() map[string]interface{} { return map[string]interface{}{} }
func (w *wrapTool) Execute(context.Context, map[string]interface{}) (*types.ToolResult, error) {
	w.own++
	return &types.ToolResult{Success: true, Content: "described"}, nil
}
func (w *wrapTool) Unwrap(args map[string]interface{}) (string, map[string]interface{}, bool) {
	inner, ok := args["args"].(map[string]interface{})
	return "acme_add", inner, ok
}

type addTool struct{ got []map[string]interface{} }

func (a *addTool) Name() string                       { return "acme_add" }
func (a *addTool) Description() string                { return "add" }
func (a *addTool) Parameters() map[string]interface{} { return map[string]interface{}{} }
func (a *addTool) UntrustedOutput() bool              { return true }
func (a *addTool) Execute(_ context.Context, args map[string]interface{}) (*types.ToolResult, error) {
	a.got = append(a.got, args)
	return &types.ToolResult{Success: true, Content: "added"}, nil
}

// A call made through Plugin runs, is recorded and is enveloped as a call
// of the tool it names, under the id the model gave it; the model's own
// call is left as it was.
func TestUnwrappedCallIsTheInnerTools(t *testing.T) {
	reg := NewRegistry(config.ToolsConfig{Sandbox: config.SandboxConfig{WorkspaceDir: t.TempDir()}})
	wrap, add := &wrapTool{}, &addTool{}
	reg.SetPluginTools([]types.Tool{wrap, add})
	reg.SetServices(&types.ToolServices{})
	e := NewExecutionEngine(reg, 2, time.Minute, 5)

	calls := []ai.ToolCall{
		{ID: "a", Name: "Plugin", Args: map[string]interface{}{"args": map[string]interface{}{"text": "milk"}}},
		{ID: "b", Name: "Plugin", Args: map[string]interface{}{}},
	}
	var events []string
	ctx := WithToolEventCallback(context.Background(), func(ev ToolEventInfo) {
		if ev.EventType == "start" {
			events = append(events, ev.ToolName)
		}
	})
	res, err := e.ExecuteToolCalls(ctx, calls[:1])
	if err != nil {
		t.Fatal(err)
	}
	own, err := e.ExecuteToolCalls(ctx, calls[1:])
	if err != nil {
		t.Fatal(err)
	}
	if len(add.got) != 1 || add.got[0]["text"] != "milk" || wrap.own != 1 {
		t.Fatalf("add %v, own %d", add.got, wrap.own)
	}
	if res[0].ToolCall.ID != "a" || res[0].ToolCall.Name != "acme_add" || own[0].ToolCall.Name != "Plugin" {
		t.Fatalf("results %+v %+v", res[0].ToolCall, own[0].ToolCall)
	}
	if calls[0].Name != "Plugin" {
		t.Fatal("the model's call was rewritten")
	}
	if len(events) != 2 || events[0] != "acme_add" {
		t.Fatalf("events %v", events)
	}
	if rec, ok := ledgerRecord(res[0]); !ok || rec.Tool != "acme_add" {
		t.Fatalf("ledger %+v", rec)
	}
	if s := e.formatToolResultForAI(res[0]); s != envelopeUntrusted("acme_add", "added") {
		t.Fatalf("not enveloped: %q", s)
	}
}
