package gateway

import "conduit/internal/surface"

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
