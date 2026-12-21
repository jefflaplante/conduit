package gateway

import "conduit/internal/surface"

// The compact scene additions (surface/compact_nodes.go: links, small
// round buttons with a ring and a fill, small covers, rows that wrap, text
// cut to a few lines) go out as stored to clients that declared
// surface.compact.v1 and as what every client knows to the others. Every
// send of a surface op passes through compactOp, innermost of layoutOp,
// richOp, mediaOp, healthOp and flapOp: rich_client.go,
// rich_client_home.go, rich_client_member_home.go and the answer that
// opens a sheet (plugin_sheets.go).

// CompactCapable reports whether the client draws the compact additions.
func (c *Client) CompactCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.compact
}

func (c *Client) setCompactCapable(v bool) {
	c.mu.Lock()
	c.compact = v
	c.mu.Unlock()
}

// compactOp is op as client c is sent it.
func compactOp(c *Client, op *surface.Op) *surface.Op {
	if c.CompactCapable() {
		return op
	}
	return surface.LegacyCompactOp(op)
}
