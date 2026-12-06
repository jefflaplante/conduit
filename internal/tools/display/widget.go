package display

import (
	"context"
	"strings"

	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// WidgetTool pins small persistent tiles to a rich client's dock.
type WidgetTool struct {
	hub *surface.Hub
}

// NewWidgetTool returns the Widget tool, or nil when the surface service
// is off.
func NewWidgetTool(services *types.ToolServices) types.Tool {
	if services == nil || services.Surface == nil {
		return nil
	}
	return &WidgetTool{hub: services.Surface}
}

func (t *WidgetTool) Name() string { return "Widget" }

func (t *WidgetTool) Description() string {
	return "Pin small, persistent widgets to the user's interface (a rich client's dock). " +
		"Use a widget for something worth keeping in view across turns: an on-call status, a deploy's progress, a number being watched. " +
		"Widgets stay until removed, so keep them few and current, and remove one when it stops being useful. " +
		"`put` creates or replaces a widget by id, `patch` swaps one node inside it, `remove` unpins it, `clear` unpins all, `list` shows what is pinned. " +
		"Widget scenes use the same node types as the Canvas tool; keep them compact (a metric, a gauge, a short status_list). " +
		"The home screen is yours to arrange when the user asks: a widget with slot `home` is a tile on the client's home screen. " +
		"The client starts with built-in tiles whose ids are " + strings.Join(HomeTileIDs, ", ") + "; put a widget with one of those ids to fill or redesign that tile, put any other id to add a tile, set `order` to arrange tiles (lowest first), and put with `hidden` true to take a tile off the home screen (remove the widget to bring a built-in tile back)."
}

// HomeTileIDs are the built-in home-screen tiles a rich client starts with.
// A home-slot widget with one of these ids takes that tile over.
var HomeTileIDs = []string{"weather", "calendar", "markets", "news", "system"}

func (t *WidgetTool) Parameters() map[string]interface{} {
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"action": map[string]interface{}{
				"type":        "string",
				"enum":        []string{"put", "patch", "remove", "clear", "list"},
				"description": "put: create or replace widget `id` with `root`. patch: replace node `node_id` inside widget `id` with `node`. remove: unpin widget `id`. clear: unpin all. list: return pinned widgets.",
			},
			"id": map[string]interface{}{
				"type":        "string",
				"description": "Stable widget id, e.g. \"deploy-status\" (put, patch, remove).",
			},
			"title": map[string]interface{}{
				"type":        "string",
				"description": "Short widget title (put only).",
			},
			"slot": map[string]interface{}{
				"type":        "string",
				"enum":        surface.WidgetSlots,
				"description": "Preferred placement (put only). Default dock. home = a tile on the home screen.",
			},
			"order": map[string]interface{}{
				"type":        "integer",
				"description": "Position among tiles in the same slot, lowest first (put only).",
			},
			"hidden": map[string]interface{}{
				"type":        "boolean",
				"description": "Hide the tile with this id instead of showing it (put only); `root` may be omitted.",
			},
			"root": map[string]interface{}{
				"type":        "object",
				"description": "Root node of the widget scene (put only).",
			},
			"node_id": map[string]interface{}{
				"type":        "string",
				"description": "Id of the node to replace (patch only).",
			},
			"node": map[string]interface{}{
				"type":        "object",
				"description": "Replacement node (patch only).",
			},
		},
		"required": []string{"action"},
	}
}

func (t *WidgetTool) Execute(ctx context.Context, args map[string]interface{}) (*types.ToolResult, error) {
	id := stringArg(args, "id")
	switch action := stringArg(args, "action"); action {
	case "put":
		root, err := nodeArg(args, "root")
		if err != nil {
			return failure("invalid_parameter", err.Error()), nil
		}
		hidden, _ := args["hidden"].(bool)
		if root == nil && hidden {
			// A hidden tile shows nothing; give it the smallest valid scene.
			root = surface.Node{"type": "spacer", "size": float64(0)}
		}
		if id == "" || root == nil {
			return failure("missing_parameter", "id and root are required for put"), nil
		}
		what := "Widget " + id + " pinned"
		if hidden {
			what = "Tile " + id + " hidden"
		}
		return apply(ctx, t.hub, what, &surface.Op{
			Op: surface.OpWidgetPut,
			Widget: &surface.Widget{
				ID: id, Title: stringArg(args, "title"), Slot: stringArg(args, "slot"),
				Order: intArg(args, "order"), Hidden: hidden, Root: root,
			},
		}), nil

	case "patch":
		node, err := nodeArg(args, "node")
		if err != nil {
			return failure("invalid_parameter", err.Error()), nil
		}
		nodeID := stringArg(args, "node_id")
		if id == "" || nodeID == "" || node == nil {
			return failure("missing_parameter", "id, node_id and node are required for patch"), nil
		}
		return apply(ctx, t.hub, "Widget "+id+" updated", &surface.Op{
			Op: surface.OpWidgetPatch, WidgetID: id, NodeID: nodeID, Node: node,
		}), nil

	case "remove":
		if id == "" {
			return failure("missing_parameter", "id is required for remove"), nil
		}
		return apply(ctx, t.hub, "Widget "+id+" removed", &surface.Op{Op: surface.OpWidgetRemove, WidgetID: id}), nil

	case "clear":
		return apply(ctx, t.hub, "All widgets removed", &surface.Op{Op: surface.OpWidgetClear}), nil

	case "list":
		return snapshotResult(ctx, t.hub, func(snap *surface.Op) interface{} {
			widgets := snap.Widgets
			if widgets == nil {
				widgets = []*surface.Widget{}
			}
			return map[string]interface{}{"rev": snap.Rev, "widgets": widgets}
		}), nil

	default:
		return failure("invalid_parameter", "action must be one of: put, patch, remove, clear, list").
			WithParameter("action", action).
			WithAvailableValues([]string{"put", "patch", "remove", "clear", "list"}), nil
	}
}

// GetUsageExamples implements types.UsageExampleProvider.
func (t *WidgetTool) GetUsageExamples() []types.ToolExample {
	return []types.ToolExample{
		{
			Name:        "Pin a deploy tracker",
			Description: "Keep a rollout's progress in view",
			Args: map[string]interface{}{
				"action": "put",
				"id":     "deploy-status",
				"title":  "Rollout",
				"root": map[string]interface{}{
					"type": "stack", "axis": "v", "gap": 6,
					"children": []interface{}{
						map[string]interface{}{"type": "progress", "id": "pct", "label": "3 of 8 pods", "value": 0.375},
						map[string]interface{}{"type": "text", "id": "note", "value": "canary healthy", "style": "caption", "tone": "ok"},
					},
				},
			},
			Expected: "A widget appears in the dock",
		},
		{
			Name:        "Advance it",
			Description: "Update the progress bar only",
			Args: map[string]interface{}{
				"action":  "patch",
				"id":      "deploy-status",
				"node_id": "pct",
				"node":    map[string]interface{}{"type": "progress", "label": "8 of 8 pods", "value": 1, "tone": "ok"},
			},
			Expected: "The bar fills",
		},
	}
}

// SelfTest implements types.SelfTester.
func (t *WidgetTool) SelfTest(_ context.Context, _ *types.SelfTestOptions) *types.SelfTestResult {
	return selfTest(t.hub, "Widget", []string{"put", "patch", "remove", "clear", "list"})
}
