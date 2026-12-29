package gateway

import (
	"encoding/json"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// The buttons under a board's compose field (surface/flapboard_compose.go).
// A press gives what the owner wrote to one tool of the tile's own plugin,
// with no agent turn. It goes the way a list's compose line does
// (list_actions_input.go): through the row action queue as the row
// surface.ComposeItemID of the board's node, once, with no undo window,
// judged by the tool policy as a tap. A resent frame is answered as a
// duplicate, and a failure reaches clients as that row's state with the
// plugin's reason: a send the plugin refused says why under the field.

// handleSurfaceBoardAction answers one surface_board_action. Every frame
// is answered with a surface_item_result; a refusal queues nothing.
func (g *Gateway) handleSurfaceBoardAction(client *Client, msg *protocol.SurfaceBoardAction) {
	opID := msg.OpID
	if !protocol.ValidOpID(opID) {
		opID = ""
	}
	audit := itemAudit{op: opID, action: "board:" + msg.Action, tier: itemTierPlugin}
	refuse := func(code string) {
		g.recordItem(client, audit, "refused_"+code)
		g.sendItemResult(client, protocol.SurfaceItemResult{OpID: opID, Code: code})
	}
	// A home screen, on a client that draws boards.
	ts := g.tilesOf(client)
	if ts == nil || !client.ListCapable() || !client.FlapCapable() {
		refuse(protocol.ItemCodeForbidden)
		return
	}
	if opID == "" || (msg.Scope != "" && msg.Scope != surface.HomeScope) ||
		!surface.ValidID(msg.WidgetID) || !surface.ValidID(msg.NodeID) || !surface.ValidID(msg.Action) {
		audit.action = "board"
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
		g.answerDuplicate(client, ts, audit, known)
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
	w, ok := g.tileWidget(ts, msg.WidgetID)
	if !isTile || !ok || !ts.holds(client, msg.WidgetID) || w.PlacementOnly() || w.Hidden {
		refuse(surface.ItemCodeUnknownItem)
		return
	}
	action, code := surface.HomeFlapAction(w.Root, msg.NodeID, msg.Action)
	if code != "" {
		refuse(code)
		return
	}
	// What was typed is checked only for an action that takes it: Discard
	// works on an empty field.
	text := ""
	if action.UsesText {
		if text, ok = surface.CleanBoardInput(msg.Text); !ok {
			refuse(surface.ItemCodeBadInput)
			return
		}
	}
	align := msg.Align
	if align == "" {
		align = surface.FlapAlignLeft
	}
	if align != surface.FlapAlignLeft && align != surface.FlapAlignCenter {
		refuse(surface.ItemCodeBadInput)
		return
	}
	form, ok := surface.CleanForm(action.Form, msg.Form)
	if !ok {
		refuse(surface.ItemCodeBadInput)
		return
	}
	p, t, code, why := g.itemPluginTool(ts.who, plugin, action.Plugin.Tool)
	if code == "" {
		code, why = g.itemPluginPolicy(ts.who, p, t, opID, false)
	}
	if code != "" {
		g.recordItem(client, audit, "refused_"+why)
		g.sendItemResult(client, protocol.SurfaceItemResult{OpID: opID, Code: code})
		return
	}
	raw, err := json.Marshal(itemPluginBinding{
		Plugin: plugin, Tool: t.Name, Args: surface.ExpandFlapAction(action, text, align, opID, form),
	})
	if err != nil {
		refuse(protocol.ItemCodeNotAllowed)
		return
	}
	now := ia.q.now()
	known, code, err := ia.q.enqueue(itemEntry{
		OpID: opID, WidgetID: ts.key(msg.WidgetID), NodeID: msg.NodeID, ItemID: surface.ComposeItemID,
		Action: msg.Action, Tier: ts.pluginTier(), Binding: string(raw), Effect: "keep",
		EnqueuedAt: now, NotBefore: now, Client: client.ClientName(),
	})
	switch {
	case err != nil:
		g.logger.Error("board action could not be queued", "component", "surface", "op_id", opID, "error", err)
		refuse(protocol.ItemCodeUnavailable)
		return
	case known != nil:
		g.answerDuplicate(client, ts, audit, known)
		return
	case code != "":
		refuse(code)
		return
	}
	g.recordItem(client, audit, "queued")
	g.sendItemResult(client, protocol.SurfaceItemResult{OpID: opID, OK: true, State: protocol.ItemResultQueued})
	g.emitItemState(itemKey{ts.key(msg.WidgetID), msg.NodeID, surface.ComposeItemID}, false)
	ia.nudge()
}
