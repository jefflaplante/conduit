package gateway

import (
	"context"
	"slices"
	"time"

	"conduit/internal/camera"
	"conduit/internal/house"
	"conduit/internal/protocol"
)

// Cameras in the house (`house.cameras.v1`): the cameras of cameras.go
// placed like devices, under ids of their own (house.CameraEntity). A
// placement shows a camera's place; its picture and its name come from
// /api/cameras, with that route's own checks.
//
// Placements of cameras go only to clients that declared the capability,
// and to a member only while they may see cameras: without that they learn
// neither that there is one nor where it is. The camera chosen for a door
// (Placement.Camera) is left out for them in the same way. Nothing here deletes a
// placement: a camera that is offline, was taken from the console, or whose
// relay is off keeps its place until the owner takes it out.

// houseCameraWait is how long the first camera list is waited for.
const houseCameraWait = 3 * time.Second

func (c *Client) houseCamerasCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.houseCameras
}

func (c *Client) setHouseCameras(v bool) {
	c.mu.Lock()
	c.houseCameras = v
	c.mu.Unlock()
}

// houseCamerasShown reports whether client is told of the cameras in a
// house it may see.
func (g *Gateway) houseCamerasShown(client *Client) bool {
	if !client.houseCamerasCapable() {
		return false
	}
	p := client.TurnPrincipal()
	return (client.Owner && p.IsOwner()) || (g.cameras != nil && g.memberCamerasOn(p))
}

// houseCameraList is the last camera list, asked for once when there is
// none yet.
func (g *Gateway) houseCameraList(ctx context.Context) []camera.Camera {
	if g.cameras == nil {
		return nil
	}
	if known := g.cameras.Known(); len(known) > 0 {
		return known
	}
	ctx, cancel := context.WithTimeout(ctx, houseCameraWait)
	defer cancel()
	list, _, _ := g.cameras.LastCameras(ctx)
	return list
}

// placeableCamera: a camera the console has, or one that is in this house
// already, which can be moved and named while the console is away.
func (g *Gateway) placeableCamera(ctx context.Context, from *Client, houseID, id string) bool {
	// Only an app places cameras, and one that will be shown them.
	if from == nil || !camera.ValidID(id) || !g.houseCamerasShown(from) {
		return false
	}
	g.house.mu.RLock()
	_, placed := g.house.placed[houseID][house.CameraEntity(id)]
	g.house.mu.RUnlock()
	return placed || slices.ContainsFunc(g.houseCameraList(ctx), func(c camera.Camera) bool { return c.ID == id })
}

// choosableCamera: a camera that may be chosen for a door: one that can be
// placed, or the one that is chosen already.
func (g *Gateway) choosableCamera(ctx context.Context, from *Client, houseID, entity, id string) bool {
	if from == nil || !g.houseCamerasShown(from) {
		return false
	}
	g.house.mu.RLock()
	chosen := g.house.placed[houseID][entity].Camera == house.CameraEntity(id)
	g.house.mu.RUnlock()
	return chosen || g.placeableCamera(ctx, from, houseID, id)
}

// houseCameraEntities are the cameras as entries of the picker.
func (g *Gateway) houseCameraEntities(ctx context.Context, client *Client) []protocol.HouseEntity {
	if !g.houseCamerasShown(client) {
		return nil
	}
	var out []protocol.HouseEntity
	for _, c := range g.houseCameraList(ctx) {
		if camera.ValidID(c.ID) {
			out = append(out, protocol.HouseEntity{ID: house.CameraEntity(c.ID), Name: c.Name, Domain: "camera", Area: "UniFi camera"})
		}
	}
	return out
}

// houseChangeFor is msg as client may see it. A change of a camera it is
// not told of is only a new rev, so that the client does not miss one.
func (g *Gateway) houseChangeFor(client *Client, msg *protocol.HouseChanged) *protocol.HouseChanged {
	entity := msg.Removed
	if msg.Placed != nil {
		entity = msg.Placed.Entity
	}
	if g.houseCamerasShown(client) {
		return msg
	}
	bare := *msg
	if _, is := house.CameraOf(entity); !is {
		if msg.Placed == nil || msg.Placed.Camera == "" {
			return msg
		}
		at := *msg.Placed
		at.Camera = ""
		bare.Placed = &at
		return &bare
	}
	bare.Placed, bare.Removed = nil, ""
	return &bare
}

// sendMemberHouses sends a member the houses they have open again, after a
// switch of theirs changed.
func (g *Gateway) sendMemberHouses(client *Client) {
	g.sendHouseStates(func(c *Client) bool { return c == client })
}
