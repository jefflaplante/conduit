package gateway

import (
	"context"
	"encoding/json"
	"fmt"

	"conduit/internal/plugins"
	"conduit/internal/policy"
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// The `plugin` handler of a row action (surface/list_plugin.go): a swipe
// on a row of a plugin's tile calls one tool of that plugin, with no agent
// turn. The tile is the plugin's own (plugin.<plugin>.<view>), so the
// plugin is the tile's and only its registered tools can be named.
//
// A write tool is judged by the tool policy table as a non-interactive
// tap (class plugin.<plugin>.<tool>): anything but allow refuses it when
// the swipe arrives and again when it runs. The call is made once and
// never tried again: a call that timed out or exited oddly may have done
// its work. A tool failure (ok false) fails the action with the plugin's
// reason, which the row shows. A success that reports its view changed
// redraws the tile (plugin_tiles.go).

// itemPluginReasonMark starts the stored error of a tool failure: the
// row shows the plugin's reason after it. Other failures show the generic
// sentence.
const itemPluginReasonMark = "plugin reported: "

// itemPluginBinding is what a queued plugin action stores.
type itemPluginBinding struct {
	Plugin string                 `json:"plugin"`
	Tool   string                 `json:"tool"`
	Args   map[string]interface{} `json:"args"`
}

// itemPluginTool finds the plugin of a tile and one of its registered
// tools, for the owner (who "") or for a member (their own plugin, as
// their instance would have it: nothing is started). code and result are a
// refusal.
func (g *Gateway) itemPluginTool(who, plugin, tool string) (*plugins.Plugin, plugins.Tool, string, string) {
	p := g.tilePlugin(g.tileSet(who), plugin)
	if p == nil || p.Entry.Disabled || !p.Loaded() {
		return nil, plugins.Tool{}, protocol.ItemCodeUnavailable, "plugin_unavailable"
	}
	t, ok := p.TapTool(tool)
	if !ok {
		return nil, plugins.Tool{}, protocol.ItemCodeNotAllowed, "plugin_tool_unknown"
	}
	return p, t, "", ""
}

// itemPluginPolicy judges a write tool for a tap. record writes the
// decision to the policy log (when the action runs).
func (g *Gateway) itemPluginPolicy(who string, p *plugins.Plugin, t plugins.Tool, opID string, record bool) (string, string) {
	eng := g.actionMQTT.audit
	if eng == nil || t.Effect == "read" {
		return "", ""
	}
	ctx := itemRunContextFor(context.Background(), who)
	// The same action as the agent's call of the tool (PluginTool.ClassifyActions).
	actions := []policy.Action{{Class: plugins.ClassPrefix + "." + p.Name() + "." + t.Name, Target: p.Name()}}
	// Decided by Evaluate whatever the mode, as a direct publish is
	// (rich_client_action_mqtt.go); Observe only records it, and records
	// nothing with tool_policy.mode off.
	res := eng.Evaluate(ctx, actions)
	if record {
		eng.Observe(ctx, itemActionTool, "plugin "+p.Name()+" "+t.Name+" op="+opID, actions)
	}
	if len(res) > 0 && res[0].Decision != policy.Allow {
		return protocol.ItemCodeNotAllowed, "plugin_policy_" + string(res[0].Policy)
	}
	return "", ""
}

// planItemPlugin decides, when a swipe arrives, whether its plugin call
// may be queued, and with what arguments.
func (g *Gateway) planItemPlugin(who string, decl surface.ListActionDecl, widgetID, itemID, opID string) (tier, binding, code, result string) {
	plugin, _, ok := surface.ParsePluginTileID(widgetID)
	if !ok {
		// Only a plugin's own tile may carry the handler (refused at put).
		return itemTierPlugin, "", protocol.ItemCodeNotAllowed, "plugin_not_tile"
	}
	p, t, code, result := g.itemPluginTool(who, plugin, decl.Plugin.Tool)
	if code != "" {
		return itemTierPlugin, "", code, result
	}
	args, err := surface.ExpandListPlugin(*decl.Plugin, itemID, decl.Ref, opID, decl.InputText, decl.FormValues)
	if err != nil {
		return itemTierPlugin, "", protocol.ItemCodeNotAllowed, "plugin_binding"
	}
	if code, result := g.itemPluginPolicy(who, p, t, opID, false); code != "" {
		return itemTierPlugin, "", code, result
	}
	raw, err := json.Marshal(itemPluginBinding{Plugin: plugin, Tool: t.Name, Args: args})
	if err != nil {
		return itemTierPlugin, "", protocol.ItemCodeNotAllowed, "plugin_binding"
	}
	return pluginTierFor(who), string(raw), "", ""
}

// runItemPlugin makes a queued plugin action's call.
func (g *Gateway) runItemPlugin(ctx context.Context, e itemEntry) error {
	var b itemPluginBinding
	if err := json.Unmarshal([]byte(e.Binding), &b); err != nil || b.Plugin == "" || b.Tool == "" {
		return finalf("the stored plugin call cannot be read")
	}
	who, tileID := surface.SplitTileKey(e.WidgetID)
	// Again: the plugin may have been reloaded without the tool, or the
	// owner may have denied it since the swipe.
	p, t, _, result := g.itemPluginTool(who, b.Plugin, b.Tool)
	if result != "" {
		return finalf("plugin %s cannot run %s: %s", b.Plugin, b.Tool, result)
	}
	if _, result := g.itemPluginPolicy(who, p, t, e.OpID, true); result != "" {
		return finalf("the tool policy does not allow %s_%s from a tap", b.Plugin, b.Tool)
	}
	res, err := g.callFromTap(ctx, who, p, t.Name, b.Args)
	if err != nil {
		// Not tried again: it may have done its work before failing.
		return finalf("%s_%s did not answer properly: %v", b.Plugin, b.Tool, tileLogReason(who, err))
	}
	if !res.OK {
		return finalf("%s%s", itemPluginReasonMark, res.Error)
	}
	g.logger.Info("plugin tool run from a tap", "component", "plugins", "plugin", b.Plugin, "tool", b.Tool,
		"op_id", e.OpID, "changed", fmt.Sprint(res.Changed))
	// The tile the tap came from is drawn again too, whatever the call
	// names in changed: a plugin that leaves it out would otherwise leave
	// the row in its old look, offering the action it just ran, until the
	// next refresh.
	ts := g.tileSet(who)
	if ts == nil {
		return nil
	}
	if _, view, ok := surface.ParsePluginTileID(tileID); ok {
		ts.viewsChanged(b.Plugin, []string{view})
	}
	// The tiles the call changed are drawn before the row stops waiting,
	// so a row that stays (effect keep, with its pending_icon) goes from
	// its waiting look straight to the new one.
	if g.surface != nil && ts.wake != nil {
		g.drawChangedPluginTiles(ctx, ts, b.Plugin)
	}
	return nil
}
