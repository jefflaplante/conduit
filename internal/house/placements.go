package house

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"
)

// MaxPlacements is how many devices one house holds.
const MaxPlacements = 500

// MaxOutside is how far outside a room's outline a device may be, in metres.
const MaxOutside = 20

// MaxLabel is the length of a placement's label, in bytes.
const MaxLabel = 80

// What a placed device is drawn as.
const (
	ShowsLight  = "light"
	ShowsSwitch = "switch"
)

// What a client says of Placement.Camera besides a camera.
const (
	CameraAuto = "auto"
	CameraNone = "none"
)

// Errors of a placement.
var (
	ErrFull      = fmt.Errorf("a house holds at most %d devices", MaxPlacements)
	ErrNotPlaced = errors.New("this device is not placed in the house")
	ErrPlacement = errors.New("the place is not valid")
)

// Placement is where a home entity is: X, Y in the plan's frame and Z the
// height in the building, in metres. DX, DY is the same point as a
// fraction of its room's box, by which it moves along when a parameter
// moves the room.
type Placement struct {
	Entity string  `json:"entity"`
	Floor  string  `json:"floor"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	Z      float64 `json:"z"`
	Room   string  `json:"room,omitempty"`
	Label  string  `json:"label,omitempty"`
	// Shows is what the device is drawn as: ShowsLight, ShowsSwitch, or ""
	// for not said (a client that does not know it, too: what was said
	// before then stays). It is drawing only; commands and tiers follow the
	// entity.
	Shows string `json:"shows,omitempty"`

	// Camera is whose picture an app shows while it asks about this device
	// (a door): CameraEntity of one, CameraNone, or "" for the app's own
	// choice. A client says CameraAuto for that; "" from one means that it
	// does not say, and what was chosen before stays.
	Camera string `json:"camera,omitempty"`

	DX *float64 `json:"dx,omitempty"`
	DY *float64 `json:"dy,omitempty"`

	// OX, OY: the device is outside the house, this far north and west (in
	// metres) of the point DX, DY names, which is then the nearest point of
	// Room. So it keeps its distance when a parameter moves the walls. nil
	// for a device in a room, and from a client that does not know them.
	OX *float64 `json:"ox,omitempty"`
	OY *float64 `json:"oy,omitempty"`
}

// Outside says that a device is outside the house's walls.
func (at Placement) Outside() bool { return at.OX != nil && at.OY != nil }

// Store keeps the placements in gateway.db (migrations 37 to 40).
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// NewStore wraps db.
func NewStore(db *sql.DB) *Store { return &Store{db: db, now: time.Now} }

// All returns every house's placements by entity id, and each house's
// revision.
func (s *Store) All(ctx context.Context) (map[string]map[string]Placement, map[string]int64, error) {
	placed, revs := map[string]map[string]Placement{}, map[string]int64{}
	rows, err := s.db.QueryContext(ctx, `SELECT house, entity, floor, x, y, z, room, dx, dy, ox, oy, label, shows, camera FROM house_placements`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var p Placement
		if err := rows.Scan(&id, &p.Entity, &p.Floor, &p.X, &p.Y, &p.Z, &p.Room, &p.DX, &p.DY, &p.OX, &p.OY, &p.Label, &p.Shows, &p.Camera); err != nil {
			return nil, nil, err
		}
		if placed[id] == nil {
			placed[id] = map[string]Placement{}
		}
		placed[id][p.Entity] = p
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	rr, err := s.db.QueryContext(ctx, `SELECT house, rev FROM house_revs`)
	if err != nil {
		return nil, nil, err
	}
	defer rr.Close()
	for rr.Next() {
		var id string
		var rev int64
		if err := rr.Scan(&id, &rev); err != nil {
			return nil, nil, err
		}
		revs[id] = rev
	}
	return placed, revs, rr.Err()
}

// Put places or moves a device and returns the house's new revision.
func (s *Store) Put(ctx context.Context, house string, p Placement) (int64, error) {
	return s.change(ctx, house, func(tx *sql.Tx) error {
		var others int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM house_placements WHERE house = ? AND entity <> ?`,
			house, p.Entity).Scan(&others); err != nil {
			return err
		}
		if others >= MaxPlacements {
			return ErrFull
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO house_placements (house, entity, floor, x, y, z, room, dx, dy, ox, oy, label, shows, camera, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(house, entity) DO UPDATE SET floor = excluded.floor, x = excluded.x, y = excluded.y, z = excluded.z,
			room = excluded.room, dx = excluded.dx, dy = excluded.dy, ox = excluded.ox, oy = excluded.oy, label = excluded.label, shows = excluded.shows, camera = excluded.camera, updated_at = excluded.updated_at`,
			house, p.Entity, p.Floor, p.X, p.Y, p.Z, p.Room, p.DX, p.DY, p.OX, p.OY, p.Label, p.Shows, p.Camera, s.now().UnixMilli())
		return err
	})
}

// Delete takes a device out of the house.
func (s *Store) Delete(ctx context.Context, house, entity string) (int64, error) {
	return s.change(ctx, house, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM house_placements WHERE house = ? AND entity = ?`, house, entity)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return errors.Join(err, ErrNotPlaced)
		}
		return nil
	})
}

func (s *Store) change(ctx context.Context, house string, do func(*sql.Tx) error) (rev int64, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if err := do(tx); err != nil {
		return 0, err
	}
	if err := tx.QueryRowContext(ctx, `INSERT INTO house_revs (house, rev) VALUES (?, 1)
		ON CONFLICT(house) DO UPDATE SET rev = rev + 1 RETURNING rev`, house).Scan(&rev); err != nil {
		return 0, err
	}
	return rev, tx.Commit()
}

// Check validates a placement a client sent. The client places a device
// with the plan it has open; what it left out about the room is filled in
// at the parameters' defaults. The error text is fit for a client.
func (p *Plan) Check(at Placement) (Placement, error) {
	fail := func(text string) (Placement, error) { return Placement{}, fmt.Errorf("%w: %s", ErrPlacement, text) }
	fractions := at.DX != nil && at.DY != nil
	switch {
	case !numbers(at.X, at.Y, at.Z) || (fractions && !numbers(*at.DX, *at.DY)):
		return fail("a coordinate is out of range")
	case !p.HasFloor(at.Floor):
		return fail("the plan has no such floor")
	case !cleanText(at.Label, MaxLabel):
		return fail("the label is too long or holds control characters")
	case at.Shows != "" && at.Shows != ShowsLight && at.Shows != ShowsSwitch:
		return fail("a device shows as light or as switch")
	case !validCamera(at.Camera):
		return fail("a device's camera is a camera of the house, auto or none")
	case (at.OX == nil) != (at.OY == nil):
		return fail("a device outside has both ox and oy")
	case at.Outside() && (at.Room == "" || !fractions):
		return fail("a device outside names the nearest room, dx and dy")
	case at.Outside() && !(math.Hypot(*at.OX, *at.OY) <= MaxOutside):
		return fail("the device is too far from the house")
	}
	if at.Room == "" {
		r, ok := p.RoomAt(at.Floor, at.X, at.Y)
		if !ok {
			at.DX, at.DY = nil, nil
			return at, nil
		}
		return at.in(r), nil
	}
	r, ok := p.Room(at.Floor, at.Room)
	if !ok {
		return fail("the floor has no such room")
	}
	if fractions {
		at.Room = r.Name
		return at, nil
	}
	return at.in(r), nil
}

func validCamera(s string) bool {
	if s == "" || s == CameraAuto || s == CameraNone {
		return true
	}
	id, is := CameraOf(s)
	return is && id != "" && cleanText(s, maxCamera)
}

// maxCamera is more than the longest camera id (internal/camera) needs.
const maxCamera = 160

// Kept completes a placement from a client that may not know of devices
// outside: it sends no OX, OY. was is what is stored, if anything is.
// Such a client moves devices only within rooms, so the same point as
// before, or one in no room, is a device that is still outside.
func (p *Plan) Kept(at Placement, was *Placement) Placement {
	if at.Outside() || at.Room == "" || at.DX == nil || at.DY == nil {
		return at
	}
	if was != nil && was.Floor == at.Floor && was.X == at.X && was.Y == at.Y {
		if was.Outside() {
			at.Room, at.DX, at.DY, at.OX, at.OY = was.Room, was.DX, was.DY, was.OX, was.OY
		}
		return at
	}
	r, ok := p.Room(at.Floor, at.Room)
	if _, in := p.RoomAt(at.Floor, at.X, at.Y); in || !ok {
		return at
	}
	x, y := r.at(*at.DX, *at.DY)
	ox, oy := at.X-x, at.Y-y
	if d := math.Hypot(ox, oy); d < minOutside || d > MaxOutside {
		return at
	}
	at.OX, at.OY = &ox, &oy
	return at
}

// minOutside is more than a wall is thick.
const minOutside = 0.3

func (at Placement) in(r Room) Placement {
	dx, dy := r.fraction(at.X, at.Y)
	at.Room, at.DX, at.DY = r.Name, &dx, &dy
	return at
}

// PlaceInRoom puts an entity in the middle of a room, height metres above
// its floor.
func (r Room) PlaceInRoom(entity string, height float64) Placement {
	x, y := r.Middle()
	return Placement{Entity: entity, Floor: r.Floor, X: x, Y: y, Z: r.Bottom + height}.in(r)
}

// Sides are the outer sides of a room a device can be placed at, as the
// plan's frame has them: x north, y west.
var Sides = []string{"north", "south", "east", "west"}

// PlaceOutside puts an entity outside, before the middle of a room's side
// and height metres above its floor. ok is false when no outer wall is
// there.
func (p *Plan) PlaceOutside(entity string, r Room, side string, height float64) (Placement, bool) {
	dx, dy, ox, oy := 0.5, 0.5, 0.0, 0.0
	switch side {
	case "north":
		dx, ox = 1, outsideBy
	case "south":
		dx, ox = 0, -outsideBy
	case "west":
		dy, oy = 1, outsideBy
	case "east":
		dy, oy = 0, -outsideBy
	default:
		return Placement{}, false
	}
	x, y := r.at(dx, dy)
	// Another room behind the wall, near or a little further, means that
	// it is an inner one.
	for _, k := range []float64{0.5, 1, 2, 3} {
		if _, in := p.RoomAt(r.Floor, x+ox*k, y+oy*k); in {
			return Placement{}, false
		}
	}
	return Placement{Entity: entity, Floor: r.Floor, X: x + ox, Y: y + oy, Z: r.Bottom + height,
		Room: r.Name, DX: &dx, DY: &dy, OX: &ox, OY: &oy}, true
}

// outsideBy clears the wall.
const outsideBy = 0.6
