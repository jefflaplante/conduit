package gateway

import "conduit/internal/surface"

// Flapboard nodes (surface/flapboard_node.go) go out as stored to clients
// that declared surface.flap.v1 and as text to the others. Every send of
// a surface op passes through flapOp, so no path can hand a client a node
// it would skip.

// FlapCapable reports whether the client draws flapboard nodes.
func (c *Client) FlapCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.flap
}

func (c *Client) setFlapCapable(v bool) {
	c.mu.Lock()
	c.flap = v
	c.mu.Unlock()
}

// flapOp is op as client is sent it.
func flapOp(client *Client, op *surface.Op) *surface.Op {
	if client.FlapCapable() {
		return op
	}
	return surface.LegacyFlapOp(op)
}
