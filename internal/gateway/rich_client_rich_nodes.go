package gateway

import "conduit/internal/surface"

// The rich scene additions (surface/rich_nodes.go: a tile's header
// detail, a list row's thumbnail and columns, buttons that open sheets,
// chips, a ring's centre text, compact charts) go out as stored to clients
// that declared surface.rich.v1 and as what every client knows to the
// others. Every send of a surface op passes through richOp, inside
// mediaOp, healthOp and flapOp: rich_client.go, rich_client_home.go,
// rich_client_member_home.go and the answer that opens a sheet
// (plugin_sheets.go).

// RichCapable reports whether the client draws the rich scene additions.
func (c *Client) RichCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.richNodes
}

func (c *Client) setRichCapable(v bool) {
	c.mu.Lock()
	c.richNodes = v
	c.mu.Unlock()
}

// richOp is op as client c is sent it.
func richOp(c *Client, op *surface.Op) *surface.Op {
	if c.RichCapable() {
		return op
	}
	return surface.LegacyRichOp(op)
}
