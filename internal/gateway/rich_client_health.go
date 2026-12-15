package gateway

import "conduit/internal/surface"

// healthOp is op as client c is sent it: as stored for a client that draws
// the health nodes (rings, spans, range charts, a chart's reference line),
// and otherwise a copy made of nodes every client knows.
func healthOp(c *Client, op *surface.Op) *surface.Op {
	if c.HealthCapable() {
		return op
	}
	return surface.LegacyHealthOp(op)
}
