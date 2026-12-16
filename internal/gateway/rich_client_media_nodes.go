package gateway

import "conduit/internal/surface"

// The media scene additions (surface/media_nodes.go: sliders, a progress
// bar's playhead, icon and round buttons) go out as stored to clients that
// declared surface.media.v1 and as nodes every client knows to the others.
// Every send of a surface op passes through mediaOp, inside healthOp and
// flapOp: rich_client.go, rich_client_home.go, rich_client_member_home.go
// and the answer that opens a sheet (plugin_sheets.go).

// MediaNodesCapable reports whether the client draws the media scene
// additions.
func (c *Client) MediaNodesCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mediaNodes
}

func (c *Client) setMediaNodesCapable(v bool) {
	c.mu.Lock()
	c.mediaNodes = v
	c.mu.Unlock()
}

// mediaOp is op as client c is sent it.
func mediaOp(c *Client, op *surface.Op) *surface.Op {
	if c.MediaNodesCapable() {
		return op
	}
	return surface.LegacyMediaOp(op)
}
