package gateway

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"conduit/internal/house"
	"conduit/internal/tools/types"
)

// The Home tool's view of the houses. The tool asks the owner before it
// places anything.

var _ types.HouseService = (*Gateway)(nil)

// Houses implements types.HouseService.
func (g *Gateway) Houses() []types.HouseView {
	h := g.house
	if h == nil {
		return nil
	}
	ids, _ := h.files.IDs()
	var out []types.HouseView
	for _, id := range ids {
		p, err := h.files.Plan(id)
		if err != nil {
			continue
		}
		v := types.HouseView{ID: id, Floors: p.Floors, Rooms: p.Rooms}
		h.mu.RLock()
		for entity, at := range h.placed[id] {
			// Cameras are placed and seen in the apps only.
			if _, is := house.CameraOf(entity); !is {
				at.Camera = ""
				v.Placed = append(v.Placed, at)
			}
		}
		h.mu.RUnlock()
		sort.Slice(v.Placed, func(i, j int) bool { return v.Placed[i].Entity < v.Placed[j].Entity })
		out = append(out, v)
	}
	return out
}

// PlaceInRoom implements types.HouseService.
func (g *Gateway) PlaceInRoom(ctx context.Context, p types.RoomPlacement, dry bool) (types.RoomPlacement, error) {
	if g.house == nil {
		return p, errors.New("the house view is not available on this gateway")
	}
	plan, err := g.house.files.Plan(p.House)
	if err != nil {
		return p, house.ErrNoPlan
	}
	if _, ok := g.placeable(p.Entity); !ok {
		return p, errUnknownEntity
	}
	var found []house.Room
	for _, f := range plan.Floors {
		if p.Floor != "" && p.Floor != f.ID {
			continue
		}
		if r, ok := plan.Room(f.ID, p.Room); ok {
			found = append(found, r)
		}
	}
	switch {
	case len(found) == 0:
		return p, fmt.Errorf("%w: the plan has no such room", house.ErrPlacement)
	case len(found) > 1:
		return p, fmt.Errorf("%w: several floors have a room of this name; name the floor", house.ErrPlacement)
	}
	p.Floor, p.Room = found[0].Floor, found[0].Name
	at := found[0].PlaceInRoom(p.Entity, p.Height)
	if p.Outside != "" {
		var ok bool
		if at, ok = plan.PlaceOutside(p.Entity, found[0], p.Outside, p.Height); !ok {
			return p, fmt.Errorf("%w: the room has no outer wall on its %s side", house.ErrPlacement, p.Outside)
		}
	}
	if dry {
		return p, nil
	}
	if _, _, err = g.placeInHouse(ctx, nil, p.House, at); err != nil && houseCode(err) == "unavailable" {
		g.logger.Warn("house: a placement was not stored", "error", err)
		return p, errors.New("the placement could not be stored")
	}
	return p, err
}
