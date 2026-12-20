package plugins

import (
	"context"
	"encoding/json"
	"errors"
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
}

// Tools returns the plugin's enabled tools as types.Tool values (none when
// the plugin did not load).
func (p *Plugin) Tools() []types.Tool {
	var out []types.Tool
	for _, t := range p.EnabledTools() {
		out = append(out, &PluginTool{plugin: p, tool: t})
	}
	return out
}

// Name implements types.Tool.
func (t *PluginTool) Name() string { return ToolName(t.plugin.Name(), t.tool.Name) }

// Description implements types.Tool.
func (t *PluginTool) Description() string {
	return t.tool.Description + " (" + t.plugin.Name() + " plugin)"
}

// Parameters implements types.Tool.
func (t *PluginTool) Parameters() map[string]interface{} { return t.tool.InputSchema }

// Plugin is the tool's plugin name.
func (t *PluginTool) Plugin() string { return t.plugin.Name() }

// Effect is "read" or "write", as the manifest declares.
func (t *PluginTool) Effect() string { return t.tool.Effect }

// ReadOnly reports a tool the manifest declares as changing nothing; the
// turn ledger counts its calls as reads.
func (t *PluginTool) ReadOnly() bool { return t.tool.Effect == "read" }

// UntrustedOutput reports whether results go in the untrusted-content
// envelope: always, unless the entry sets trusted_output.
func (t *PluginTool) UntrustedOutput() bool { return !t.plugin.Entry.TrustedOutput }

// CallTimeout lets the execution engine wait for the plugin's own bound.
func (t *PluginTool) CallTimeout(map[string]interface{}) (time.Duration, bool) {
	return t.plugin.timeout() + 5*time.Second, true
}

// IncludeDataInModelOutput reports whether the manifest's data_in_message
// asked for the structured result to be rendered for the model. The
// default stays off: data costs tokens, and a tool that wants it says so.
func (t *PluginTool) IncludeDataInModelOutput() bool {
	return t.tool.DataInMessage
}

// ClassifyActions implements policy.Classifier: a write is the action
// plugin.<plugin>.<tool>; a read has no outward effect.
func (t *PluginTool) ClassifyActions(context.Context, map[string]interface{}) []policy.Action {
	if t.tool.Effect != "write" {
		return nil
	}
	return []policy.Action{{Class: ClassPrefix + "." + t.plugin.Name() + "." + t.tool.Name, Target: t.plugin.Name()}}
}

// originsAllowed reports whether cc's origin is one the tool's manifest
// lists. No list lets anyone call.
func originsAllowed(t Tool, cc CallContext) bool {
	if len(t.Origins) == 0 {
		return true
	}
	for _, o := range t.Origins {
		if o == cc.Origin {
			return true
		}
	}
	return false
}

// refuseOrigins is the answer to a call the tool's origins refuse, in the
// plugin SDK's own words (protocol.OriginRefusal), so the caller sees the
// same refusal whichever side caught it. Only the agent is told it is
// final; a tap or the command line is simply named.
func refuseOrigins(tool, origin string) string {
	if origin == OriginAgent {
		return tool + " is the owner's to use: it is not available to the agent. This is final; do not look for another way. Say what you would change and let the owner do it."
	}
	return tool + " may not be called from origin " + origin
}

// callContext describes the caller to the plugin.
func callContext(ctx context.Context) CallContext {
	cc := CallContext{Origin: OriginAgent}
	o, haveOrigin := approval.OriginFrom(ctx)
	if haveOrigin && o.Source == OriginTap {
		cc.Origin = OriginTap
	}
	// No principal on the context means the system (principal.From).
	p, _ := principal.From(ctx)
	cc.Principal = p.String()
	// Attended marks: Interactive says which agent turns a person is in,
	// for plugins that keep their own access log by it. It is sent only
	// when true and only for the agent, as the SDK's contract says: a
	// plugin without TurnsMarked reads an absent mark as "this gateway
	// does not mark turns", and an explicit false would change what it
	// decides. Attended is the gateway's own judgement of whether a person
	// is behind the call, sent always — a live human turn is attended, a
	// tap is the owner's hand however the turn itself is marked, and
	// everything else (heartbeat, cron, sub-agent, wake) is nobody. An
	// unknown origin counts as unattended, as the rest of Conduit treats it.
	live := haveOrigin && o.Interactive
	if live && cc.Origin == OriginAgent {
		cc.Interactive = &live
	}
	attended := live || cc.Origin == OriginTap
	cc.Attended = &attended
	return cc
}

// Execute implements types.Tool.
func (t *PluginTool) Execute(ctx context.Context, args map[string]interface{}) (*types.ToolResult, error) {
	cc := callContext(ctx)
	// The manifest's origins are enforced here as well as in the plugin,
	// so a tool the owner gated stays gated under any SDK age. The agent
	// is the only origin that reaches this path uninvited.
	if !originsAllowed(t.tool, cc) {
		return &types.ToolResult{Success: false, Error: refuseOrigins(t.tool.Name, cc.Origin)}, nil
	}
	res, err := t.plugin.Call(ctx, t.tool.Name, args, cc)
	if err != nil {
		msg := err.Error()
		var pe *Error
		if errors.As(err, &pe) {
			msg = pe.Error()
		}
		return &types.ToolResult{Success: false, Error: msg}, nil
	}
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
	return out, nil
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
