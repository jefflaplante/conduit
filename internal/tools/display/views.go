package display

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"conduit/internal/approval"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// Saved views in the Canvas and Widget tools (surface/views*.go). Views are
// the owner's, like the home screen: every view action takes the same
// authority as a home change (homeWriteAllowed). The one exception is the
// background turn the gateway starts when a client opens a canvas view,
// which may list and show views and nothing else. Results are short on
// purpose: one line and the field list, never a scene.

// viewsAllowed reports whether this turn may use the view action.
func viewsAllowed(ctx context.Context, action string) bool {
	if homeWriteAllowed(ctx) {
		return true
	}
	origin, ok := approval.OriginFrom(ctx)
	return ok && origin.Source == surface.ViewRefreshSource && (action == "show" || action == "views")
}

func viewsForbidden() *types.ToolResult {
	return failure("forbidden", "saved views can only be used from the owner's own conversation or a scheduled job")
}

// viewParams adds the arguments the view actions share.
func viewParams(props map[string]interface{}) {
	props["description"] = map[string]interface{}{
		"type":        "string",
		"description": "What the view shows, up to 200 characters (save, save_page).",
	}
	props["fields"] = map[string]interface{}{
		"type": "array",
		"items": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"id":   map[string]interface{}{"type": "string"},
				"note": map[string]interface{}{"type": "string"},
			},
			"required": []string{"id"},
		},
		"description": "The nodes that carry data, by node id, each with an optional note on what goes there (save; Widget put on a home tile, where [] clears them). Left out on save: every node with an id that holds data.",
	}
	props["data"] = map[string]interface{}{
		"type":        "object",
		"description": "New values: {\"<field id>\": {<props to change>}}. A prop replaces the node's prop of that name, null removes it; the node keeps its id and type (show, show_page; Widget patch on a home tile with fields).",
	}
}

// fieldsArg reads `fields`: an array of node ids or {id, note} objects, or
// the same as JSON text. nil means not given; an empty slice was given.
func fieldsArg(args map[string]interface{}) ([]surface.FieldSpec, error) {
	raw, ok := args["fields"]
	if !ok || raw == nil {
		return nil, nil
	}
	if s, isText := raw.(string); isText {
		s = strings.TrimSpace(s)
		if s == "" {
			return nil, nil
		}
		if !strings.HasPrefix(s, "[") {
			raw = strings.Split(s, ",")
		} else if err := json.Unmarshal([]byte(s), &raw); err != nil {
			return nil, fmt.Errorf("fields is a string but not a JSON array: %v", err)
		}
	}
	var items []interface{}
	switch v := raw.(type) {
	case []interface{}:
		items = v
	case []string:
		for _, s := range v {
			items = append(items, s)
		}
	default:
		return nil, fmt.Errorf("fields must be an array of node ids or {id, note} objects")
	}
	out := make([]surface.FieldSpec, 0, len(items))
	for i, item := range items {
		switch v := item.(type) {
		case string:
			out = append(out, surface.FieldSpec{ID: strings.TrimSpace(v)})
		case map[string]interface{}:
			id, _ := v["id"].(string)
			note, _ := v["note"].(string)
			out = append(out, surface.FieldSpec{ID: strings.TrimSpace(id), Note: note})
		default:
			return nil, fmt.Errorf("fields[%d] must be a node id or {id, note}", i)
		}
	}
	return out, nil
}

// viewInput reads the arguments of a save.
func viewInput(args map[string]interface{}) (surface.ViewInput, error) {
	fields, err := fieldsArg(args)
	if err != nil {
		return surface.ViewInput{}, err
	}
	return surface.ViewInput{
		Name:                stringArg(args, "name"),
		Description:         stringArg(args, "description"),
		Fields:              fields,
		RefreshInstructions: stringArg(args, "refresh_instructions"),
	}, nil
}

func viewFailure(err error) *types.ToolResult {
	return failure("invalid_parameter", err.Error(), "Nothing was changed.")
}

// warningsNote renders warnings for the end of a result line.
func warningsNote(warnings ...string) string {
	out := ""
	for _, w := range warnings {
		if w != "" {
			out += " WARNING: " + w + "."
		}
	}
	return out
}

// savedResult is the answer to a save: one line with the fields.
func savedResult(v *surface.View, warning string) *types.ToolResult {
	return &types.ToolResult{
		Success: true,
		Content: fmt.Sprintf("View %s saved (%s). Fields: %s. Show it again with show, name and only the data that changed.%s",
			v.Name, v.Kind, surface.FieldList(v.Fields), warningsNote(warning)),
		Data: map[string]interface{}{"name": v.Name, "kind": v.Kind, "fields": v.Fields},
	}
}

// canvasViewAction answers Canvas save, show, views and forget.
func (t *CanvasTool) canvasViewAction(ctx context.Context, action string, args map[string]interface{}) *types.ToolResult {
	if !viewsAllowed(ctx, action) {
		return viewsForbidden()
	}
	name := stringArg(args, "name")
	switch action {
	case "views":
		return viewsResult(t.hub)
	case "forget":
		if name == "" {
			return failure("missing_parameter", "name is required for forget")
		}
		v, err := t.hub.ForgetView(name)
		if err != nil {
			return viewFailure(err)
		}
		return &types.ToolResult{Success: true, Content: fmt.Sprintf("View %s (%s) forgotten.", v.Name, v.Kind)}
	}
	sessionKey := types.RequestSessionKey(ctx)
	if sessionKey == "" {
		return failure("no_session", "this call is not bound to a session, so there is no canvas")
	}
	if action == "save" {
		in, err := viewInput(args)
		if err != nil {
			return failure("invalid_parameter", err.Error())
		}
		v, warning, err := t.hub.SaveCanvasView(sessionKey, in)
		if err != nil {
			return viewFailure(err)
		}
		return savedResult(v, warning)
	}
	// show
	if name == "" {
		return failure("missing_parameter", "name is required for show")
	}
	data, err := surface.DataArg(args["data"])
	if err != nil {
		return failure("invalid_parameter", err.Error())
	}
	res, v, err := t.hub.ShowCanvasView(ctx, sessionKey, name, data)
	if err != nil {
		return viewFailure(err)
	}
	return &types.ToolResult{
		Success: true,
		Content: fmt.Sprintf("View %s on the canvas (rev %d). %s Fields: %s.%s",
			v.Name, res.Rev, deliveryNote(res.Delivered), surface.FieldList(v.Fields), warningsNote(res.Warnings...)),
		Data: map[string]interface{}{"rev": res.Rev, "delivered": res.Delivered, "name": v.Name},
	}
}

// viewsResult lists every view: name, kind, description and fields, one
// line each.
func viewsResult(hub *surface.Hub) *types.ToolResult {
	views, err := hub.Views()
	if err != nil {
		return failure("internal", err.Error())
	}
	if len(views) == 0 {
		return &types.ToolResult{Success: true, Content: "No saved views."}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d saved views (at most %d):", len(views), surface.MaxViews)
	for _, v := range views {
		fmt.Fprintf(&b, "\n- %s (%s)", v.Name, v.Kind)
		if v.Description != "" {
			b.WriteString(": " + v.Description)
		}
		if v.Kind == surface.ViewKindPage {
			b.WriteString(" [page " + v.PageName + "]")
		}
		b.WriteString(". Fields: " + surface.FieldList(v.Fields) + ".")
	}
	return &types.ToolResult{Success: true, Content: b.String()}
}

// widgetViewAction answers Widget save, show, save_page and show_page.
func (t *WidgetTool) widgetViewAction(ctx context.Context, action string, args map[string]interface{}) *types.ToolResult {
	// A tile or page view changes the home screen when shown, so it takes
	// a home change's authority throughout.
	if !homeWriteAllowed(ctx) {
		return homeForbidden()
	}
	name := stringArg(args, "name")
	switch action {
	case "save", "save_page":
		in, err := viewInput(args)
		if err != nil {
			return failure("invalid_parameter", err.Error())
		}
		if in.RefreshInstructions != "" {
			return failure("invalid_parameter", "refresh_instructions applies to canvas views; a tile keeps its own refresh_every and refresh_instructions")
		}
		var v *surface.View
		var warning string
		if action == "save" {
			id := stringArg(args, "id")
			if id == "" {
				return failure("missing_parameter", "id (the home tile) is required for save")
			}
			v, warning, err = t.hub.SaveTileView(id, in)
		} else {
			page := pageArg(args)
			if page == "" {
				return failure("missing_parameter", "page is required for save_page")
			}
			v, warning, err = t.hub.SavePageView(page, in)
		}
		if err != nil {
			return viewFailure(err)
		}
		return savedResult(v, warning)
	}
	if name == "" {
		return failure("missing_parameter", "name is required for "+action)
	}
	data, err := surface.DataArg(args["data"])
	if err != nil {
		return failure("invalid_parameter", err.Error())
	}
	if action == "show" {
		target := surface.TileTarget{ID: stringArg(args, "id"), Page: pageArg(args)}
		if _, given := args["order"]; given {
			order := intArg(args, "order")
			target.Order = &order
		}
		res, v, id, err := t.hub.ShowTileView(ctx, name, target, data)
		if err != nil {
			return viewFailure(err)
		}
		return homeOutcome(fmt.Sprintf("View %s shown as home tile %s", v.Name, id), res,
			t.whereIs(id)+" Fields: "+surface.FieldList(v.Fields)+".")
	}
	res, page, v, err := t.hub.ShowPageView(ctx, name, pageArg(args), data)
	if err != nil {
		return viewFailure(err)
	}
	return homeOutcome(fmt.Sprintf("View %s shown on page %s (%d tiles)", v.Name, page.Name, len(v.Tiles)), res,
		"Fields: "+surface.FieldList(v.Fields)+".")
}

// patchData answers Widget patch with `data`: new values for the fields
// of a home tile, nothing else of it restated.
func (t *WidgetTool) patchData(ctx context.Context, id string, raw interface{}) *types.ToolResult {
	if !homeWriteAllowed(ctx) {
		return homeForbidden()
	}
	data, err := surface.DataArg(raw)
	if err != nil {
		return failure("invalid_parameter", err.Error())
	}
	res, fields, err := t.hub.PatchHomeData(ctx, id, data)
	if err != nil {
		return failure("invalid_parameter", err.Error(), "Nothing was changed.")
	}
	return homeOutcome("Home tile "+id+" updated", res, "Fields: "+surface.FieldList(fields)+".")
}
