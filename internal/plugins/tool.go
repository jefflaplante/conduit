package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"time"

	"conduit/internal/approval"
	"conduit/internal/policy"
	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

// ClassPrefix starts every plugin tool's policy class:
// plugin.<plugin>.<tool>. The policy table matches by prefix, so
// "plugin" or "plugin.<name>" can decide for a whole plugin.
const ClassPrefix = "plugin"

// ToolName is the registered name of a plugin's tool.
func ToolName(plugin, tool string) string { return plugin + "_" + tool }

// PluginTool is one plugin tool as a types.Tool.
type PluginTool struct {
	plugin *Plugin
	tool   Tool
	// services is the registry's, for the approver (SetToolServices).
	services atomic.Pointer[types.ToolServices]
	// member is who may call this tool ("" = the owner's tool), and enter
	// admits each of their calls (member.go).
	member string
	enter  MemberEnter
}

// Tools returns the plugin's enabled tools as types.Tool values (none when
// the plugin did not load).
func (p *Plugin) Tools() []types.Tool {
	var out []types.Tool
	for _, t := range p.EnabledTools() {
		if p.isSignIn(t.Name) {
			continue
		}
		out = append(out, &PluginTool{plugin: p, tool: t})
	}
	return out
}

// Name implements types.Tool.
func (t *PluginTool) Name() string { return ToolName(t.plugin.Name(), t.tool.Name) }

// Description implements types.Tool. The model reads it with every
// request, so it adds only what the manifest cannot know; the tool's name
// already says which plugin it is from.
func (t *PluginTool) Description() string {
	switch {
	case !t.OwnerApproved():
		return t.tool.Description
	case t.member != "":
		return t.tool.Description + " The user is asked to approve each call before it runs."
	}
	return t.tool.Description + " The owner is asked to approve each call before it runs."
}

// Parameters implements types.Tool: the manifest's schema without
// "additionalProperties": false, which the plugin enforces itself and which
// tells the model nothing.
func (t *PluginTool) Parameters() map[string]interface{} {
	if t.tool.InputSchema["additionalProperties"] != false {
		return t.tool.InputSchema
	}
	out := make(map[string]interface{}, len(t.tool.InputSchema))
	for k, v := range t.tool.InputSchema {
		if k != "additionalProperties" {
			out[k] = v
		}
	}
	return out
}

// ForAgent reports whether the tool is offered to the model at all: it
// lets the agent call it, or it is something the owner does by hand (tap),
// which the agent may propose. A tool of neither kind is machinery (an
// upload, a timer's round, a command-line import).
func (t *PluginTool) ForAgent() bool { return t.tool.forAgent() }

func (t Tool) forAgent() bool {
	return originAllowed(t.Origins, OriginAgent) || originAllowed(t.Origins, OriginTap)
}

// Listed reports whether the owner's catalog carries the tool with its
// parameters. An entry with on_demand names its tools in the tool Plugin
// instead (on_demand.go).
func (t *PluginTool) Listed() bool { return t.ForAgent() && !t.plugin.Entry.OnDemand }

// Plugin is the tool's plugin name.
func (t *PluginTool) Plugin() string { return t.plugin.Name() }

// Effect is "read" or "write", as the manifest declares.
func (t *PluginTool) Effect() string { return t.tool.Effect }

// ReadOnly reports a tool the manifest declares as changing nothing; the
// turn ledger counts its calls as reads.
func (t *PluginTool) ReadOnly() bool { return t.tool.Effect == "read" }

// UntrustedOutput reports whether results go in the untrusted-content
// envelope: always, unless the entry sets trusted_output.
func (t *PluginTool) UntrustedOutput() bool { return t.member != "" || !t.plugin.Entry.TrustedOutput }

// CallTimeout lets the execution engine wait for the plugin's own bound.
func (t *PluginTool) CallTimeout(map[string]interface{}) (time.Duration, bool) {
	d := t.plugin.timeout() + 5*time.Second
	if len(t.tool.Needs) > 0 {
		d += peerTimeout
	}
	return d, true
}

// IncludeDataInModelOutput reports whether the manifest's
// data_in_message asked for the call's data to be shown to the model.
// Off by default: data costs tokens, and a tool that wants it says so.
func (t *PluginTool) IncludeDataInModelOutput() bool { return t.tool.DataInMessage }

// ClassifyActions implements policy.Classifier: a write is the action
// plugin.<plugin>.<tool>; a read has no outward effect.
func (t *PluginTool) ClassifyActions(context.Context, map[string]interface{}) []policy.Action {
	if t.tool.Effect != "write" {
		return nil
	}
	return []policy.Action{{Class: ClassPrefix + "." + t.plugin.Name() + "." + t.tool.Name, Target: t.plugin.Name()}}
}

// callContext describes the caller to the plugin.
func callContext(ctx context.Context) CallContext {
	cc := CallContext{Origin: OriginAgent}
	if o, ok := approval.OriginFrom(ctx); ok && o.Source == OriginTap {
		cc.Origin = OriginTap
	} else {
		cc.Interactive = types.LiveTurn(ctx)
	}
	// No principal on the context means the system (principal.From).
	p, _ := principal.From(ctx)
	cc.Principal = p.String()
	return cc
}

// Execute implements types.Tool. The agent's call to an owner's tool
// (origins without agent but with tap or cli) waits for the owner's
// approval instead of running (tool_approval.go).
func (t *PluginTool) Execute(ctx context.Context, args map[string]interface{}) (*types.ToolResult, error) {
	if t.member != "" {
		return t.executeForMember(ctx, args), nil
	}
	cc := callContext(ctx)
	if cc.Origin == OriginAgent {
		if as := t.tool.ownerOrigin(); as != "" {
			return t.requestOwnerApproval(ctx, args, as), nil
		}
	}
	return t.run(ctx, args, cc), nil
}

// run calls the plugin and renders its answer as a tool result.
func (t *PluginTool) run(ctx context.Context, args map[string]interface{}, cc CallContext) *types.ToolResult {
	if t.member != "" {
		return t.runForMember(ctx, args, cc)
	}
	res, err := t.plugin.Call(ctx, t.tool.Name, args, cc)
	if err != nil {
		msg := err.Error()
		var pe *Error
		if errors.As(err, &pe) {
			msg = pe.Error()
		}
		return &types.ToolResult{Success: false, Error: msg}
	}
	return t.result(res)
}

// result renders a plugin's answer.
func (t *PluginTool) result(res *CallResult) *types.ToolResult {
	out := &types.ToolResult{Success: res.OK, Content: res.Content, Error: res.Error}
	if res.OK && out.Content == "" {
		out.Content = "Done."
	}
	data := map[string]interface{}{"plugin": t.plugin.Name()}
	if len(res.Data) > 0 {
		var v any
		if json.Unmarshal(res.Data, &v) == nil {
			data["result"] = v
		}
	}
	if len(res.Changed) > 0 {
		data["changed"] = res.Changed
	}
	out.Data = data
	return out
}

// SelfTest implements types.SelfTester. It checks the executable only;
// it never runs the plugin.
func (t *PluginTool) SelfTest(ctx context.Context, opts *types.SelfTestOptions) *types.SelfTestResult {
	start := time.Now()
	res := &types.SelfTestResult{Status: types.SelfTestStatusOK, Capabilities: []string{t.tool.Effect}}
	dep := types.DependencyStatus{Name: "plugin " + t.plugin.Name(), Required: true, Available: true}
	if err := checkExecutable(t.plugin.Entry.Path); err != nil {
		res.Status = types.SelfTestStatusFailed
		res.Message = "plugin executable unusable: " + err.Error()
		dep.Available = false
		dep.Message = err.Error()
		res.Suggestions = []string{"Check plugins.entries[].path for " + t.plugin.Name() + " in the config"}
	} else {
		res.Message = t.plugin.Name() + " plugin " + t.plugin.Manifest.Version
	}
	res.Dependencies = []types.DependencyStatus{dep}
	if opts != nil && opts.Verbose {
		res.Details = map[string]interface{}{"path": t.plugin.Entry.Path, "timeout_seconds": t.plugin.Entry.Timeout()}
	}
	res.TestDuration = time.Since(start)
	return res
}
