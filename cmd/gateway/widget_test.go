package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// The widget CLI accepts the scene JSON shape the Widget tool's put takes (a
// root node) plus the tool's own flags, and turns it into the op the gateway
// applies for the tool.
func TestWidgetPutBuildsTheToolsOp(t *testing.T) {
	scene := `{"type":"stack","axis":"v","children":[{"type":"metric","id":"up","label":"Up","value":"3"}]}`
	op, err := buildWidgetOp(&widgetOpts{action: "put", id: "pods", title: "Pods", slot: "home", span: 2, order: 1, scene: scene})
	if err != nil {
		t.Fatal(err)
	}
	if op.Op != string(surface.OpWidgetPut) || op.Widget == nil {
		t.Fatalf("op = %+v", op)
	}
	w := op.Widget
	if w.ID != "pods" || w.Title != "Pods" || w.Slot != "home" || w.Span != 2 || w.Order != 1 {
		t.Fatalf("widget = %+v", w)
	}
	kids, _ := w.Root["children"].([]interface{})
	if w.Root["type"] != "stack" || len(kids) != 1 || w.Refresh != nil {
		t.Fatalf("root = %+v", w.Root)
	}
	// A scene is read from a file as well as from a flag.
	path := filepath.Join(t.TempDir(), "scene.json")
	if err := os.WriteFile(path, []byte(scene), 0o600); err != nil {
		t.Fatal(err)
	}
	fromFile, err := buildWidgetOp(&widgetOpts{action: "put", id: "pods", slot: "home", sceneFile: path})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := mustJSON(t, fromFile), mustJSON(t, &surface.Op{Op: surface.OpWidgetPut, Widget: &surface.Widget{
		ID: "pods", Slot: "home", Root: op.Widget.Root,
	}}); got != want {
		t.Fatalf("scene from file = %s, want %s", got, want)
	}
}

func mustJSON(t *testing.T, v interface{}) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestWidgetPutRefreshSchedule(t *testing.T) {
	op, err := buildWidgetOp(&widgetOpts{
		action: "put", id: "pods", slot: "home", scene: `{"type":"metric","label":"Up","value":"3"}`,
		refreshEvery: "30m", refreshInstructions: "Count the pods",
	})
	if err != nil {
		t.Fatal(err)
	}
	if op.Widget.Refresh == nil || op.Widget.Refresh.Every != "30m" || op.Widget.Refresh.Instructions != "Count the pods" {
		t.Fatalf("refresh = %+v", op.Widget.Refresh)
	}
	// "off" stops a schedule: the tool sends it and the hub clears it.
	op, err = buildWidgetOp(&widgetOpts{
		action: "put", id: "pods", slot: "home", scene: `{"type":"metric","label":"Up","value":"3"}`, refreshEvery: "off",
	})
	if err != nil {
		t.Fatal(err)
	}
	if op.Widget.Refresh == nil || op.Widget.Refresh.Every != "off" {
		t.Fatalf("refresh off = %+v", op.Widget.Refresh)
	}
}

// A hidden tile shows nothing, so it needs no scene; anything else does.
func TestWidgetPutHiddenNeedsNoScene(t *testing.T) {
	op, err := buildWidgetOp(&widgetOpts{action: "put", id: "news", slot: "home", hidden: true})
	if err != nil {
		t.Fatal(err)
	}
	if op.Widget == nil || !op.Widget.Hidden || op.Widget.Root["type"] != "spacer" {
		t.Fatalf("hidden put = %+v", op)
	}
	if _, err := buildWidgetOp(&widgetOpts{action: "put", id: "news", slot: "home"}); err == nil {
		t.Fatal("a visible tile without a scene was accepted")
	}
}

func TestWidgetRejectsWhatTheToolRejects(t *testing.T) {
	scene := `{"type":"metric","label":"Up","value":"3"}`
	for name, o := range map[string]*widgetOpts{
		"no id":                {action: "put", slot: "home", scene: scene},
		"bad id":               {action: "put", id: "not a valid id!", slot: "home", scene: scene},
		"scene is not a node":  {action: "put", id: "pods", slot: "home", scene: `[1,2,3]`},
		"scene is broken JSON": {action: "put", id: "pods", slot: "home", scene: `{"type":`},
		"both scene and file":  {action: "put", id: "pods", slot: "home", scene: scene, sceneFile: "x.json"},
		"span off home":        {action: "put", id: "pods", slot: "dock", span: 2, scene: scene},
		"refresh off home":     {action: "put", id: "pods", slot: "dock", refreshEvery: "30m", scene: scene},
		"instructions alone":   {action: "put", id: "pods", slot: "home", refreshInstructions: "Count them", scene: scene},
		"span too wide":        {action: "put", id: "pods", slot: "home", span: 9, scene: scene},
		"span too narrow":      {action: "put", id: "pods", slot: "home", span: -1, scene: scene},
		"bad slot":             {action: "put", id: "pods", slot: "garage", scene: scene},
		"patch without node":   {action: "patch", id: "pods", slot: "home", nodeID: "up"},
		"patch without id":     {action: "patch", slot: "home", nodeID: "up", scene: scene},
		"remove without id":    {action: "remove", slot: "home"},
		"unknown action":       {action: "deploy", id: "pods", slot: "home", scene: scene},
	} {
		if _, err := buildWidgetOp(o); err == nil {
			t.Errorf("%s: accepted %+v", name, o)
		}
	}
}

// Session widgets belong to a conversation the script does not have, so the
// CLI only writes the home screen unless a slot is given explicitly.
func TestWidgetPatchAndRemoveBuildTheToolsOp(t *testing.T) {
	op, err := buildWidgetOp(&widgetOpts{action: "patch", id: "pods", slot: "home", nodeID: "up", scene: `{"type":"metric","id":"up","value":"9"}`})
	if err != nil {
		t.Fatal(err)
	}
	if op.Op != surface.OpWidgetPatch || op.WidgetID != "pods" || op.NodeID != "up" || op.Node["value"] != "9" || op.Widget != nil {
		t.Fatalf("patch op = %+v", op)
	}
	op, err = buildWidgetOp(&widgetOpts{action: "remove", id: "pods", slot: "home"})
	if err != nil {
		t.Fatal(err)
	}
	if op.Op != surface.OpWidgetRemove || op.WidgetID != "pods" {
		t.Fatalf("remove op = %+v", op)
	}
	op, err = buildWidgetOp(&widgetOpts{action: "clear", slot: "home"})
	if err != nil {
		t.Fatal(err)
	}
	if op.Op != surface.OpWidgetClear || op.Widget != nil || op.WidgetID != "" {
		t.Fatalf("clear op = %+v", op)
	}
}

// The frame the CLI sends is the one the gateway's handler decodes.
func TestWidgetMessageRoundTripsThroughTheProtocol(t *testing.T) {
	op, err := buildWidgetOp(&widgetOpts{action: "put", id: "pods", slot: "home", title: "Pods", scene: `{"type":"metric","label":"Up","value":"3"}`})
	if err != nil {
		t.Fatal(err)
	}
	msg := widgetMessage(&protocol.SurfaceWidget{}, op)
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := protocol.ParseMessage(raw)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := parsed.(*protocol.SurfaceWidget)
	if !ok {
		t.Fatalf("parsed as %T", parsed)
	}
	if got.Type != protocol.TypeSurfaceWidget || got.Scope != surface.HomeScope || got.ID == "" {
		t.Fatalf("frame = %+v", got)
	}
	if got.Op.Op != surface.OpWidgetPut || got.Widget == nil || got.Widget.ID != "pods" || got.Widget.Title != "Pods" || got.Widget.Slot != "home" || got.Widget.Root["value"] != "3" {
		t.Fatalf("frame lost the op: %+v", got)
	}
}

// The subcommand spelling (`conduit widget put ...`) and the --action
// spelling (`conduit widget --action put ...`) accept the same flags and
// resolve to the same op inputs, so a crontab can use either form.
func TestWidgetSubcommandFormMatchesActionFlagForm(t *testing.T) {
	scene := `{"type":"metric","label":"Up","value":"3"}`
	parse := func(t *testing.T, args ...string) *widgetOpts {
		t.Helper()
		root := WidgetRootCmd()
		cmd, flags, err := root.Find(args)
		if err != nil {
			t.Fatalf("find %v: %v", args, err)
		}
		if err := cmd.ParseFlags(flags); err != nil {
			t.Fatalf("parse %v: %v", args, err)
		}
		return widgetFlags(cmd)
	}
	sub := parse(t, "put", "--id", "pods", "--span", "2", "--scene", scene)
	flag := parse(t, "--action", "put", "--id", "pods", "--span", "2", "--scene", scene)
	if sub.action != "put" || sub.id != "pods" || sub.span != 2 || sub.scene != scene {
		t.Fatalf("subcommand opts = %+v", sub)
	}
	if mustJSON(t, sub) != mustJSON(t, flag) {
		t.Fatalf("subcommand form = %+v, --action form = %+v", sub, flag)
	}
	if got := parse(t, "clear").action; got != "clear" {
		t.Fatalf("clear subcommand resolved action = %q", got)
	}
}

func TestWidgetSlotDefaultsToHome(t *testing.T) {
	// A script has no conversation, so its widgets are home tiles unless it
	// says otherwise.
	bare := &widgetOpts{action: "put", id: "pods"}
	if got := bare.resolvedSlot(); got != "home" {
		t.Fatalf("default slot = %q, want home", got)
	}
	docked := &widgetOpts{action: "put", id: "pods", slot: "dock"}
	if got := docked.resolvedSlot(); got != "dock" {
		t.Fatalf("explicit slot = %q, want dock", got)
	}
}
