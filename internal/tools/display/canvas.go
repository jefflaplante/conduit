package display

import (
	"context"
	"strings"

	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// CanvasTool draws the large work area of a rich client.
type CanvasTool struct {
	hub *surface.Hub
}

// NewCanvasTool returns the Canvas tool, or nil when the surface service is
// off (the registry skips nil tools).
func NewCanvasTool(services *types.ToolServices) types.Tool {
	if services == nil || services.Surface == nil {
		return nil
	}
	return &CanvasTool{hub: services.Surface}
}

var canvasActions = []string{"set", "patch", "clear", "get", "templates", "describe", "save", "show", "views", "forget"}

func (t *CanvasTool) Name() string { return "Canvas" }

func (t *CanvasTool) Description() string {
	return "Draw on the user's canvas: the large visual work area of a rich client. " +
		"Use it for anything better seen than read (dashboards, topologies, timelines, incident views, comparisons). " +
		"You describe a scene as typed nodes; the client renders them in its own visual style, so never send colors, HTML or code. " +
		"You decide the layout: arrange and size the nodes however best fits what you are showing. " +
		"`set` replaces the whole canvas, `patch` swaps one node by id (cheap live updates), `clear` empties it, `get` returns what is shown, `templates` lists optional ready-made layouts the client offers, `describe` returns the properties of the node types you name and the guides (it draws nothing). " +
		"To show a picture (a chart you rendered, a screenshot, a photo, a diagram, an SVG) put an `image` node on the canvas with `path` to the file in your workspace, or `url`. " +
		"`save`/`show`/`views`/`forget`: saved views, shown again with only the changed `data` (guide `views`). " +
		"The canvas is a view, not a record: keep conclusions in your text reply too. " +
		"Whether anyone is looking: when a canvas is attached to the conversation you are answering, your instructions contain a Display section saying so. " +
		"Without that section nobody is watching a canvas right now (a scene you set is kept and shown if a client connects later), so answer in text.\n\n" +
		surface.SchemaIndex()
}

// MemberDescription implements types.MemberToolDefinition: the Canvas for
// a household member (multi-user phase 2). It lists only the built-in node
// types, never those the owner's clients declared, and names no workspace
// files (a member's image nodes take a url only).
func (t *CanvasTool) MemberDescription() string {
	return "Draw on the canvas of this conversation: the large visual work area of a rich client. " +
		"Use it for anything better seen than read (a plan, a comparison, a timeline). " +
		"You describe a scene as typed nodes; the client renders them in its own visual style, so never send colors, HTML or code. " +
		"`set` replaces the whole canvas, `patch` swaps one node by id, `clear` empties it, `get` returns what is shown, `templates` lists optional ready-made layouts the client offers, `describe` returns the properties of the node types you name and the guides (it draws nothing). " +
		"To show a picture from the web put an `image` node with `url` on the canvas. " +
		"The canvas is a view, not a record: keep conclusions in your text reply too. " +
		"When a canvas is attached to the conversation you are answering, your instructions contain a Display section saying so; without it, answer in text.\n\n" +
		surface.SchemaIndexBuiltin()
}

// MemberParameters implements types.MemberToolDefinition (nil: the same
// parameters as the owner's).
func (t *CanvasTool) MemberParameters() map[string]interface{} { return nil }

func (t *CanvasTool) Parameters() map[string]interface{} {
	props := map[string]interface{}{
		"action": map[string]interface{}{
			"type":        "string",
			"enum":        canvasActions,
			"description": "set: replace the canvas with `root`. patch: replace the node `node_id` with `node`. clear: empty the canvas. get: return the current canvas. templates: list the client's optional ready-made layouts. describe: return the properties of the node types in `nodes` and the guide in `guide`. save, show, views, forget: saved views (guide views).",
		},
		"title": map[string]interface{}{
			"type":        "string",
			"description": "Canvas title (set only).",
		},
		"root": map[string]interface{}{
			"type":        "object",
			"description": "Root node of the scene (set only). Give ids to nodes you intend to patch.",
		},
		"node_id": map[string]interface{}{
			"type":        "string",
			"description": "Id of the node to replace (patch only).",
		},
		"node": map[string]interface{}{
			"type":        "object",
			"description": "Replacement node (patch only). It keeps node_id unless it sets its own id.",
		},
		"name": map[string]interface{}{"type": "string", "description": "View name (save, show, forget)."},
	}
	describeParams(props)
	viewParams(props)
	return map[string]interface{}{
		"type":       "object",
		"properties": props,
		"required":   []string{"action"},
	}
}

func (t *CanvasTool) Execute(ctx context.Context, args map[string]interface{}) (*types.ToolResult, error) {
	switch action := stringArg(args, "action"); action {
	case "set":
		root, err := nodeArg(args, "root")
		if err != nil {
			return failure("invalid_parameter", err.Error()), nil
		}
		if root == nil {
			return failure("missing_parameter", "root is required for set"), nil
		}
		if res := resolveImages(ctx, t.hub, root); res != nil {
			return res, nil
		}
		return apply(ctx, t.hub, "Canvas set", &surface.Op{
			Op:     surface.OpCanvasSet,
			Canvas: &surface.Canvas{Title: stringArg(args, "title"), Root: root},
		}), nil

	case "patch":
		node, err := nodeArg(args, "node")
		if err != nil {
			return failure("invalid_parameter", err.Error()), nil
		}
		nodeID := stringArg(args, "node_id")
		if node == nil || nodeID == "" {
			return failure("missing_parameter", "node_id and node are required for patch"), nil
		}
		if res := resolveImages(ctx, t.hub, node); res != nil {
			return res, nil
		}
		return apply(ctx, t.hub, "Canvas node "+nodeID+" updated", &surface.Op{
			Op: surface.OpCanvasPatch, NodeID: nodeID, Node: node,
		}), nil

	case "clear":
		return apply(ctx, t.hub, "Canvas cleared", &surface.Op{Op: surface.OpCanvasClear}), nil

	case "get":
		return snapshotResult(ctx, t.hub, func(snap *surface.Op) interface{} {
			return map[string]interface{}{"rev": snap.Rev, "canvas": snap.Canvas}
		}), nil

	case "templates":
		return templatesResult(ctx, t.hub), nil

	case "describe":
		return describeResult(ctx, args), nil

	case "save", "show", "views", "forget":
		return t.canvasViewAction(ctx, action, args), nil

	default:
		return failure("invalid_parameter", "action must be one of: "+strings.Join(canvasActions, ", ")).
			WithParameter("action", action).
			WithAvailableValues(canvasActions), nil
	}
}

// GetUsageExamples implements types.UsageExampleProvider.
func (t *CanvasTool) GetUsageExamples() []types.ToolExample {
	return []types.ToolExample{
		{
			Name:        "Service overview",
			Description: "Replace the canvas with a small dashboard",
			Args: map[string]interface{}{
				"action": "set",
				"title":  "Service alpha",
				"root": map[string]interface{}{
					"type": "stack", "axis": "v", "gap": 12,
					"children": []interface{}{
						map[string]interface{}{"type": "grid", "columns": 2, "children": []interface{}{
							map[string]interface{}{"type": "gauge", "id": "cpu", "label": "CPU", "value": 61, "max": 100, "unit": "%"},
							map[string]interface{}{"type": "metric", "id": "p99", "label": "p99 latency", "value": "182", "unit": "ms", "trend": "up", "tone": "warn"},
						}},
						map[string]interface{}{"type": "status_list", "items": []interface{}{
							map[string]interface{}{"label": "api", "state": "ok"},
							map[string]interface{}{"label": "worker", "state": "crit", "detail": "restarting"},
						}},
					},
				},
			},
			Expected: "The client renders the dashboard",
		},
		{
			Name:        "Your own layout",
			Description: "A wide chart beside a narrow log, sized with span and height",
			Args: map[string]interface{}{
				"action": "set",
				"title":  "Deploy alpha",
				"root": map[string]interface{}{
					"type": "grid", "columns": 12, "gap": 12,
					"children": []interface{}{
						map[string]interface{}{"type": "chart", "span": 8, "height": 260, "kind": "area", "title": "Requests",
							"series": []interface{}{map[string]interface{}{"name": "rps", "values": []interface{}{12, 18, 31, 27, 40}}}},
						map[string]interface{}{"type": "log", "span": 4, "height": 260, "lines": []interface{}{
							map[string]interface{}{"level": "info", "text": "rollout started"},
						}},
						map[string]interface{}{"type": "stack", "axis": "h", "span": 12, "gap": 12, "children": []interface{}{
							map[string]interface{}{"type": "metric", "grow": 1, "label": "Errors", "value": "0.2", "unit": "%"},
							map[string]interface{}{"type": "metric", "grow": 1, "label": "p99", "value": "182", "unit": "ms"},
							map[string]interface{}{"type": "action", "action_id": "rollback", "label": "Roll back", "confirm": "Roll back the deploy?"},
						}},
					},
				},
			},
			Expected: "The client lays the scene out as described, reflowing on a narrow screen",
		},
		{
			Name:        "Live update",
			Description: "Change one gauge without resending the scene",
			Args: map[string]interface{}{
				"action":  "patch",
				"node_id": "cpu",
				"node":    map[string]interface{}{"type": "gauge", "label": "CPU", "value": 93, "max": 100, "unit": "%", "tone": "crit"},
			},
			Expected: "Only the cpu gauge changes",
		},
	}
}

// SelfTest implements types.SelfTester.
func (t *CanvasTool) SelfTest(_ context.Context, _ *types.SelfTestOptions) *types.SelfTestResult {
	return selfTest(t.hub, "Canvas", canvasActions)
}
