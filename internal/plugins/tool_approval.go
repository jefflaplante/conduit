package plugins

import (
	"context"
	"encoding/json"

	"conduit/internal/approval"
	"conduit/internal/principal"
	"conduit/internal/redact"
	"conduit/internal/tools/approvalgate"
	"conduit/internal/tools/types"
)

// ApprovalKind is the approval kind of an agent's call to an owner's tool.
const ApprovalKind = "plugin.call"

// ownerOrigin is the owner's own origin an approved agent call runs as:
// the first of tap and cli the tool lists. It is "" when the tool lets the
// agent call it (nothing to approve) or lists neither (a tool only devices
// or the timer may call is not the owner's to hand over).
func (t Tool) ownerOrigin() string {
	if originAllowed(t.Origins, OriginAgent) {
		return ""
	}
	for _, o := range []string{OriginTap, OriginCLI} {
		if originAllowed(t.Origins, o) {
			return o
		}
	}
	return ""
}

// OwnerApproved reports whether the agent's calls to this tool wait for
// the owner's approval instead of running.
func (t *PluginTool) OwnerApproved() bool { return t.tool.ownerOrigin() != "" }

// AllowsOrigin reports whether the manifest lets origin call this tool.
func (t *PluginTool) AllowsOrigin(origin string) bool { return originAllowed(t.tool.Origins, origin) }

// SetToolServices gives the tool the registry's services; it needs only
// the approver. The registry calls it when it registers plugin tools.
func (t *PluginTool) SetToolServices(s *types.ToolServices) { t.services.Store(s) }

func (t *PluginTool) approver() approval.Requester {
	if s := t.services.Load(); s != nil {
		return s.Approvals
	}
	return nil
}

// requestOwnerApproval freezes the agent's call to an owner's tool and
// asks the owner to approve it. Nothing runs now. Once the owner approves,
// the call runs once, with the frozen arguments, as the owner's own origin
// (as), so the plugin's own origins check lets it through; a turn nobody
// is in cannot ask (approvalgate refuses it), so the agent can never run
// such a tool by itself.
func (t *PluginTool) requestOwnerApproval(ctx context.Context, args map[string]any, as string) *types.ToolResult {
	if args == nil {
		args = map[string]any{}
	}
	frozen, err := json.Marshal(args) // map keys sorted: canonical
	if err != nil {
		return &types.ToolResult{Success: false, Error: "the arguments cannot be encoded: " + err.Error()}
	}
	// What runs is decoded from the frozen text, so the caller changing its
	// map afterwards changes nothing.
	var runArgs map[string]any
	if err := json.Unmarshal(frozen, &runArgs); err != nil {
		return &types.ToolResult{Success: false, Error: "the arguments cannot be encoded: " + err.Error()}
	}
	name := t.Name()
	summary := name + " (" + t.plugin.Name() + " plugin)"
	title := "Run the owner's tool " + summary
	if t.member != "" {
		title = "Run " + summary + " for you"
	}
	op := approvalgate.Operation{
		Kind:  ApprovalKind,
		Title: title,
		Fields: []approval.Field{
			{Name: "Tool", Value: summary},
			{Name: "Arguments", Value: approvalgate.Clip(redact.String(string(frozen)), approvalgate.MaxFieldRunes)},
		},
		Params:  map[string]string{"plugin": t.plugin.Name(), "tool": t.tool.Name, "args": string(frozen), "as": as},
		Audit:   map[string]string{"plugin": t.plugin.Name(), "tool": t.tool.Name, "effect": t.tool.Effect},
		Summary: summary,
		Data:    map[string]interface{}{"plugin": t.plugin.Name(), "requires_approval": true},
	}
	p, _ := principal.From(ctx)
	cc := CallContext{Origin: as, Principal: p.String(), forAgent: as != OriginAgent} // attended: filled by Plugin.call
	if as == OriginAgent {
		cc.Interactive = true // the person has just said yes
	}
	return approvalgate.Request(ctx, t.approver(), op, func(runCtx context.Context) (*types.ToolResult, error) {
		return t.run(runCtx, runArgs, cc), nil
	})
}
