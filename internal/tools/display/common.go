// Package display holds the Canvas and Widget tools: the agent's way to
// draw on a rich client through the declarative surface scene graph.
package display

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/surface"
	"conduit/internal/tools/types"
)

// nodeArg reads a scene node from args[key]. Models sometimes send nested
// objects as JSON text, so both forms are accepted.
func nodeArg(args map[string]interface{}, key string) (surface.Node, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil, nil
	}
	switch v := raw.(type) {
	case map[string]interface{}:
		return v, nil
	case string:
		if strings.TrimSpace(v) == "" {
			return nil, nil
		}
		var n surface.Node
		if err := json.Unmarshal([]byte(v), &n); err != nil {
			return nil, fmt.Errorf("%s is a string but not a JSON object: %v", key, err)
		}
		return n, nil
	}
	return nil, fmt.Errorf("%s must be a node object", key)
}

// resolveImages imports the pictures a scene names (surface/image.go). It
// returns a failure result when one cannot be shown, nil otherwise.
func resolveImages(ctx context.Context, hub *surface.Hub, node surface.Node) *types.ToolResult {
	if res := memberClientNodeRefusal(ctx, node); res != nil {
		return res
	}
	if _, err := hub.ResolveImages(ctx, node); err != nil {
		return failure("invalid_image", err.Error(),
			"`path` must be a PNG, JPEG, GIF, WebP, TIFF or SVG file inside the workspace; write the file before showing it",
			"or give `url` for an image on the web")
	}
	return nil
}

// describeHint goes with every rejected scene: the tool description only
// carries the index of node types, so the properties are one call away.
const describeHint = "action=describe with `nodes` lists the properties a node type accepts."

// describeParams are the arguments of the describe action, shared by the
// Canvas and Widget tools.
func describeParams(props map[string]interface{}) {
	props["nodes"] = map[string]interface{}{
		"type":        "array",
		"items":       map[string]interface{}{"type": "string"},
		"description": "describe: node types, e.g. [\"metric\", \"forecast\"].",
	}
	props["guide"] = map[string]interface{}{
		"type":        "string",
		"enum":        surface.GuideNames(),
		"description": "describe: a guide on combining nodes for a purpose.",
	}
}

// stringsArg reads a list of names; a model may send one name, a comma
// separated string or a JSON array.
func stringsArg(args map[string]interface{}, key string) []string {
	var out []string
	switch v := args[key].(type) {
	case []interface{}:
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
	case []string:
		out = append(out, v...)
	case string:
		text := strings.TrimSpace(v)
		if strings.HasPrefix(text, "[") {
			var list []string
			if json.Unmarshal([]byte(text), &list) == nil {
				return list
			}
		}
		for _, part := range strings.Split(text, ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

// describeResult answers the describe action: the properties and notes of
// the node types asked for, and a guide. It reads no session and changes
// nothing, so it works with no client attached.
func describeResult(ctx context.Context, args map[string]interface{}) *types.ToolResult {
	nodes := stringsArg(args, "nodes")
	guide := stringArg(args, "guide")
	describe := surface.Describe
	if p, _ := principal.From(ctx); p.IsMember() {
		describe = surface.DescribeBuiltin // never the owner's clients' node types
	}
	return &types.ToolResult{
		Success: true,
		Content: describe(nodes, guide),
		Data:    map[string]interface{}{"nodes": nodes, "guide": guide},
	}
}

func stringArg(args map[string]interface{}, key string) string {
	s, _ := args[key].(string)
	return strings.TrimSpace(s)
}

// intArg reads an integer argument; JSON numbers arrive as float64.
func intArg(args map[string]interface{}, key string) int {
	switch v := args[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	}
	return 0
}

func failure(errType, msg string, suggestions ...string) *types.ToolResult {
	res := types.NewErrorResult(errType, msg)
	if len(suggestions) > 0 {
		res = res.WithSuggestions(suggestions)
	}
	return res
}

// apply runs one op for the calling session and renders the outcome.
func apply(ctx context.Context, hub *surface.Hub, what string, op *surface.Op) *types.ToolResult {
	sessionKey := types.RequestSessionKey(ctx)
	if sessionKey == "" {
		return failure("no_session", "this call is not bound to a session, so there is no surface to draw on")
	}
	// A household member's scene is validated against the built-in node
	// types only: types the owner's clients declared are unknown to it and
	// never named in an error (multi-user phase 2).
	if p, _ := principal.From(ctx); p.IsMember() {
		op.BuiltinOnly = true
	}
	res, err := hub.Apply(sessionKey, op)
	if err != nil {
		return failure("invalid_scene", err.Error(),
			"Fix the reported path and resend; nothing was changed.", describeHint)
	}
	content := fmt.Sprintf("%s (rev %d). %s", what, res.Rev, deliveryNote(res.Delivered))
	if sessionListActions(op) {
		content += " " + listActionsSessionNote
	}
	return &types.ToolResult{
		Success: true,
		Content: content,
		Data: map[string]interface{}{
			"rev":       res.Rev,
			"delivered": res.Delivered,
			"nodes":     res.Nodes,
			"actions":   res.Actions,
		},
	}
}

// listActionsSessionNote is added to the result of a session write (a
// canvas or a pinned widget) whose scene holds a list with actions: they
// are not offered there. A note, never a refusal.
const listActionsSessionNote = "Note: the list's actions are ignored here: row actions work only on a home tile. If the user should act on the rows, put the list with Widget put, slot \"home\"."

// sessionListActions reports whether a session op carries a list that
// declares actions.
func sessionListActions(op *surface.Op) bool {
	if op == nil {
		return false
	}
	if surface.HasListActions(op.Node) {
		return true
	}
	if op.Canvas != nil && surface.HasListActions(op.Canvas.Root) {
		return true
	}
	return op.Widget != nil && surface.HasListActions(op.Widget.Root)
}

// homeWriteAllowed reports whether this turn may change the home screen.
// The home screen is the owner's, shared across their devices, so it takes
// the owner principal in a live turn or in one of the gateway's own
// scheduled turns. Anything else (a member, an automation token, an unknown
// origin or principal) is refused.
func homeWriteAllowed(ctx context.Context) bool {
	origin, ok := approval.OriginFrom(ctx)
	if !ok || !principal.IsOwner(ctx) {
		return false
	}
	return origin.Interactive || origin.Source == "cron" || origin.Source == "heartbeat"
}

func homeForbidden() *types.ToolResult {
	return failure("forbidden", "the home screen can only be changed from the owner's own conversation or a scheduled job",
		"Use a widget without slot \"home\" to pin something to this conversation instead.")
}

// memberHomeForbidden refuses a home write from a member whose home is
// off: the same words as phase 3, which had no member home at all.
func memberHomeForbidden() *types.ToolResult { return homeForbidden() }

// applyMemberHome runs one op on member p's own home screen (phase 4),
// only while the member's home is on. The owner's home screen is never
// reached from here.
func applyMemberHome(ctx context.Context, hub *surface.Hub, p principal.Principal, what string, op *surface.Op) *types.ToolResult {
	if !principal.HomeEnabled(ctx, p) {
		return memberHomeForbidden()
	}
	res, err := hub.ApplyMemberHome(p.ID, op)
	if err != nil {
		return failure("invalid_scene", err.Error(), "Fix the reported problem and resend; nothing was changed.", describeHint)
	}
	return homeOutcome(what, res, refreshNote(op))
}

// refreshNote says what schedule a put set.
func refreshNote(op *surface.Op) string {
	if op.Op == surface.OpWidgetPut && op.Widget != nil && op.Widget.Refresh != nil && !op.Widget.Hidden {
		return "Refresh: " + op.Widget.Refresh.Every + "."
	}
	return ""
}

// applyHome runs one op on the saved, session-independent home screen:
// the owner's, or for a member's turn the member's own.
func applyHome(ctx context.Context, hub *surface.Hub, what string, op *surface.Op) *types.ToolResult {
	if p, _ := principal.From(ctx); p.IsMember() {
		return applyMemberHome(ctx, hub, p, what, op)
	}
	if !homeWriteAllowed(ctx) {
		return homeForbidden()
	}
	res, err := hub.ApplyHome(op)
	if err != nil {
		return failure("invalid_scene", err.Error(), "Fix the reported problem and resend; nothing was changed.", describeHint)
	}
	return homeOutcome(what, res, refreshNote(op))
}

// homeOutcome renders a change to the home screen: what was done, where it
// is shown, extra, and any warning.
func homeOutcome(what string, res *surface.Result, extra string) *types.ToolResult {
	content := fmt.Sprintf("%s (home rev %d). ", what, res.Rev)
	switch res.Delivered {
	case 0:
		content += "Saved; no device is showing the home screen right now, it will appear when one connects."
	case 1:
		content += "Saved and shown on 1 device."
	default:
		content += fmt.Sprintf("Saved and shown on %d devices.", res.Delivered)
	}
	if extra != "" {
		content += " " + extra
	}
	for _, w := range res.Warnings {
		content += " WARNING: " + w + "."
	}
	return &types.ToolResult{
		Success: true,
		Content: content,
		Data: map[string]interface{}{
			"rev":       res.Rev,
			"delivered": res.Delivered,
			"nodes":     res.Nodes,
			"actions":   res.Actions,
			"warnings":  res.Warnings,
			"scope":     surface.HomeScope,
		},
	}
}

func deliveryNote(delivered int) string {
	switch delivered {
	case 0:
		return "No surface-capable client is attached to this session right now; it will be shown when one connects, so also say the essentials in text."
	case 1:
		return "Shown on 1 client."
	}
	return fmt.Sprintf("Shown on %d clients.", delivered)
}

func snapshotResult(ctx context.Context, hub *surface.Hub, pick func(*surface.Op) interface{}) *types.ToolResult {
	sessionKey := types.RequestSessionKey(ctx)
	if sessionKey == "" {
		return failure("no_session", "this call is not bound to a session")
	}
	raw, err := json.Marshal(pick(hub.Store().Snapshot(sessionKey)))
	if err != nil {
		return failure("internal", "could not encode the surface state: "+err.Error())
	}
	return &types.ToolResult{Success: true, Content: string(raw)}
}

// templatesResult lists the ready-made layouts offered by the clients
// attached to the calling session.
func templatesResult(ctx context.Context, hub *surface.Hub) *types.ToolResult {
	sessionKey := types.RequestSessionKey(ctx)
	if sessionKey == "" {
		return failure("no_session", "this call is not bound to a session")
	}
	list := hub.Templates(sessionKey)
	if list == nil {
		list = []surface.Template{}
	}
	raw, err := json.Marshal(map[string]interface{}{
		"templates": list,
		"note":      "Templates are optional shortcuts offered by the attached client. Use one only when it fits; otherwise describe your own layout with stack, grid and panel.",
	})
	if err != nil {
		return failure("internal", "could not encode the template list: "+err.Error())
	}
	return &types.ToolResult{Success: true, Content: string(raw)}
}

func selfTest(hub *surface.Hub, name string, caps []string) *types.SelfTestResult {
	start := time.Now()
	res := &types.SelfTestResult{
		Status:       types.SelfTestStatusOK,
		Message:      name + " is ready",
		Capabilities: caps,
		TestedAt:     start,
		Dependencies: []types.DependencyStatus{{Name: "Surface", Required: true, Available: hub != nil}},
	}
	if hub == nil {
		res.Status = types.SelfTestStatusFailed
		res.Message = "surface service is not enabled"
		res.Capabilities = nil
		res.Suggestions = []string{`Set "surface": {"enabled": true} in the gateway config`}
	}
	res.TestDuration = time.Since(start)
	return res
}

// memberClientNodeRefusal refuses a member's scene that uses a node type
// one of the owner's clients declared (multi-user phase 2): those types
// are the owner's clients' vocabulary and are never described to members.
func memberClientNodeRefusal(ctx context.Context, node surface.Node) *types.ToolResult {
	if p, _ := principal.From(ctx); !p.IsMember() {
		return nil
	}
	if typ, ok := surface.FirstClientNode(node); ok {
		return failure("invalid_scene", fmt.Sprintf("unknown node type %q", typ), describeHint)
	}
	return nil
}
