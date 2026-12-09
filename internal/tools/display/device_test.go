package display

import (
	"strings"
	"testing"

	"conduit/internal/policy"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// answering stands in for the gateway and one connected client.
type answering struct {
	hub     *surface.Hub
	targets []surface.ClientTarget
	ok      bool
}

func (a answering) Targets(tool, sessionKey string) []surface.ClientTarget { return a.targets }

func (a answering) Send(target surface.ClientTarget, call surface.OutgoingCall) bool {
	callID := call.ID
	go func() {
		if a.ok {
			a.hub.ResolveClientCall(target.Key, callID, true, "shown", "")
		} else {
			a.hub.ResolveClientCall(target.Key, callID, false, "", "notifications are off")
		}
	}()
	return true
}

func TestDeviceTool(t *testing.T) {
	if NewDeviceTool(nil) != nil {
		t.Fatal("Device must be nil when the surface service is off")
	}
	hub := surface.NewHub(surface.NewStore(surface.DefaultLimits(), 0))
	device := NewDeviceTool(&types.ToolServices{Surface: hub})
	surface.DeclareClientTools("test-device", []surface.ClientTool{{
		Name: "notify", Summary: "show the user a notification", Deliver: "all",
		Params: []surface.ClientProp{{Name: "title", Kind: "string", Required: true}},
	}})
	t.Cleanup(func() { surface.DeclareClientTools("test-device", nil) })
	ctx := sessionCtx()
	run := func(args map[string]interface{}) *types.ToolResult {
		t.Helper()
		res, err := device.Execute(ctx, args)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	if res := run(map[string]interface{}{"action": "list"}); !res.Success || !strings.Contains(res.Content, "- notify: show the user a notification (test-device)") {
		t.Errorf("list = %+v", res)
	}
	if res := run(map[string]interface{}{"action": "describe", "tools": []interface{}{"notify"}}); !strings.Contains(res.Content, "title*=string") {
		t.Errorf("describe = %q", res.Content)
	}
	if !strings.Contains(device.Description(), "- notify: ") {
		t.Error("the description does not index the declared tools")
	}

	call := map[string]interface{}{"action": "call", "tool": "notify", "args": map[string]interface{}{"title": "Disk is nearly full"}}
	// Nobody connected: a failure the agent can act on, not a silent success.
	res := run(call)
	if res.Success || res.ErrorDetails == nil || res.ErrorDetails.Type != "no_device" {
		t.Fatalf("with no device: %+v", res)
	}
	// Arguments are checked before anything is sent.
	if res := run(map[string]interface{}{"action": "call", "tool": "notify", "args": map[string]interface{}{"body": "x"}}); res.Success || res.ErrorDetails.Type != "invalid_call" {
		t.Errorf("bad args: %+v", res)
	}
	if res := run(map[string]interface{}{"action": "call"}); res.Success {
		t.Error("call without a tool succeeded")
	}

	// Every call is classified for the tool policy; reading is not.
	classifier, ok := device.(policy.Classifier)
	if !ok {
		t.Fatal("Device does not implement policy.Classifier")
	}
	if got := classifier.ClassifyActions(ctx, call); len(got) != 1 || got[0].Class != "device.call.notify" || got[0].Target != "notify" {
		t.Errorf("classified call = %+v", got)
	}
	if got := classifier.ClassifyActions(ctx, map[string]interface{}{"action": "list"}); len(got) != 0 {
		t.Errorf("classified list = %+v", got)
	}
	if got := classifier.ClassifyActions(ctx, map[string]interface{}{"action": "call", "tool": "Not A Name"}); len(got) != 1 || got[0].Class != "device.call.unknown" {
		t.Errorf("classified odd name = %+v", got)
	}

	hub.SetClientDispatcher(answering{hub: hub, ok: true, targets: []surface.ClientTarget{{Key: "c1", Name: "test-device"}}})
	if res := run(call); !res.Success || res.Content != "notify done on test-device (shown)." {
		t.Errorf("delivered: %+v", res)
	}
	// The args may arrive as a JSON string.
	if res := run(map[string]interface{}{"action": "call", "tool": "notify", "args": `{"title":"x"}`}); !res.Success {
		t.Errorf("string args: %+v", res)
	}
	hub.SetClientDispatcher(answering{hub: hub, ok: false, targets: []surface.ClientTarget{{Key: "c1", Name: "test-device"}}})
	if res := run(call); res.Success || res.ErrorDetails.Type != "device_failed" || !strings.Contains(res.Content+res.Error, "notifications are off") {
		t.Errorf("refused: %+v", res)
	}

	// A tool that keeps calls: with its only device away, the call is a
	// success that plainly says nothing has been shown yet.
	surface.DeclareClientTools("test-phone", []surface.ClientTool{{
		Name: "remind", Summary: "show a reminder", Deliver: "all", Queue: true,
		Params: []surface.ClientProp{{Name: "title", Kind: "string", Required: true}},
	}})
	t.Cleanup(func() { surface.DeclareClientTools("test-phone", nil) })
	hub.SetClientDispatcher(answering{hub: hub, ok: true})
	res = run(map[string]interface{}{"action": "call", "tool": "remind", "args": map[string]interface{}{"title": "x"}})
	if !res.Success || !strings.Contains(res.Content, "has not happened yet") || !strings.Contains(res.Content, "Queued for test-phone") {
		t.Errorf("queued: %+v", res)
	}
}
