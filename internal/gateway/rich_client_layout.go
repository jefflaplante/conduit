package gateway

import (
	"conduit/internal/protocol"
	"conduit/internal/surface"
)

// Tile size limits, page layouts and rules (surface/tile_size.go) go out
// to clients that declared surface.layout.v1. The others are sent home
// tiles and pages without them. Every send of a surface op passes through
// layoutOp, innermost of richOp, mediaOp, healthOp and flapOp:
// rich_client.go, rich_client_home.go, rich_client_member_home.go and the
// answer that opens a sheet (plugin_sheets.go).

// LayoutCapable reports whether the client lays out tiles with the
// gateway's size limits and page layouts.
func (c *Client) LayoutCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.layout
}

func (c *Client) setLayoutCapable(v bool) {
	c.mu.Lock()
	c.layout = v
	c.mu.Unlock()
}

// layoutOp is op as client c is sent it.
func layoutOp(c *Client, op *surface.Op) *surface.Op {
	if c.LayoutCapable() {
		return op
	}
	return surface.LegacyLayoutOp(op)
}

// handleSurfaceReset drops the user's own placement of one home tile or of
// every tile on one page, so rules and the tiles' own places apply again
// (surface.Hub.ResetHome). Owner home connections that declared
// surface.layout.v1 only. It is always answered: the puts of the tiles
// that moved reach every home client, the sender included; when nothing
// moved (or the tile or page is unknown), the sender gets a home snapshot.
func (g *Gateway) handleSurfaceReset(client *Client, msg *protocol.SurfaceReset) {
	if g.surface == nil {
		return
	}
	if client.MemberHomeCapable() {
		g.handleMemberReset(client, msg)
		return
	}
	if !client.HomeCapable() || !client.LayoutCapable() {
		g.sendErrorToClient(client, "", "forbidden", "This connection cannot reset the home screen's layout")
		return
	}
	if msg.Scope != "" && msg.Scope != surface.HomeScope {
		g.sendErrorToClient(client, "", "invalid_request", "Only home tiles can be reset")
		return
	}
	switch {
	case (msg.WidgetID == "") == (msg.Page == ""):
		g.sendErrorToClient(client, "", "invalid_request", "Name either widget_id or page")
		return
	case msg.WidgetID != "" && !surface.ValidID(msg.WidgetID), msg.Page != "" && !surface.ValidPageID(msg.Page):
		g.sendErrorToClient(client, "", "invalid_request", "Malformed tile or page id")
		return
	}
	res, err := g.surface.ResetHome(msg.WidgetID, msg.Page)
	if err != nil || res.Unchanged {
		g.sendHomeSnapshot(client)
		return
	}
	g.logger.Info("home layout reset by the user", "client_id", client.ID, "widget", msg.WidgetID, "page", msg.Page)
	for _, w := range res.Warnings {
		g.logger.Warn("home layout reset", "warning", w)
	}
}
