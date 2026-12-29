package display

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/surface"
	"conduit/internal/tools/approvalgate"
	"conduit/internal/tools/types"
)

// Sharing a home tile with the household's members (multi-user design
// 6.4, phase 4). The share action and its `shared` parameter exist in the
// owner's catalog only once the household has members (the owner's
// sharing switch, principal.SharingEnabled; HouseholdDescription and
// HouseholdParameters): without members the Widget tool is exactly as
// before.
//
// Sharing shows the owner's tile, and whatever its refreshes write later,
// to every member with a home, so it needs the owner's own confirmation:
// an approval prompt in the owner's chat that names the tile, the devices
// it shows, whether a schedule keeps writing to it, and who will see it.
// The approval is bound to the tile as it was when asked (its fingerprint):
// a tile changed meanwhile is not shared. Only a person can ask (liveTurn:
// an interactive owner origin that is neither a wake nor a turn resumed
// after a restart; cron, heartbeat and tile refreshes are not
// interactive). Unsharing hides the tile and needs a live owner turn but
// no confirmation.

const shareSentence = "`share` with `id` and `shared` true shows a home tile to the household's members (its buttons do nothing for them, devices granted to them work) after the owner confirms; `shared` false stops it. Only when the user asks, in a live conversation."

// HouseholdDescription implements types.HouseholdToolDefinition: the
// owner's Widget description once the household has members.
func (t *WidgetTool) HouseholdDescription() string {
	return t.Description() + " " + shareSentence
}

// HouseholdParameters implements types.HouseholdToolDefinition: the
// owner's parameters with the share action and its `shared` flag.
func (t *WidgetTool) HouseholdParameters() map[string]interface{} {
	params := t.Parameters()
	props, _ := params["properties"].(map[string]interface{})
	if action, ok := props["action"].(map[string]interface{}); ok {
		a := map[string]interface{}{}
		for k, v := range action {
			a[k] = v
		}
		a["enum"] = append(append([]string(nil), widgetActions...), "share")
		a["description"] = fmt.Sprint(action["description"]) + " share: show home tile `id` to the household's members (`shared` true, after the owner confirms) or stop (`shared` false)."
		props["action"] = a
	}
	props["shared"] = map[string]interface{}{
		"type":        "boolean",
		"description": "share: true shows home tile `id` to the household's members (buttons do nothing for them; a home device works for those it is granted to), false stops it.",
	}
	return params
}

// shareLiveTurn reports whether a person is in this turn now: an
// interactive origin that is neither a wake nor a turn resumed after a
// restart (the household rule of phase 3).
func shareLiveTurn(ctx context.Context) bool {
	o, ok := approval.OriginFrom(ctx)
	if !ok || !o.Interactive || o.Source == types.WakeSourceRestartResume {
		return false
	}
	return types.WakeSource(ctx) == ""
}

// tileFingerprint identifies a tile's shareable state: what members would
// see and what keeps writing to it.
func tileFingerprint(w *surface.Widget) string {
	raw, _ := json.Marshal(struct {
		ID, Title string
		Root      surface.Node
		Refresh   *surface.Refresh
		Hidden    bool
		Shared    bool
	}{w.ID, w.Title, w.Root, w.Refresh, w.Hidden, w.Shared})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16])
}

func (t *WidgetTool) share(ctx context.Context, id string, args map[string]interface{}) *types.ToolResult {
	if !principal.IsOwner(ctx) || !shareLiveTurn(ctx) {
		return failure("forbidden", "only the owner can share or unshare a home tile, in their own live conversation")
	}
	if !principal.SharingEnabled(ctx, principal.Owner) {
		return failure("invalid_parameter", "there are no household members to share a tile with")
	}
	if id == "" {
		return failure("missing_parameter", "id is required for share")
	}
	on, given := args["shared"].(bool)
	if !given {
		return failure("missing_parameter", "shared (true or false) is required for share")
	}
	if !on {
		if _, err := t.hub.ShareHome(id, false); err != nil {
			return failure("invalid_parameter", err.Error(), "Widget list shows the home tiles.")
		}
		return &types.ToolResult{Success: true, Content: fmt.Sprintf("Home tile %s is no longer shared with members.", id),
			Data: map[string]interface{}{"id": id, "shared": false, "scope": surface.HomeScope}}
	}
	w, ok := t.hub.HomeWidget(id)
	if !ok || w.PlacementOnly() {
		return failure("invalid_parameter", fmt.Sprintf("no home tile %q with content to share", id), "Widget list shows the home tiles.")
	}
	if w.Shared {
		return &types.ToolResult{Success: true, Content: fmt.Sprintf("Home tile %s is already shared with members.", id)}
	}
	devices := surface.TileEntityRefs(w.Root)
	fp := tileFingerprint(w)
	title := oneLineTitle(w.Title, id)
	refresh := "no"
	var warnings []string
	if w.Refresh != nil {
		refresh = "yes, every " + w.Refresh.Every + ": what each refresh (run as you) writes will be visible to members"
		warnings = append(warnings, "the tile has a refresh schedule: every refresh, which runs as the owner, writes to what members see")
	}
	shown := "none"
	if len(devices) > 0 {
		shown = strings.Join(devices, ", ")
		warnings = append(warnings, fmt.Sprintf("the tile shows home devices (%s): each member sees only those granted to them, the others as \"Unavailable\"; text and values elsewhere on the tile are shown as they are", shown))
	}
	if houses := surface.TileHouses(w.Root); len(houses) > 0 {
		if shown == "none" {
			shown = "those placed in the house view"
		} else {
			shown += ", and those placed in the house view"
		}
		warnings = append(warnings, "the tile shows the house: members see its whole floor plan with every room's name, and of the devices placed in it only those granted to them")
	}
	op := approvalgate.Operation{
		Kind:  "home.share",
		Title: "Share home tile with household members: " + title,
		Fields: []approval.Field{
			{Name: "Tile", Value: id + " (" + title + ")"},
			{Name: "Home devices it names", Value: shown},
			{Name: "Refresh schedule", Value: refresh},
			{Name: "Who will see it", Value: "every household member whose home is on, without its buttons; home devices on it work for those they are granted to"},
		},
		Params:  map[string]string{"id": id, "fingerprint": fp},
		Audit:   map[string]string{"id": id},
		Summary: "share home tile " + id,
		Data:    map[string]interface{}{"id": id, "warnings": warnings, "requires_approval": true},
	}
	res := approvalgate.Request(ctx, t.approvals, op, func(context.Context) (*types.ToolResult, error) {
		now, ok := t.hub.HomeWidget(id)
		if !ok || tileFingerprint(now) != fp {
			return failure("conflict", "NOT SHARED: home tile "+id+" changed since it was approved; ask again"), nil
		}
		if _, err := t.hub.ShareHome(id, true); err != nil {
			return failure("invalid_parameter", "NOT SHARED: "+err.Error()), nil
		}
		return &types.ToolResult{Success: true, Content: "Home tile " + id + " is now shared with the household's members."}, nil
	})
	for _, w := range warnings {
		res.Content += " WARNING: " + w + "."
	}
	return res
}

func oneLineTitle(title, id string) string {
	t := strings.Join(strings.Fields(title), " ")
	if t == "" {
		return id
	}
	if r := []rune(t); len(r) > 80 {
		return string(r[:80]) + "…"
	}
	return t
}
