package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"conduit/internal/plugins"
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// Typed text and buttons in a plugin's tile (surface/list_input.go): a
// list's compose line and an action node with a `plugin` call. Like a
// row's plugin action (list_actions_plugin.go) each calls one tool of the
// tile's own plugin with no agent turn, judged by the same tool policy.
//
// A compose line goes through the row action queue, as the row
// surface.ComposeItemID of its list: a resent frame is answered as a
// duplicate, the call is made once, and a failure reaches clients as that
// row's state with the plugin's reason. It has no undo window: the line is
// not a gesture made by mistake, and the next one may follow at once.
//
// A button is a surface_event, as for any action node, so a client that
// knows nothing of plugins can press it. It is answered with a
// surface_ack once the call has succeeded and the changed tiles are drawn,
// or with an error frame.

// handleSurfaceCompose answers one surface_compose. Every frame is
// answered with a surface_item_result; a refusal queues nothing.
func (g *Gateway) handleSurfaceCompose(client *Client, msg *protocol.SurfaceCompose) {
	opID := msg.OpID
	if !protocol.ValidOpID(opID) {
		opID = ""
	}
	audit := itemAudit{op: opID, action: surface.ComposeAction, tier: itemTierPlugin}
	refuse := func(code string) {
		g.recordItem(client, audit, "refused_"+code)
		g.sendItemResult(client, protocol.SurfaceItemResult{OpID: opID, Code: code})
	}
	if !client.ListCapable() {
		refuse(protocol.ItemCodeForbidden)
		return
	}
	if opID == "" || (msg.Scope != "" && msg.Scope != surface.HomeScope) ||
		!surface.ValidID(msg.WidgetID) || !surface.ValidID(msg.NodeID) {
		refuse(protocol.ItemCodeInvalid)
		return
	}
	audit.widget, audit.node, audit.item = msg.WidgetID, msg.NodeID, surface.ComposeItemID
	ia := &g.itemActions
	if g.surface == nil || ia.q == nil {
		refuse(protocol.ItemCodeUnavailable)
		return
	}
	if known, err := ia.q.get(opID); err != nil {
		refuse(protocol.ItemCodeUnavailable)
		return
	} else if known != nil {
		g.answerDuplicate(client, audit, known)
		return
	}
	if g.draining() {
		refuse(protocol.ItemCodeDraining)
		return
	}
	if !client.allowItemAction() {
		refuse(protocol.ItemCodeRateLimited)
		return
	}
	plugin, _, isTile := surface.ParsePluginTileID(msg.WidgetID)
	w, ok := g.surface.HomeWidget(msg.WidgetID)
	if !isTile || !ok || w.PlacementOnly() || w.Hidden {
		refuse(surface.ItemCodeUnknownItem)
		return
	}
	compose, ok := surface.HomeCompose(w.Root, msg.NodeID)
	if !ok {
		refuse(surface.ItemCodeUnknownAction)
		return
	}
	text, ok := surface.CleanListInput(msg.Text)
	if !ok {
		refuse(surface.ItemCodeBadInput)
		return
	}
	p, t, code, why := g.itemPluginTool(plugin, compose.Plugin.Tool)
	if code == "" {
		code, why = g.itemPluginPolicy(p, t, opID, false)
	}
	if code != "" {
		g.recordItem(client, audit, "refused_"+why)
		g.sendItemResult(client, protocol.SurfaceItemResult{OpID: opID, Code: code})
		return
	}
	raw, err := json.Marshal(itemPluginBinding{Plugin: plugin, Tool: t.Name, Args: surface.ExpandCompose(compose.Plugin, text, opID)})
	if err != nil {
		refuse(protocol.ItemCodeNotAllowed)
		return
	}
	now := ia.q.now()
	known, code, err := ia.q.enqueue(itemEntry{
		OpID: opID, WidgetID: msg.WidgetID, NodeID: msg.NodeID, ItemID: surface.ComposeItemID,
		Action: surface.ComposeAction, Tier: itemTierPlugin, Binding: string(raw), Effect: "keep",
		EnqueuedAt: now, NotBefore: now, Client: client.ClientName(),
	})
	switch {
	case err != nil:
		g.logger.Error("compose line could not be queued", "component", "surface", "op_id", opID, "error", err)
		refuse(protocol.ItemCodeUnavailable)
		return
	case known != nil:
		g.answerDuplicate(client, audit, known)
		return
	case code != "":
		refuse(code)
		return
	}
	g.recordItem(client, audit, "queued")
	g.sendItemResult(client, protocol.SurfaceItemResult{OpID: opID, OK: true, State: protocol.ItemResultQueued})
	g.emitItemState(itemKey{msg.WidgetID, msg.NodeID, surface.ComposeItemID}, false)
	ia.nudge()
}

// runPluginButton handles a tap on an action node of a plugin's tile that
// carries a `plugin` call. It returns false when the tap is not one (it
// is then handled as any other action).
func (g *Gateway) runPluginButton(ctx context.Context, client *Client, sessionKey string, msg *protocol.SurfaceEvent) bool {
	plugin, _, isTile := surface.ParsePluginTileID(msg.WidgetID)
	if !isTile || !client.Owner || !client.HomeCapable() {
		return false
	}
	w, ok := g.surface.HomeWidget(msg.WidgetID)
	if !ok || w.PlacementOnly() || w.Hidden {
		return false
	}
	call, found := surface.ActionPlugin(w.Root, msg.ActionID)
	if !found {
		// One of the two buttons a slider is to a client that does not
		// draw sliders (surface/media_legacy.go).
		call, found = surface.SliderStepCall(w.Root, msg.ActionID)
	}
	if !found || call == nil {
		return false
	}
	audit := itemAudit{widget: msg.WidgetID, item: msg.ActionID, action: "button:" + call.Tool, tier: itemTierPlugin}
	refuse := func(code, text, result string) {
		g.recordItem(client, audit, "refused_"+result)
		now := time.Now()
		g.sendToClient(client, &protocol.ErrorResponse{
			BaseMessage: protocol.BaseMessage{Type: protocol.TypeErrorResponse, ID: fmt.Sprintf("err_%d", now.UnixNano()), Timestamp: now},
			SessionKey:  sessionKey, Code: code, Message: text,
			RequestID: msg.RequestID, WidgetID: msg.WidgetID,
		})
	}
	if g.draining() {
		g.recordItem(client, audit, "refused_draining")
		g.sendDrainingNotice(client)
		return true
	}
	if !client.allowItemAction() {
		refuse("rate_limited", "Too many taps; nothing was done", "rate_limited")
		return true
	}
	p, t, code, why := g.itemPluginTool(plugin, call.Tool)
	if code == "" {
		code, why = g.itemPluginPolicy(p, t, msg.ID, false)
	}
	if code != "" {
		text := "That button cannot run right now; nothing was done"
		if code == protocol.ItemCodeNotAllowed {
			text = "The tool policy does not allow this button to run from a tap; nothing was done"
		}
		refuse("plugin_refused", text, why)
		return true
	}
	// A button with a form runs only with every field filled in.
	form, ok := surface.CleanForm(surface.ActionForm(w.Root, msg.ActionID), msg.Form)
	if !ok {
		refuse("bad_input", "Something in the form is missing or not a value it takes; nothing was done", "bad_input")
		return true
	}
	args := surface.ExpandActionPlugin(*call, form)
	// The call waits for the plugin: off the read loop. It finishes even
	// if the connection goes away, since the tap was already made.
	runCtx := context.WithoutCancel(ctx)
	g.runControl("surface_plugin_button", client, func() {
		if _, why := g.itemPluginPolicy(p, t, msg.ID, true); why != "" {
			refuse("plugin_refused", "The tool policy does not allow this button to run from a tap; nothing was done", why)
			return
		}
		cctx, cancel := context.WithTimeout(itemRunContext(runCtx), time.Duration(p.Entry.Timeout())*time.Second+5*time.Second)
		defer cancel()
		res, err := p.Call(cctx, t.Name, args, plugins.CallContext{Origin: plugins.OriginTap, RootOrigin: plugins.OriginTap, Principal: "owner"})
		switch {
		case err != nil:
			g.logger.Warn("plugin button failed", "component", "plugins", "plugin", plugin, "tool", t.Name, "error", err)
			refuse("plugin_failed", "That did not work. It may still have been done; look before trying again", "failed")
			return
		case !res.OK:
			refuse("plugin_failed", cleanAgentReason(res.Error), "plugin_error")
			return
		}
		g.logger.Info("plugin tool run from a button", "component", "plugins", "plugin", plugin, "tool", t.Name,
			"action_id", msg.ActionID, "changed", fmt.Sprint(res.Changed))
		if g.pluginTiles.wake != nil {
			g.drawChangedPluginTiles(runCtx, plugin)
		}
		g.recordItem(client, audit, "done")
		g.sendToClient(client, &protocol.SurfaceAck{
			BaseMessage: protocol.BaseMessage{
				Type:      protocol.TypeSurfaceAck,
				ID:        fmt.Sprintf("sa_%d", time.Now().UnixNano()),
				Timestamp: time.Now(),
			},
			SessionKey: sessionKey,
			RequestID:  msg.RequestID,
			ActionID:   msg.ActionID,
			WidgetID:   msg.WidgetID,
			OK:         true,
		})
	})
	return true
}
