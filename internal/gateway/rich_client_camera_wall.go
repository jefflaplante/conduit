package gateway

import "conduit/internal/surface"

// The camera_wall node (surface/camera_wall_node.go) goes out as stored to
// clients that declared cameras.wall.v1 and as a grid of camera nodes to
// the others. Every send of a surface op passes through wallOp, innermost
// of formsOp. It also gives clients without cameras.events.v1 a line of
// text for a camera_timeline node, and those without house.v1 one for a
// house node.

// CameraWallCapable reports whether the client draws camera walls.
func (c *Client) CameraWallCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cameraWall
}

func (c *Client) setCameraWallCapable(v bool) {
	c.mu.Lock()
	c.cameraWall = v
	c.mu.Unlock()
}

// wallOp is op as client c is sent it.
func (g *Gateway) wallOp(c *Client, op *surface.Op) *surface.Op {
	if !c.CameraEventsDeclared() {
		op = surface.LegacyCameraTimelineOp(op)
	}
	if !c.HouseCapable() {
		op = surface.LegacyHouseOp(op)
	}
	if c.CameraWallCapable() {
		return op
	}
	return surface.LegacyCameraWallOp(op, g.wallCameras)
}

// wallCameras are the cameras of the last camera list. The NVR is not
// asked: a send never waits for it.
func (g *Gateway) wallCameras() []surface.WallCamera {
	if g.cameras == nil {
		return nil
	}
	var out []surface.WallCamera
	for _, c := range g.cameras.Known() {
		out = append(out, surface.WallCamera{ID: c.ID, Name: c.Name})
	}
	return out
}
