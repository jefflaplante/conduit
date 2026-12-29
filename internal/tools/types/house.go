package types

import (
	"context"

	"conduit/internal/house"
)

// HouseService is the house view as the Home tool sees it (docs/rich-client.md
// "House view"): rooms by name and which device is in which. The plan's
// drawing is never handed out. A HomeService may implement it; a member's
// does not.
type HouseService interface {
	// Houses lists the houses with a stored plan.
	Houses() []HouseView
	// PlaceInRoom puts a device in the middle of a room (the owner moves it
	// from there in the app), height metres above its floor. An empty floor
	// is the only one with such a room. With Outside (one of house.Sides)
	// it goes outside, before the outer wall on that side of the room. dry
	// only checks.
	PlaceInRoom(ctx context.Context, p RoomPlacement, dry bool) (RoomPlacement, error)
}

// RoomPlacement names a device's place.
type RoomPlacement struct {
	House, Entity, Floor, Room, Outside string
	Height                              float64
}

// HouseView is one house.
type HouseView struct {
	ID     string
	Floors []house.Floor
	Rooms  []house.Room
	Placed []house.Placement
}
