package display

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"conduit/internal/principal"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// Widget actions "pending" and "resolve": the agent's side of the list
// row actions it handles (`agent: true` on a list action). The owner's
// only: the rows are on the owner's home screen.

// maxResolveResults bounds one resolve call.
const maxResolveResults = 100

func resolveParams(props map[string]interface{}) {
	props["results"] = map[string]interface{}{
		"type":        "array",
		"description": "resolve only: one entry per row action you were handed. status \"done\": carried out; an optional `reason` says in one short sentence what you did, and the owner reads it on the row when the row stays in view. status \"failed\": not carried out, with `reason`, one short sentence the owner reads on the row.",
		"items": map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"op_id":  map[string]interface{}{"type": "string"},
				"status": map[string]interface{}{"type": "string", "enum": []string{"done", "failed"}},
				"reason": map[string]interface{}{"type": "string"},
			},
			"required": []string{"op_id", "status"},
		},
	}
}

func (t *WidgetTool) itemResolver(ctx context.Context) (surface.ItemActionResolver, *types.ToolResult) {
	if !principal.IsOwner(ctx) {
		return nil, failure("forbidden", "list row actions are on the owner's home screen and only the owner's own turns handle them")
	}
	r := t.hub.ItemActionResolver()
	if r == nil {
		return nil, failure("unavailable", "list row actions are not running on this gateway")
	}
	return r, nil
}

// pendingItems lists the row actions that wait for the agent, on home
// tile id or on all.
func (t *WidgetTool) pendingItems(ctx context.Context, id string) *types.ToolResult {
	r, refused := t.itemResolver(ctx)
	if refused != nil {
		return refused
	}
	pending, err := r.PendingItemActions(id)
	if err != nil {
		return failure("internal", err.Error())
	}
	if pending == nil {
		pending = []surface.PendingItemAction{}
	}
	raw, err := json.Marshal(map[string]interface{}{"pending": pending})
	if err != nil {
		return failure("internal", err.Error())
	}
	return &types.ToolResult{Success: true, Content: string(raw)}
}

// resolveItems ends row actions as the agent reports them. Each entry is
// taken on its own: one that cannot be resolved does not stop the rest.
func (t *WidgetTool) resolveItems(ctx context.Context, args map[string]interface{}) *types.ToolResult {
	r, refused := t.itemResolver(ctx)
	if refused != nil {
		return refused
	}
	if !homeWriteAllowed(ctx) {
		return homeForbidden()
	}
	results, _ := args["results"].([]interface{})
	if len(results) == 0 {
		return failure("missing_parameter", "results is required for resolve: [{op_id, status: \"done\"}] or [{op_id, status: \"failed\", reason}]")
	}
	if len(results) > maxResolveResults {
		return failure("invalid_parameter", fmt.Sprintf("results has %d entries, at most %d in one call", len(results), maxResolveResults))
	}
	var lines []string
	bad := 0
	for i, raw := range results {
		entry, _ := raw.(map[string]interface{})
		opID, _ := entry["op_id"].(string)
		status, _ := entry["status"].(string)
		reason, _ := entry["reason"].(string)
		switch {
		case opID == "":
			bad++
			lines = append(lines, fmt.Sprintf("results[%d]: op_id is required", i))
			continue
		case status != "done" && status != "failed":
			bad++
			lines = append(lines, fmt.Sprintf("%s: status must be \"done\" or \"failed\"", opID))
			continue
		case status == "failed" && strings.TrimSpace(reason) == "":
			bad++
			lines = append(lines, fmt.Sprintf("%s: a failed action needs a reason the owner can read", opID))
			continue
		}
		state, err := r.ResolveItemAction(opID, status == "done", reason)
		if err != nil {
			bad++
			lines = append(lines, fmt.Sprintf("%s: %s", opID, err.Error()))
			continue
		}
		lines = append(lines, fmt.Sprintf("%s: %s", opID, state))
	}
	text := strings.Join(lines, "\n")
	if bad == len(results) {
		return failure("invalid_parameter", "nothing was resolved:\n"+text)
	}
	return &types.ToolResult{Success: true, Content: text}
}
