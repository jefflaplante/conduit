package gateway

import (
	"context"
	"fmt"
	"math"
	"time"

	"conduit/internal/plugins"
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// Sliders in a plugin's tile or sheet (surface/media_nodes.go). The client
// sends one surface_slider when the user lets go; like a button with a
// `plugin` call (list_actions_input.go) it calls one tool of the tile's
// own plugin with no agent turn, judged by the same tool policy, once.
// The value is clamped to the slider's range and snapped to its step
// here, from the stored tile, so a client cannot set what the slider does
// not offer.
//
// It is answered with a surface_ack (action_id = the node id) once the
// call has succeeded and the tile is drawn again, or with an error frame.
// The redraw, when the scene changed, is sent before the ack, so a client
// that holds the value the user set lets go of it at the answer.

// handleSurfaceSlider answers one surface_slider.
func (g *Gateway) handleSurfaceSlider(ctx context.Context, client *Client, msg *protocol.SurfaceSlider) {
	reqID := msg.RequestID
	if len(reqID) > 64 {
		reqID = reqID[:64]
	}
	audit := itemAudit{action: "slider", tier: itemTierPlugin}
	refuse := func(code, text, result string) {
		g.recordItem(client, audit, "refused_"+result)
		now := time.Now()
		g.sendToClient(client, &protocol.ErrorResponse{
			BaseMessage: protocol.BaseMessage{Type: protocol.TypeErrorResponse, ID: fmt.Sprintf("err_%d", now.UnixNano()), Timestamp: now},
			Code:        code, Message: text,
			RequestID: reqID, WidgetID: audit.widget,
		})
	}
	if g.surface == nil || !client.Owner || !client.HomeCapable() {
		refuse(protocol.ItemCodeForbidden, "This connection cannot use the home screen's controls", "forbidden")
		return
	}
	if (msg.Scope != "" && msg.Scope != surface.HomeScope) || !surface.ValidID(msg.WidgetID) || !surface.ValidID(msg.NodeID) {
		refuse(protocol.ItemCodeInvalid, "Malformed request", "invalid_request")
		return
	}
	audit.widget, audit.node, audit.item = msg.WidgetID, msg.NodeID, msg.NodeID
	if msg.Value == nil || math.IsNaN(*msg.Value) || math.IsInf(*msg.Value, 0) {
		refuse(surface.ItemCodeBadInput, "A slider is set to a number; nothing was done", "bad_input")
		return
	}
	if g.draining() {
		g.recordItem(client, audit, "refused_draining")
		g.sendDrainingNotice(client)
		return
	}
	if !client.allowItemAction() {
		refuse("rate_limited", "Too many taps; nothing was done", "rate_limited")
		return
	}
	// Only a plugin's own tile, or a sheet this connection holds.
	plugin, _, isTile := surface.ParsePluginTileID(msg.WidgetID)
	w, ok := g.surface.HomeWidget(msg.WidgetID)
	if !isTile || !ok || w.PlacementOnly() || w.Hidden {
		refuse(surface.ItemCodeUnknownItem, "That control is no longer on screen", "unknown_tile")
		return
	}
	if holders, isSheet := g.sheetHolders(msg.WidgetID); isSheet && !holders[client.ID] {
		refuse(surface.ItemCodeUnknownItem, "That sheet is not open here", "unknown_tile")
		return
	}
	slider, ok := surface.FindSlider(w.Root, msg.NodeID)
	if !ok {
		refuse(surface.ItemCodeUnknownItem, "That control is no longer on screen", "unknown_slider")
		return
	}
	audit.action = "slider:" + slider.Plugin.Tool
	p, t, code, why := g.itemPluginTool(plugin, slider.Plugin.Tool)
	if code == "" {
		code, why = g.itemPluginPolicy(p, t, msg.ID, false)
	}
	if code != "" {
		text := "That control cannot run right now; nothing was done"
		if code == protocol.ItemCodeNotAllowed {
			text = "The tool policy does not allow this control to run from a tap; nothing was done"
		}
		refuse("plugin_refused", text, why)
		return
	}
	value := slider.Snap(*msg.Value)
	args := slider.Args(value)
	// The call waits for the plugin: off the read loop. It finishes even
	// if the connection goes away, since the user already let go.
	runCtx := context.WithoutCancel(ctx)
	g.runControl("surface_slider", client, func() {
		if _, why := g.itemPluginPolicy(p, t, msg.ID, true); why != "" {
			refuse("plugin_refused", "The tool policy does not allow this control to run from a tap; nothing was done", why)
			return
		}
		cctx, cancel := context.WithTimeout(itemRunContext(runCtx), time.Duration(p.Entry.Timeout())*time.Second+5*time.Second)
		defer cancel()
		res, err := p.Call(cctx, t.Name, args, plugins.CallContext{Origin: plugins.OriginTap, RootOrigin: plugins.OriginTap, Principal: "owner"})
		switch {
		case err != nil:
			g.logger.Warn("plugin slider failed", "component", "plugins", "plugin", plugin, "tool", t.Name, "error", err)
			refuse("plugin_failed", "That did not work. It may still have been done; look before trying again", "failed")
			return
		case !res.OK:
			refuse("plugin_failed", cleanAgentReason(res.Error), "plugin_error")
			return
		}
		g.logger.Info("plugin tool run from a slider", "component", "plugins", "plugin", plugin, "tool", t.Name,
			"node_id", msg.NodeID, "value", value, "changed", fmt.Sprint(res.Changed))
		// The slider's own tile is drawn again whatever the call reported
		// changed: the plugin may have set another value than asked.
		g.redrawPluginTile(runCtx, msg.WidgetID)
		g.recordItem(client, audit, "done")
		now := time.Now()
		g.sendToClient(client, &protocol.SurfaceAck{
			BaseMessage: protocol.BaseMessage{Type: protocol.TypeSurfaceAck, ID: fmt.Sprintf("sa_%d", now.UnixNano()), Timestamp: now},
			RequestID:   reqID,
			ActionID:    msg.NodeID,
			WidgetID:    msg.WidgetID,
			OK:          true,
		})
	})
}

// redrawPluginTile marks one plugin tile or open sheet for drawing and
// draws it now, with whatever else of its plugin waits.
func (g *Gateway) redrawPluginTile(ctx context.Context, id string) {
	ts := &g.pluginTiles
	ts.mu.Lock()
	ready := ts.wake != nil
	if ready {
		ts.dirty[id] = true
	}
	ts.mu.Unlock()
	if plugin, _, ok := surface.ParsePluginTileID(id); ready && ok {
		g.drawChangedPluginTiles(ctx, plugin)
	}
}
