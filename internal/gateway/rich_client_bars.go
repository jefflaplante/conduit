package gateway

import "conduit/internal/surface"

// The bar additions (surface/bars_nodes.go: a bar under a list row,
// stacked chart bars, a chart's limit line) go out as stored to clients
// that declared surface.bars.v1 and left out for the others. Every send of
// a surface op passes through barsOp, innermost of compactOp.

// BarsCapable reports whether the client draws the bar additions.
func (c *Client) BarsCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bars
}

func (c *Client) setBarsCapable(v bool) {
	c.mu.Lock()
	c.bars = v
	c.mu.Unlock()
}

// barsOp is op as client c is sent it.
func barsOp(c *Client, op *surface.Op) *surface.Op {
	if c.BarsCapable() {
		return op
	}
	return surface.LegacyBarsOp(op)
}
