package display

import (
	"context"
	"fmt"
	"strings"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// share shows one of the owner's home tiles to the household's members,
// read-only, or stops it (multi-user design 6.4, phase 4). Only the owner
// decides, in a live conversation: a scheduled turn (a tile refresh, a
// heartbeat) refreshes a shared tile but never shares one. The result
// warns about what members will see that the owner might not expect: a
// refresh schedule keeps writing to it, and the devices it names are
// shown to each member only as granted (the rest read "Unavailable").
func (t *WidgetTool) share(ctx context.Context, id string, args map[string]interface{}) *types.ToolResult {
	origin, ok := approval.OriginFrom(ctx)
	if !ok || !principal.IsOwner(ctx) || !origin.Interactive {
		return failure("forbidden", "only the owner can share a home tile, in their own live conversation")
	}
	if id == "" {
		return failure("missing_parameter", "id is required for share")
	}
	on, given := args["shared"].(bool)
	if !given {
		return failure("missing_parameter", "shared (true or false) is required for share")
	}
	info, err := t.hub.ShareHome(id, on)
	if err != nil {
		return failure("invalid_parameter", err.Error(), "Widget list shows the home tiles.")
	}
	content := fmt.Sprintf("Home tile %s is no longer shared with members.", id)
	if on {
		content = fmt.Sprintf("Home tile %s is shared with the household's members (read-only, on the home screen of each member whose home is on).", id)
	}
	if !info.Changed {
		content += " (It already was.)"
	}
	var warnings []string
	if on && info.Refreshes {
		warnings = append(warnings, "the tile has a refresh schedule: every refresh, which runs as you, writes to what members see, so keep private data off it")
	}
	if on && len(info.Entities) > 0 {
		warnings = append(warnings, fmt.Sprintf("the tile shows home devices (%s): each member sees only those granted to them, the others as \"Unavailable\"; text and values elsewhere on the tile are shown as they are",
			strings.Join(info.Entities, ", ")))
	}
	for _, w := range warnings {
		content += " WARNING: " + w + "."
	}
	return &types.ToolResult{Success: true, Content: content, Data: map[string]interface{}{
		"id": id, "shared": on, "warnings": warnings, "scope": surface.HomeScope,
	}}
}
