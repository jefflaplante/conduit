package display

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// WidgetTool pins small persistent tiles to a rich client's dock.
type WidgetTool struct {
	hub *surface.Hub
	// approvals asks the owner to confirm sharing a tile (widget_share.go).
	approvals approval.Requester
}

// NewWidgetTool returns the Widget tool, or nil when the surface service
// is off.
func NewWidgetTool(services *types.ToolServices) types.Tool {
	if services == nil || services.Surface == nil {
		return nil
	}
	return &WidgetTool{hub: services.Surface, approvals: services.Approvals}
}

var widgetActions = []string{"put", "patch", "remove", "clear", "list", "describe", "place", "pages", "page_set", "page_remove", "save", "show", "save_page", "show_page", "pending", "resolve", "page_layout", "rules", "rule_set", "rule_remove", "rule_explain", "reset"}

func (t *WidgetTool) Name() string { return "Widget" }

func (t *WidgetTool) Description() string {
	return "Pin small, persistent widgets to the user's interface (a rich client's dock). " +
		"A Display section in your instructions says when a rich client is attached to this conversation and whether it shows the home screen; home tiles can be updated either way, because they are saved. " +
		"Use a widget for something worth keeping in view across turns: an on-call status, a deploy's progress, a number being watched. " +
		"Widgets stay until removed, so keep them few and current, and remove one when it stops being useful. " +
		"`put` creates or replaces a widget by id, `patch` swaps one node inside it, `remove` unpins it, `clear` unpins all, `list` shows what is pinned. " +
		"Widget scenes use the same node types as the Canvas tool; keep them compact (a metric, a gauge, a short status_list). " +
		"`describe` returns the properties of the node types in `nodes` and the guide in `guide` (" + strings.Join(surface.GuideNames(), ", ") + "), exactly as on the Canvas tool: use it before you first build with a node type, and read guide `weather` before a weather tile. " +
		"Link what a tile shows to its source: a news tile is a stack of `link` nodes (headline as label, the story's own address as href, the outlet as detail), and any node, timeline event, status_list item or table row can carry an address the user opens in their browser. " +
		"The home screen is yours to arrange when the user asks: a widget with slot `home` is a tile on the client's home screen. " +
		"Home tiles belong to the gateway, not to this conversation: they are saved, survive restarts and show on all of the owner's devices. " +
		"The client starts with built-in tiles whose ids are " + strings.Join(HomeTileIDs, ", ") + "; put a widget with one of those ids to fill or redesign that tile, put any other id to add a tile, set `order` to arrange tiles (lowest first), set `span` to make a tile 2, 3 or 4 columns wide when its content needs the room (a table with several columns, a list of long lines; a tile is one column, roughly 40 characters, by default), `width` fixed for a tile that reads badly stretched, `max_height` for a long list that should scroll inside its tile, and put with `hidden` true to take a tile off the home screen (remove the widget to bring a built-in tile back). " +
		"To keep a home tile current, pass `refresh_every` (5m, 10m, 15m, 20m, 30m, 1h, 2h, 3h, 4h, 6h, 8h, 12h, 1d, or a five-field cron expression) with `refresh_instructions` saying what to fetch and how to show it; the gateway then re-runs you on that schedule to update the tile. " +
		"Each refresh is a full turn, so choose the slowest interval that keeps the tile useful. `refresh_every` \"off\" stops it; a put without it leaves the schedule as it is. " +
		"The home screen has 1 to 16 pages: `pages` lists them, `page_set` adds, renames or moves one, `page_remove` removes one; `put` with `page` puts a tile on a page (without `page` or `order` it keeps them) and `place` moves a tile (built-in ones too) without restating it, `page_layout` arranges a page as a grid (default), a master tile beside the others, or columns. A page is named by id, number or name. " +
		"Home rules are standing wishes about where tiles go and how they are sized (\"Acme tiles on page Music, 2 wide\"): `rules` lists them, `rule_set` adds or replaces one, `rule_remove` removes one, `rule_explain` says where a tile's page, order, size come from. A rule takes precedence over your puts; a tile the user placed by hand keeps their choice until `reset`. " +
		"`save`/`show`/`save_page`/`show_page`: saved views; `patch` with `data` updates a home tile's fields (guide `views`). " +
		"`pending`/`resolve`: the list row actions you handle yourself (`agent: true`; guide `lists`)."
}

// MemberHomeDescription implements types.MemberHomeToolDefinition: the
// Widget tool for a household member whose home is on (phase 4).
func (t *WidgetTool) MemberHomeDescription() string {
	return "Pin small, persistent widgets to this conversation in a rich client's dock, or to your own home screen. " +
		"Use a widget for something worth keeping in view across turns: a timer, a short checklist, a number being watched. " +
		"Widgets stay until removed, so keep them few and current. " +
		"`put` creates or replaces a widget by id, `patch` swaps one node inside it, `remove` unpins it, `clear` unpins all, `list` shows what is pinned. " +
		"Widget scenes use the same node types as the Canvas tool; keep them compact. " +
		"`describe` returns the properties of the node types in `nodes` and the guide in `guide` (" + strings.Join(surface.GuideNames(), ", ") + "). " +
		"A widget with slot `home` is a tile on the user's own home screen, saved and shown on all of their devices; set `order` to arrange tiles and `span` (1 to 4) for wide content. " +
		"Tiles whose id starts with `" + surface.SharedTilePrefix + "` are shared by the owner and read-only. " +
		"Pages, saved views and refresh schedules are not available."
}

// MemberDescription implements types.MemberToolDefinition: the Widget
// tool for a household member (multi-user phase 2), who pins widgets to
// their own conversation only; the home screen is the owner's.
func (t *WidgetTool) MemberDescription() string {
	return "Pin small, persistent widgets to this conversation in a rich client's dock. " +
		"Use a widget for something worth keeping in view across turns: a timer, a short checklist, a number being watched. " +
		"Widgets stay until removed, so keep them few and current. " +
		"`put` creates or replaces a widget by id, `patch` swaps one node inside it, `remove` unpins it, `clear` unpins all, `list` shows what is pinned. " +
		"Widget scenes use the same node types as the Canvas tool; keep them compact. " +
		"`describe` returns the properties of the node types in `nodes` and the guide in `guide` (" + strings.Join(surface.GuideNames(), ", ") + "). " +
		"There is no home screen here: slot `home`, pages, saved views and refresh schedules are not available."
}

// MemberParameters implements types.MemberToolDefinition (nil: the same
// parameters as the owner's).
func (t *WidgetTool) MemberParameters() map[string]interface{} { return nil }

// HomeTileIDs are the built-in home-screen tiles a rich client starts with.
// A home-slot widget with one of these ids takes that tile over.
var HomeTileIDs = surface.HomeBuiltInTiles

func (t *WidgetTool) Parameters() map[string]interface{} {
	props := map[string]interface{}{
		"action": map[string]interface{}{
			"type":        "string",
			"enum":        widgetActions,
			"description": "put: create or replace widget `id` with `root`. patch: replace node `node_id` inside widget `id` with `node`, or `data` for a home tile's fields. remove: unpin widget `id`. clear: unpin all. list: return pinned widgets. describe: return the properties of the node types in `nodes` and the guide in `guide`. Home only: place: move tile `id` to `page`/`order`/`span`. pages: list pages. page_set: add page `name` (at `number`), or with `page` rename/move it. page_remove: remove `page` (tiles go to page 1). page_layout: set `page`'s `layout`. rules: list the home rules. rule_set: add or replace `rule` (at `position`). rule_remove: remove rule `id`. rule_explain: where each property of home tile `id` comes from. reset: drop the user's own placement of tile `id` or of `page`. save, show, save_page, show_page: saved views (guide views). pending: list row actions waiting for you, on home tile `id` or all. resolve: end them with `results` (guide lists).",
		},
		"id": map[string]interface{}{
			"type":        "string",
			"description": "Stable widget id, e.g. \"deploy-status\" (put, patch, remove, place).",
		},
		"title": map[string]interface{}{
			"type":        "string",
			"description": "Short widget title (put only).",
		},
		"slot": map[string]interface{}{
			"type":        "string",
			"enum":        surface.WidgetSlots,
			"description": "Preferred placement. Default dock. home = a tile on the saved home screen; also pass it with patch, remove or clear to act on home tiles.",
		},
		"order": map[string]interface{}{
			"type":        "integer",
			"description": "Position among tiles in the same slot (home: on the same page), lowest first (put, place). A home put without it keeps the tile's order.",
		},
		"span": map[string]interface{}{
			"type":        "integer",
			"minimum":     1,
			"maximum":     surface.MaxHomeSpan,
			"description": "Home tiles only (put, place): width in columns of the home grid, 1 (default) to 4. A put without it keeps the tile's width. A narrow screen shows a wide tile at full width.",
		},
		"hidden": map[string]interface{}{
			"type":        "boolean",
			"description": "Hide the tile with this id instead of showing it (put only); `root` may be omitted.",
		},
		"refresh_every": map[string]interface{}{
			"type":        "string",
			"description": "Home tiles only (put, show): how often the gateway refreshes the tile. An interval, a five-field cron expression, or \"off\".",
		},
		"refresh_instructions": map[string]interface{}{
			"type":        "string",
			"description": "Home tiles only (put): what the refreshing turn should fetch and how the tile should show it. Required the first time refresh_every is set.",
		},
		"root": map[string]interface{}{
			"type":        "object",
			"description": "Root node of the widget scene (put only).",
		},
		"page": map[string]interface{}{
			"type":        "string",
			"description": "Home page: its id, number (\"2\") or name (put, place, page_set, page_remove). A put without it keeps the tile's page; a new tile goes on page 1.",
		},
		"name": map[string]interface{}{
			"type":        "string",
			"description": "Page name, up to 24 characters (page_set); view name (views).",
		},
		"number": map[string]interface{}{
			"type":        "integer",
			"minimum":     1,
			"maximum":     surface.MaxHomePages,
			"description": "Page position, 1 = first (page_set).",
		},
		"node_id": map[string]interface{}{
			"type":        "string",
			"description": "Id of the node to replace (patch only).",
		},
		"node": map[string]interface{}{
			"type":        "object",
			"description": "Replacement node (patch only).",
		},
	}
	describeParams(props)
	sizeParams(props)
	layoutParams(props)
	ruleParams(props)
	viewParams(props)
	resolveParams(props)
	return map[string]interface{}{
		"type":       "object",
		"properties": props,
		"required":   []string{"action"},
	}
}

func (t *WidgetTool) Execute(ctx context.Context, args map[string]interface{}) (*types.ToolResult, error) {
	id := stringArg(args, "id")
	slot := stringArg(args, "slot")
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
		if res := resolveImages(ctx, t.hub, root); res != nil {
			return res, nil
		}
		what := "Widget " + id + " pinned"
		if hidden {
			what = "Tile " + id + " hidden"
		}
		widget := &surface.Widget{
			ID: id, Title: stringArg(args, "title"), Slot: slot,
			Order: intArg(args, "order"), Hidden: hidden, Root: root,
		}
		every := stringArg(args, "refresh_every")
		span := intArg(args, "span")
		if slot != surface.HomeScope {
			if span != 0 {
				return failure("invalid_parameter", "span applies only to home tiles (slot \"home\"); inside a scene, size nodes with their own span, width and height"), nil
			}
			if every != "" || stringArg(args, "refresh_instructions") != "" {
				return failure("invalid_parameter", "refresh_every and refresh_instructions apply only to home tiles (slot \"home\")"), nil
			}
			if pageArg(args) != "" {
				return failure("invalid_parameter", "page applies only to home tiles (slot \"home\")"), nil
			}
			if _, given := args["fields"]; given {
				return failure("invalid_parameter", "fields apply only to home tiles (slot \"home\")"), nil
			}
			if sizeGiven(args) {
				return failure("invalid_parameter", "width, max_width, max_height and compact apply only to home tiles (slot \"home\")"), nil
			}
			return apply(ctx, t.hub, what, &surface.Op{Op: surface.OpWidgetPut, Widget: widget}), nil
		}
		if every != "" {
			widget.Refresh = &surface.Refresh{Every: every, Instructions: stringArg(args, "refresh_instructions")}
		} else if stringArg(args, "refresh_instructions") != "" {
			return failure("missing_parameter", "refresh_instructions was given without refresh_every"), nil
		}
		if _, given := args["span"]; given && (span < 1 || span > surface.MaxHomeSpan) {
			return failure("invalid_parameter", fmt.Sprintf("span must be 1 to %d columns", surface.MaxHomeSpan)), nil
		}
		widget.Span = span
		widget.Page = pageArg(args)
		fields, err := fieldsArg(args)
		if err != nil {
			return failure("invalid_parameter", err.Error()), nil
		}
		widget.Fields = surface.FieldsFromSpecs(fields)
		if !hidden {
			what = "Home tile " + id + " saved"
		}
		if p, _ := principal.From(ctx); p.IsMember() && sizeGiven(args) {
			return failure("invalid_parameter", "width, max_width, max_height and compact apply only to the owner's home screen"), nil
		}
		return applyHomeChains(ctx, t.hub, t.approvals, what, &surface.Op{Op: surface.OpWidgetPut, Widget: widget, Size: sizeArg(args)}), nil

	case "patch":
		if raw, given := args["data"]; given && raw != nil {
			if _, has := args["node"]; has || stringArg(args, "node_id") != "" {
				return failure("invalid_parameter", "patch takes either data (new field values) or node_id and node, not both"), nil
			}
			if id == "" {
				return failure("missing_parameter", "id is required for patch"), nil
			}
			return t.patchData(ctx, slot, id, raw), nil
		}
		node, err := nodeArg(args, "node")
		if err != nil {
			return failure("invalid_parameter", err.Error()), nil
		}
		nodeID := stringArg(args, "node_id")
		if id == "" || nodeID == "" || node == nil {
			return failure("missing_parameter", "id, node_id and node are required for patch"), nil
		}
		if res := resolveImages(ctx, t.hub, node); res != nil {
			return res, nil
		}
		op := &surface.Op{Op: surface.OpWidgetPatch, WidgetID: id, NodeID: nodeID, Node: node}
		if t.onHome(ctx, slot, id) {
			return applyHomeChains(ctx, t.hub, t.approvals, "Home tile "+id+" updated", op), nil
		}
		return apply(ctx, t.hub, "Widget "+id+" updated", op), nil

	case "remove":
		if id == "" {
			return failure("missing_parameter", "id is required for remove"), nil
		}
		op := &surface.Op{Op: surface.OpWidgetRemove, WidgetID: id}
		if t.onHome(ctx, slot, id) {
			return applyHome(ctx, t.hub, "Home tile "+id+" removed", op), nil
		}
		return apply(ctx, t.hub, "Widget "+id+" removed", op), nil

	case "clear":
		if slot == surface.HomeScope {
			return applyHome(ctx, t.hub, "All home tiles removed", &surface.Op{Op: surface.OpWidgetClear}), nil
		}
		return apply(ctx, t.hub, "All widgets of this conversation removed (home tiles are untouched)", &surface.Op{Op: surface.OpWidgetClear}), nil

	case "describe":
		return describeResult(ctx, args), nil

	case "place", "pages", "page_set", "page_remove":
		return t.pageAction(ctx, action, args), nil

	case "page_layout", "rules", "rule_set", "rule_remove", "rule_explain", "reset":
		return t.layoutAction(ctx, action, args), nil

	case "save", "show", "save_page", "show_page":
		return t.widgetViewAction(ctx, action, args), nil

	case "share":
		return t.share(ctx, id, args), nil

	case "pending":
		return t.pendingItems(ctx, id), nil

	case "resolve":
		return t.resolveItems(ctx, args), nil

	case "list":
		sessionKey := types.RequestSessionKey(ctx)
		if sessionKey == "" {
			return failure("no_session", "this call is not bound to a session"), nil
		}
		snap := t.hub.Store().Snapshot(sessionKey)
		widgets := snap.Widgets
		if widgets == nil {
			widgets = []*surface.Widget{}
		}
		listing := map[string]interface{}{"rev": snap.Rev, "widgets": widgets}
		// The owner's home screen is the owner's: a member's turn lists its
		// own conversation's widgets and, with home on, its own home
		// screen (phase 4), never the owner's.
		p, _ := principal.From(ctx)
		if p.IsMember() && principal.HomeEnabled(ctx, p) {
			if home, err := t.hub.MemberHomeView(p.ID, nil); err == nil || home != nil {
				listing["home"] = home.Widgets
			}
		}
		if !p.IsMember() {
			home, pages, err := t.homeList()
			if err != nil {
				return failure("internal", err.Error()), nil
			}
			listing["home"] = home
			listing["home_pages"] = pages
			listing["home_built_ins"] = HomeTileIDs
		}
		raw, err := json.Marshal(listing)
		if err != nil {
			return failure("internal", "could not encode the widget list: "+err.Error()), nil
		}
		return &types.ToolResult{Success: true, Content: string(raw)}, nil

	default:
		return failure("invalid_parameter", "action must be one of: "+strings.Join(widgetActions, ", ")).
			WithParameter("action", action).
			WithAvailableValues(widgetActions), nil
	}
}

// onHome decides whether a patch or remove is aimed at a home tile: when
// the call says so, or when this conversation has no widget with that id
// and the home screen does.
func (t *WidgetTool) onHome(ctx context.Context, slot, id string) bool {
	if slot == surface.HomeScope {
		return true
	}
	if slot != "" {
		return false
	}
	for _, w := range t.hub.Store().Snapshot(types.RequestSessionKey(ctx)).Widgets {
		if w.ID == id {
			return false
		}
	}
	// A member's turn never probes the owner's home screen for an id,
	// only their own home (phase 4).
	if p, _ := principal.From(ctx); p.IsMember() {
		if !principal.HomeEnabled(ctx, p) {
			return false
		}
		_, ok := t.hub.MemberHomeWidget(p.ID, id)
		return ok
	}
	_, ok := t.hub.HomeWidget(id)
	return ok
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
	return selfTest(t.hub, "Widget", widgetActions)
}
