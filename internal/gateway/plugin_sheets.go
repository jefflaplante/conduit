package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// Sheets (docs/plugins.md, "Sheets"; surface/list_sheet.go). A row of a
// plugin's tile that carries `sheet` opens another view of that plugin.
// The client names the row, never the view: the gateway reads the view and
// its arguments from the tile it stored, runs the view, and keeps the
// scene as the widget plugin.<plugin>.<view>.<key> while a connection
// holds it open. That widget is a plugin tile to everything that acts on
// rows (the action queue, the undo window, the tool policy, the redraw
// after a call), which is the point: a sheet needs no second copy of any
// of it. It differs in three ways, all here:
//
//   - it is sent only to the connections that hold it open
//     (sheetHolders, used by deliverHomeOp and sendHomeSnapshot);
//   - it is not saved (saveHomeTiles) and no snapshot from the hub holds it;
//   - it is removed when the last connection closes it or goes away.

// openSheet is one sheet and the connections that hold it open.
type openSheet struct {
	tile    pluginTile
	holders map[string]bool // client ids
}

// SheetCapable reports whether the client opens sheets.
func (c *Client) SheetCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return (c.home || c.memberHome) && c.list && c.listV2 && c.sheets
}

func (c *Client) setSheetCapable(v bool) {
	c.mu.Lock()
	c.sheets = v
	c.mu.Unlock()
}

// sheetHolders returns the ids of the connections that hold widgetID open
// and whether it is a sheet at all.
func (g *Gateway) sheetHolders(widgetID string) (map[string]bool, bool) {
	if !surface.IsPluginSheet(widgetID) {
		return nil, false
	}
	ts := &g.pluginTiles
	ts.mu.Lock()
	defer ts.mu.Unlock()
	s := ts.sheets[widgetID]
	if s == nil {
		// Its removal is told to the connection that closed it last.
		if c := ts.closing[widgetID]; c != "" {
			return map[string]bool{c: true}, true
		}
		return nil, true
	}
	out := make(map[string]bool, len(s.holders))
	for id := range s.holders {
		out[id] = true
	}
	return out, true
}

// heldSheets returns the ids of the sheets a connection holds open.
func (g *Gateway) heldSheets(client *Client) []string {
	clientID, ts := client.ID, g.clientTileSet(client)
	if ts == nil {
		return nil
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	var out []string
	for id, s := range ts.sheets {
		if s.holders[clientID] {
			out = append(out, id)
		}
	}
	return out
}

// withHeldSheets adds the sheets the client holds open to a home snapshot
// meant for it: the hub's snapshots never hold a sheet.
func (g *Gateway) withHeldSheets(client *Client, snap *surface.Op) *surface.Op {
	if snap == nil || snap.Op != surface.OpSnapshot || g.surface == nil {
		return snap
	}
	ids := g.heldSheets(client)
	if len(ids) == 0 {
		return snap
	}
	out := *snap
	out.Widgets = append([]*surface.Widget(nil), snap.Widgets...)
	ts := g.clientTileSet(client)
	for _, id := range ids {
		if w, ok := g.tileWidget(ts, id); ok {
			if ts.who != "" {
				w = surface.MemberPluginView(w, g.memberViewAllowed(client.TurnPrincipal()))
			}
			out.Widgets = append(out.Widgets, w)
		}
	}
	return &out
}

func (g *Gateway) sendSheetResult(client *Client, res protocol.SurfaceSheet) {
	now := time.Now()
	res.BaseMessage = protocol.BaseMessage{
		Type:      protocol.TypeSurfaceSheet,
		ID:        fmt.Sprintf("sh_%d", now.UnixNano()),
		Timestamp: now,
	}
	g.sendToClient(client, &res)
}

// handleSurfaceSheetOpen answers one surface_sheet_open. Every frame is
// answered with a surface_sheet.
func (g *Gateway) handleSurfaceSheetOpen(ctx context.Context, client *Client, msg *protocol.SurfaceSheetOpen) {
	reqID := msg.RequestID
	if len(reqID) > 64 {
		reqID = reqID[:64]
	}
	refuse := func(code, why string) {
		g.sendSheetResult(client, protocol.SurfaceSheet{RequestID: reqID, Code: code, Message: why})
	}
	ts := g.tilesOf(client)
	if ts == nil || !client.SheetCapable() {
		refuse(protocol.ItemCodeForbidden, "This connection cannot open sheets")
		return
	}
	// A row is named by its list and item, a button (an action node with
	// `sheet`, surface/rich_nodes.go) by its action id alone.
	byButton := msg.ActionID != ""
	named := surface.ValidID(msg.NodeID) && surface.ValidID(msg.ItemID)
	if byButton {
		named = surface.ValidID(msg.ActionID) && msg.NodeID == "" && msg.ItemID == ""
	}
	if (msg.Scope != "" && msg.Scope != surface.HomeScope) || !surface.ValidID(msg.WidgetID) || !named {
		refuse(protocol.ItemCodeInvalid, "Malformed request")
		return
	}
	if g.surface == nil || ts.wake == nil {
		refuse(protocol.ItemCodeUnavailable, "Sheets are not available")
		return
	}
	if g.draining() {
		refuse(protocol.ItemCodeDraining, "The gateway is restarting")
		return
	}
	if !client.allowItemAction() {
		refuse(protocol.ItemCodeRateLimited, "Too many requests")
		return
	}
	// Only a plugin's own tile, or a sheet this connection holds, opens
	// a sheet, and only of that plugin.
	pluginName, _, isTile := surface.ParsePluginTileID(msg.WidgetID)
	w, ok := g.tileWidget(ts, msg.WidgetID)
	if !isTile || !ok || w.PlacementOnly() || w.Hidden {
		refuse(surface.ItemCodeUnknownItem, "That tile is no longer there")
		return
	}
	if !ts.holds(client, msg.WidgetID) {
		refuse(surface.ItemCodeUnknownItem, "That sheet is not open here")
		return
	}
	var decl surface.ListSheet
	if byButton {
		decl, ok = surface.ActionSheet(w.Root, msg.ActionID)
	} else if decl, ok = surface.ListItemSheet(w.Root, msg.NodeID, msg.ItemID); !ok {
		// The row a button is to a client without surface.rich.v1
		// (surface/rich_legacy.go): its item id is the button's action id.
		decl, ok = surface.LegacySheetRow(w.Root, msg.NodeID, msg.ItemID)
	}
	if !ok {
		refuse(protocol.ItemCodeNoSheet, "That row opens nothing")
		return
	}
	p := g.tilePlugin(ts, pluginName)
	if p == nil || p.Entry.Disabled || !p.Loaded() || !p.SheetView(decl.View) {
		refuse(protocol.ItemCodeUnavailable, "The plugin cannot draw that now")
		return
	}
	id := surface.PluginSheetID(pluginName, decl.View, decl.Args)
	tile := pluginTile{id: id, plugin: pluginName, view: decl.View, p: p, args: decl.Args, sheet: true}

	ts.mu.Lock()
	s := ts.sheets[id]
	if s == nil {
		if len(ts.sheets) >= surface.SheetMaxOpen {
			ts.mu.Unlock()
			refuse(protocol.ItemCodeBusy, "Too many sheets are open; close one first")
			return
		}
		s = &openSheet{tile: tile, holders: map[string]bool{}}
		ts.sheets[id] = s
	}
	s.holders[client.ID] = true
	ts.dirty[id] = true
	ts.mu.Unlock()

	// Drawn now, whatever else is being drawn, so the answer holds the
	// sheet as it stands. A view that fails is drawn as a short note.
	start := time.Now()
	g.drawPluginTileNow(ctx, ts, id)
	sw, ok := g.tileWidget(ts, id)
	if !ok {
		g.releaseSheet(client, id)
		refuse(protocol.ItemCodeUnavailable, "The sheet could not be drawn")
		return
	}
	res := protocol.SurfaceSheet{RequestID: reqID, OK: true, SheetID: id}
	if ts.who != "" {
		sw = surface.MemberPluginView(sw, g.memberViewAllowed(client.TurnPrincipal()))
	}
	op := g.withItemStatesOf(ts.who, &surface.Op{Op: surface.OpWidgetPut, Widget: sw})
	// As this connection draws it, like every later op on the sheet
	// (deliverHomeOp).
	op = flapOp(client, healthOp(client, mediaOp(client, richOp(client, layoutOp(client, compactOp(client, barsOp(client, formsOp(client, g.wallOp(client, op)))))))))
	var err error
	if res.Widget, err = json.Marshal(op.Widget); err != nil {
		g.releaseSheet(client, id)
		refuse(protocol.ItemCodeUnavailable, "The sheet could not be sent")
		return
	}
	if len(op.ItemStates) > 0 {
		res.ItemStates, _ = json.Marshal(op.ItemStates)
	}
	g.logger.Info("plugin sheet opened", "component", "plugins", "client_id", client.ID, "sheet", ts.key(id), "from", msg.WidgetID, "ms", time.Since(start).Milliseconds())
	g.sendSheetResult(client, res)
}

// handleSurfaceSheetClose lets go of one sheet for the connection.
func (g *Gateway) handleSurfaceSheetClose(client *Client, msg *protocol.SurfaceSheetClose) {
	if !client.SheetCapable() || !surface.IsPluginSheet(msg.SheetID) {
		return
	}
	g.releaseSheet(client, msg.SheetID)
}

// releaseSheet takes a connection off a sheet and removes the sheet when
// nobody holds it any more.
func (g *Gateway) releaseSheet(client *Client, id string) {
	clientID, ts := client.ID, g.clientTileSet(client)
	if ts == nil {
		return
	}
	ts.mu.Lock()
	s := ts.sheets[id]
	if s == nil || !s.holders[clientID] {
		ts.mu.Unlock()
		return
	}
	delete(s.holders, clientID)
	last := len(s.holders) == 0
	if last {
		delete(ts.sheets, id)
		delete(ts.dirty, id)
		delete(ts.state, id)
	}
	ts.mu.Unlock()
	if !last || g.surface == nil {
		return
	}
	// A draw in flight may be writing it: wait, then remove what is there.
	defer ts.lockDraw(id)()
	ts.mu.Lock()
	_, reopened := ts.sheets[id]
	ts.mu.Unlock()
	if reopened {
		return
	}
	if ts.who != "" {
		g.dropMemberTile(ts, id)
		return
	}
	if _, ok := g.surface.HomeWidget(id); !ok {
		return
	}
	ts.mu.Lock()
	ts.closing[id] = clientID
	ts.mu.Unlock()
	defer func() {
		ts.mu.Lock()
		delete(ts.closing, id)
		ts.mu.Unlock()
	}()
	if _, err := g.surface.ApplyHome(&surface.Op{Op: surface.OpWidgetRemove, WidgetID: id, PluginDraw: s.tile.plugin}); err != nil {
		g.logger.Warn("plugin sheet could not be removed", "component", "plugins", "sheet", id, "error", err)
	}
}

// releaseClientSheets lets go of every sheet a closed connection held.
func (g *Gateway) releaseClientSheets(client *Client) {
	for _, id := range g.heldSheets(client) {
		g.releaseSheet(client, id)
	}
}
