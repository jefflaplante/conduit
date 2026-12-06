// Package display holds the Canvas and Widget tools: the agent's way to
// draw on a rich client through the declarative surface scene graph.
package display

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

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
	res, err := hub.Apply(sessionKey, op)
	if err != nil {
		return failure("invalid_scene", err.Error(),
			"Fix the reported path and resend; nothing was changed.")
	}
	return &types.ToolResult{
		Success: true,
		Content: fmt.Sprintf("%s (rev %d). %s", what, res.Rev, deliveryNote(res.Delivered)),
		Data: map[string]interface{}{
			"rev":       res.Rev,
			"delivered": res.Delivered,
			"nodes":     res.Nodes,
			"actions":   res.Actions,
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
