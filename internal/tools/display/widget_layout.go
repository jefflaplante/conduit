package display

import (
	"context"
	"encoding/json"
	"strings"

	"conduit/internal/principal"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// The Widget tool's layout actions (surface/page_layout.go,
// surface/home_rules.go): page_layout sets a home page's layout. They are
// the owner's: a change needs the owner in a live turn, never a scheduled
// one, since a layout is a choice about how the owner's screens look.

// layoutWriteAllowed reports whether this turn may change layouts.
func layoutWriteAllowed(ctx context.Context) bool {
	return principal.IsOwner(ctx) && types.LiveTurn(ctx)
}

func layoutForbidden() *types.ToolResult {
	return failure("forbidden", "page layouts and home rules can only be changed by the owner in their own live conversation")
}

// layoutParams adds the layout parameters to the Widget tool's schema.
func layoutParams(props map[string]interface{}) {
	props["layout"] = map[string]interface{}{
		"type": "object",
		"description": "page_layout: how the page's tiles are arranged. {\"kind\":\"grid\"} (or no layout): the plain grid (default). " +
			"{\"kind\":\"master\",\"side\":\"leading|trailing\",\"ratio\":0.5-0.75,\"hero\":\"<tile id, or empty for the page's first tile>\"}: one large tile beside the others stacked. " +
			"{\"kind\":\"columns\",\"widths\":[2 to 4 fractions adding up to 1]}: columns of stacked tiles; a tile goes in its column, else the shortest.",
	}
}

// layoutArg reads the layout argument: absent or null is the grid.
func layoutArg(args map[string]interface{}) (*surface.PageLayout, error) {
	v, given := args["layout"]
	if !given || v == nil {
		return nil, nil
	}
	if s, ok := v.(string); ok {
		return surface.ParsePageLayout([]byte(s))
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return surface.ParsePageLayout(raw)
}

func (t *WidgetTool) layoutAction(ctx context.Context, action string, args map[string]interface{}) *types.ToolResult {
	if p, _ := principal.From(ctx); p.IsMember() {
		return homeForbidden()
	}
	if !layoutWriteAllowed(ctx) {
		return layoutForbidden()
	}
	ref := pageArg(args)
	if ref == "" {
		return failure("missing_parameter", "page is required for page_layout")
	}
	layout, err := layoutArg(args)
	if err != nil {
		return failure("invalid_parameter", err.Error(), "Nothing was changed.")
	}
	page, res, err := t.hub.SetHomePageLayout(ref, layout)
	if err != nil {
		return t.pageFailure("invalid_parameter", err.Error())
	}
	what := "Page " + page.Name + " is now laid out as " + surface.DescribePageLayout(page.Base)
	if res.Unchanged {
		return &types.ToolResult{Success: true, Content: what + " already; nothing changed."}
	}
	extra := ""
	if !surface.SamePageLayout(page.Base, page.Layout) {
		extra = "A page rule takes precedence, so clients show it as " + surface.DescribePageLayout(page.Layout) + "."
	}
	return homeOutcome(strings.TrimSpace(what), res, extra)
}
