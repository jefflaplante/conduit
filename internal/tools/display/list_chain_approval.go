package display

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/surface"
	"conduit/internal/tools/approvalgate"
	"conduit/internal/tools/types"
)

// A home tile whose list actions name a chain (surface/list_handlers.go).
// A tap runs a chain with nobody to ask, so the owner approves each chain
// once and the approval is bound to the chain's content
// (internal/tapchain). A put or patch in the owner's own live turn that
// names a chain without a matching approval asks for one here, once the
// rest of the tile has passed every other check; the tile is written when
// the owner says yes. Any other turn (a scheduled refresh, a
// wake) is never prompted: its put succeeds when every chain is approved
// and is refused by the scene check otherwise.

// listChainApprovalKind is the approval's kind, and its policy class.
const listChainApprovalKind = "list.chain.approve"

// maxPromptSteps bounds the steps of one chain a prompt lists.
const maxPromptSteps = 12

// applyHomeChains is applyHome for a put or a patch, which may name
// chains.
func applyHomeChains(ctx context.Context, hub *surface.Hub, approvals approval.Requester, what string, op *surface.Op) *types.ToolResult {
	gate := hub.TapChainGate()
	var root surface.Node
	tile := op.WidgetID
	switch {
	case op.Widget != nil:
		root, tile = op.Widget.Root, op.Widget.ID
	case op.Node != nil:
		root = op.Node
	}
	names := surface.SceneChains(root)
	if gate == nil || len(names) == 0 || !homeWriteAllowed(ctx) {
		return applyHome(ctx, hub, what, op)
	}
	// What must be approved, by name, with the hash the owner is shown.
	need := map[string]string{}
	var fields []approval.Field
	for _, name := range names {
		v := gate.CheckTapChain(name)
		if v.Reason == "" {
			continue
		}
		if !v.NeedsApproval {
			// It does not load: the scene check says why.
			return applyHome(ctx, hub, what, op)
		}
		need[name] = v.SHA256
		fields = append(fields, chainFields(name, v)...)
	}
	if len(need) == 0 {
		return applyHome(ctx, hub, what, op)
	}
	if !principal.IsOwner(ctx) || !shareLiveTurn(ctx) {
		// Nobody to ask: the scene check refuses it with the reason.
		return applyHome(ctx, hub, what, op)
	}
	// Everything else about the tile first: a prompt is raised only for a
	// put that the owner's yes would save.
	if err := hub.CheckHomeOp(op); err != nil {
		return failure("invalid_scene", err.Error()+" (the owner was not asked to approve "+strings.Join(names, ", ")+": fix the tile and put it again)")
	}
	sorted := make([]string, 0, len(need))
	for name := range need {
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)
	params := map[string]string{"tile": tile}
	for _, name := range sorted {
		params["chain:"+name] = need[name]
	}
	fields = append([]approval.Field{{Name: "Home tile", Value: tile}}, fields...)
	fields = append(fields,
		approval.Field{Name: "What approving does", Value: "a swipe on a row of this tile, or of any other home tile, runs these steps for that row ({{item_id}}, {{ref}} and {{op_id}} are filled in from it) at once, with no further prompt, until the chain's file changes or you revoke it (`conduit chain revoke <name>`)"})
	label := "chain " + sorted[0]
	if len(sorted) > 1 {
		label = fmt.Sprintf("%d chains (%s)", len(sorted), strings.Join(sorted, ", "))
	}
	req := approvalgate.Operation{
		Kind:    listChainApprovalKind,
		Title:   "Let a swipe on a list row run " + label,
		Fields:  fields,
		Params:  params,
		Audit:   map[string]string{"tile": tile, "chains": strings.Join(sorted, ",")},
		Summary: "letting a swipe run " + label + " (home tile " + tile + ")",
		Data:    map[string]interface{}{"id": tile, "chains": sorted, "requires_approval": true},
	}
	return approvalgate.Request(ctx, approvals, req, func(context.Context) (*types.ToolResult, error) {
		// Each chain must still be what the owner was shown.
		for _, name := range sorted {
			if now := gate.CheckTapChain(name); now.SHA256 != need[name] {
				return failure("conflict", "NOT SAVED: chain "+name+" changed since the owner was asked; put the tile again to ask again"), nil
			}
		}
		for _, name := range sorted {
			if err := gate.ApproveTapChain(name, need[name]); err != nil {
				return failure("conflict", "NOT SAVED: "+err.Error()), nil
			}
		}
		res, err := hub.ApplyHome(op)
		if err != nil {
			return failure("invalid_scene", "The owner approved "+label+", but the tile was NOT SAVED: "+err.Error()), nil
		}
		return homeOutcome(what+"; the owner approved "+label+" for swipes", res, ""), nil
	})
}

// chainFields describes one chain for the prompt: the gateway's own
// reading of the file, never the agent's words.
func chainFields(name string, v surface.TapChainVerdict) []approval.Field {
	desc := strings.Join(strings.Fields(v.Description), " ")
	if r := []rune(desc); len(r) > 200 {
		desc = string(r[:200]) + "…"
	}
	head := name
	if desc != "" {
		head += " (its own description, written by whoever saved it: " + desc + ")"
	}
	steps := v.Steps
	more := 0
	if len(steps) > maxPromptSteps {
		more, steps = len(steps)-maxPromptSteps, steps[:maxPromptSteps]
	}
	lines := make([]string, 0, len(steps)+1)
	for i, s := range steps {
		lines = append(lines, fmt.Sprintf("%d. %s", i+1, s))
	}
	if more > 0 {
		lines = append(lines, fmt.Sprintf("… and %d more steps not shown: run `conduit chain show %s` before approving", more, name))
	}
	short := v.SHA256
	if len(short) > 12 {
		short = short[:12]
	}
	return []approval.Field{
		{Name: "Chain", Value: head},
		{Name: "Steps of " + name, Value: strings.Join(lines, "\n")},
		{Name: "Content hash of " + name, Value: short},
	}
}
