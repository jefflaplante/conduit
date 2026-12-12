package gateway

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"time"

	"conduit/internal/approval"
	"conduit/internal/policy"
	"conduit/internal/protocol"
)

// The tool policy table for owner clients (capability tool_policy.v1,
// protocol/messages_policy.go): the owner sees which action classes are
// allowed, asked about or denied and changes one with a tap. The change is
// a runtime setting (settings_runtime.go): stored in gateway.db, applied
// to the engine at once, recorded in settings_history with the client's
// name. Only owner-token connections get or change the table; members and
// automation tokens are refused, and no model turn reaches this path.

// toolPolicyClassRe bounds a class name: dotted lower-case words.
var toolPolicyClassRe = regexp.MustCompile(`^[a-z0-9_]+(\.[a-z0-9_]+){0,7}$`)

func (c *Client) ToolPolicyCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.toolPolicy
}

// helloToolPolicy records the capability (owner connections only) and
// sends the table.
func (g *Gateway) helloToolPolicy(client *Client, declared bool) {
	client.mu.Lock()
	client.toolPolicy = declared && client.Owner
	on := client.toolPolicy
	client.mu.Unlock()
	if on {
		g.sendToClient(client, g.toolPolicyFrame(""))
	}
}

// toolPolicyFrame builds the table from the running config: what the
// engine decides on, with where each entry comes from.
func (g *Gateway) toolPolicyFrame(requestID string) *protocol.ToolPolicy {
	now := time.Now()
	cfg := g.currentConfig()
	resolved := cfg.ToolPolicy.Resolve(cfg.AgentHeartbeat.AlertTargets)
	if g.policyEng == nil {
		resolved.Mode = policy.ModeOff
	}
	// Entries a stored setting put there.
	inDB := map[string]bool{}
	if st := g.settingsStore(); st != nil && g.settingsUsable() {
		if rows, err := st.List(context.Background()); err == nil {
			for _, r := range rows {
				if r.Valid && !r.Deleted && len(r.Path) == 3 && r.Path[0] == "tool_policy" && r.Path[1] == "classes" {
					inDB[r.Path[2]] = true
				}
			}
		}
	}
	msg := &protocol.ToolPolicy{
		BaseMessage: protocol.BaseMessage{Type: protocol.TypeToolPolicy, ID: fmt.Sprintf("tp_%d", now.UnixNano()), Timestamp: now},
		RequestID:   requestID,
		Mode:        resolved.Mode,
		Default:     string(resolved.Default),
		Classes:     []protocol.ToolPolicyEntry{},
		Editable:    g.policyEng != nil && g.settingsUsable(),
	}
	for class, d := range resolved.Classes {
		src := "default"
		if _, ok := cfg.ToolPolicy.Classes[class]; ok {
			src = "config"
		}
		if inDB[class] {
			src = "database"
		}
		msg.Classes = append(msg.Classes, protocol.ToolPolicyEntry{Class: class, Decision: string(d), Source: src})
	}
	sort.Slice(msg.Classes, func(i, j int) bool { return msg.Classes[i].Class < msg.Classes[j].Class })
	return msg
}

// pushToolPolicy sends the table to every client showing it.
func (g *Gateway) pushToolPolicy() {
	if g.ws == nil {
		return
	}
	g.ws.ClientMu.RLock()
	var targets []*Client
	for _, c := range g.ws.Clients {
		if c.ToolPolicyCapable() {
			targets = append(targets, c)
		}
	}
	g.ws.ClientMu.RUnlock()
	if len(targets) == 0 {
		return
	}
	// The reload lock is held by whoever changed the table until it has
	// swapped the config in; wait for it so the frame shows the new one.
	g.reload.mu.Lock()
	msg := g.toolPolicyFrame("")
	g.reload.mu.Unlock()
	for _, c := range targets {
		g.sendToClient(c, msg)
	}
}

// handleToolPolicySet changes one entry of the table for an owner client.
// Every frame gets one reply carrying its request_id.
func (g *Gateway) handleToolPolicySet(ctx context.Context, client *Client, msg *protocol.ToolPolicySet) {
	reqID := ""
	if protocol.ValidEntityRequestID(msg.RequestID) {
		reqID = msg.RequestID
	}
	fail := func(code, text string) {
		now := time.Now()
		g.sendToClient(client, &protocol.ErrorResponse{
			BaseMessage: protocol.BaseMessage{Type: protocol.TypeErrorResponse, ID: fmt.Sprintf("err_%d", now.UnixNano()), Timestamp: now},
			Code:        code, Message: text, RequestID: reqID,
		})
	}
	if !client.Owner || !client.ToolPolicyCapable() {
		fail("policy_not_allowed", "This connection cannot change the tool policy")
		return
	}
	if g.policyEng == nil || !g.settingsUsable() {
		fail("policy_not_allowed", "The tool policy cannot be changed while the gateway runs here")
		return
	}
	if msg.RequestID != "" && reqID == "" {
		fail("invalid_request", "Malformed request id")
		return
	}
	if !toolPolicyClassRe.MatchString(msg.Class) || len(msg.Class) > 80 {
		fail("invalid_request", "Malformed action class")
		return
	}
	var value interface{} // nil removes the entry
	if msg.Decision != "" {
		d, err := policy.ParseDecision(msg.Decision)
		if err != nil {
			fail("invalid_request", "The decision is allow, ask or deny")
			return
		}
		value = string(d)
	}
	name := auditClientName(client.ClientName())
	octx := withOwnerSettings(approval.WithInteractiveOrigin(ctx, approval.Origin{Source: "client:" + name}))
	res, err := g.ApplyConfigUpdate(octx, map[string]interface{}{
		"tool_policy": map[string]interface{}{"classes": map[string]interface{}{msg.Class: value}},
	})
	if err != nil {
		g.log().Warn("tool policy change from a client failed", "component", "settings", "client", name, "class", msg.Class, "error", err)
		fail("policy_failed", "The change was not saved")
		return
	}
	g.log().Info("tool policy changed from a client", "component", "settings",
		"client", name, "class", msg.Class, "decision", msg.Decision, "changed", len(res.Changes) > 0,
		"weakens", len(res.Warnings) > 0)
	g.sendToClient(client, g.toolPolicyFrame(reqID))
}

// auditClientName bounds a client's self-declared name for audit records.
func auditClientName(name string) string {
	out := make([]rune, 0, 40)
	for _, r := range name {
		if len(out) == 40 {
			break
		}
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return "unnamed"
	}
	return string(out)
}
