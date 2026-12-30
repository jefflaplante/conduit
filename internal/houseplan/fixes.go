package houseplan

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
)

// Length is metres in the fixes file: a number, or a text such as 9' 2",
// 36 in or 90 cm.
type Length float64

func (l *Length) UnmarshalJSON(b []byte) error {
	var s string
	if json.Unmarshal(b, &s) == nil {
		neg := strings.HasPrefix(strings.TrimSpace(s), "-")
		f, ok := measure(strings.TrimPrefix(strings.TrimSpace(s), "-"), "m")
		if !ok {
			return fmt.Errorf(`%q is not a length: write metres (2.8) or a text such as "9' 2\"", "36 in" or "90 cm"`, s)
		}
		if neg {
			f = -f
		}
		*l = Length(f)
		return nil
	}
	var f float64
	if err := json.Unmarshal(b, &f); err != nil {
		return errors.New("a length is a number of metres or a text")
	}
	*l = Length(f)
	return nil
}

// Spot is a place in the plan: metres north and west, as the preview shows.
type Spot [2]Length

func (s Spot) point() Point { return Point{float64(s[0]), float64(s[1])} }

// Fixes is what the owner knows better than the scan (docs/house-plan.md).
type Fixes struct {
	// North is the side of the first export's drawing that looks north:
	// up, right, down or left.
	North   string     `json:"north,omitempty"`
	Heights Heights    `json:"heights,omitzero"`
	Floors  []FloorFix `json:"floors,omitempty"`
}

// Heights are the lengths a scan does not tell. Zero: the usual.
type Heights struct {
	FloorThickness Length `json:"floor_thickness,omitempty"`
	Door           Length `json:"door,omitempty"`
	Opening        Length `json:"opening,omitempty"`
	WindowTop      Length `json:"window_top,omitempty"`
}

// FloorFix is one floor, lowest first. Scan names the scanned floor it is;
// without one it is made of Rooms alone.
type FloorFix struct {
	Scan    string              `json:"scan,omitempty"`
	ID      string              `json:"id,omitempty"`
	Name    string              `json:"name,omitempty"`
	Skip    bool                `json:"skip,omitempty"`
	Ceiling Length              `json:"ceiling,omitempty"`
	Place   *PlaceFix           `json:"place,omitempty"`
	Rename  map[string]string   `json:"rename,omitempty"`
	Split   []SplitFix          `json:"split,omitempty"`
	Merge   map[string][]string `json:"merge,omitempty"`
	Quiet   []string            `json:"quiet,omitempty"`
	Rooms   []RoomFix           `json:"rooms,omitempty"`
	Remove  []RemoveFix         `json:"remove,omitempty"`
	Add     []AddFix            `json:"add,omitempty"`
	Stairs  *[]StairFix         `json:"stairs,omitempty"`
}

// PlaceFix lays a floor over the one below by hand.
type PlaceFix struct {
	Turn *int   `json:"turn,omitempty"` // degrees counter-clockwise: 0, 90, 180, 270
	Room string `json:"room,omitempty"` // this room's middle ...
	Over string `json:"over,omitempty"` // ... over that room's, one floor down
	Move Spot   `json:"move,omitzero"`  // and then so far north and west
}

// SplitFix cuts a room in two, along the line from one spot to another. The
// part with At gets Name. It puts no wall there.
type SplitFix struct {
	Room string `json:"room"`
	From Spot   `json:"from"`
	To   Spot   `json:"to"`
	Name string `json:"name"`
	At   Spot   `json:"at"`
}

// RoomFix is a room the scan does not have, with walls around it unless
// Open.
type RoomFix struct {
	Name    string `json:"name"`
	Outline []Spot `json:"outline"`
	Ceiling Length `json:"ceiling,omitempty"`
	Open    bool   `json:"open,omitempty"`
}

// RemoveFix takes away the nearest thing of a layer.
type RemoveFix struct {
	What string `json:"what"` // wall, door, window, opening or object
	At   Spot   `json:"at"`
}

// AddFix adds a wall, door, window or opening from one spot to another, or an
// object at a spot.
type AddFix struct {
	What   string `json:"what"`
	From   *Spot  `json:"from,omitempty"`
	To     *Spot  `json:"to,omitempty"`
	Thick  Length `json:"thick,omitempty"`
	Type   string `json:"type,omitempty"` // of an object
	At     *Spot  `json:"at,omitempty"`
	Width  Length `json:"width,omitempty"`
	Depth  Length `json:"depth,omitempty"`
	Facing string `json:"facing,omitempty"` // north, southwest, ... or degrees from north
	Bottom Length `json:"bottom,omitempty"`
	Height Length `json:"height,omitempty"`
	Round  bool   `json:"round,omitempty"`
}

// StairFix is a straight flight, from the middle of its lowest edge to the
// middle of its highest.
type StairFix struct {
	From  Spot   `json:"from"`
	To    Spot   `json:"to"`
	Width Length `json:"width"`
}

// ReadFixes reads a fixes file. A key it does not know is an error, so that
// a typing mistake does not pass for a fix.
func ReadFixes(raw []byte) (*Fixes, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	f := &Fixes{}
	if err := d.Decode(f); err != nil {
		var syn *json.SyntaxError
		if errors.As(err, &syn) {
			return nil, fmt.Errorf("line %d: %w", 1+bytes.Count(raw[:min(len(raw), int(syn.Offset))], []byte("\n")), err)
		}
		return nil, errors.New(strings.TrimPrefix(err.Error(), "json: "))
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("there is text after the end")
	}
	return f, nil
}

var winds = map[string]float64{"north": 0, "northeast": 45, "east": 90, "southeast": 135, "south": 180, "southwest": 225, "west": 270, "northwest": 315}

// facing is a direction as a unit vector in the plan's frame.
func facing(s string) (Point, error) {
	deg, ok := winds[strings.ToLower(strings.TrimSpace(s))]
	if !ok {
		f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return Point{}, fmt.Errorf("facing %q: write north, southwest and so on, or degrees clockwise from north", s)
		}
		deg = f
	}
	a := deg * math.Pi / 180
	return Point{math.Cos(a), -math.Sin(a)}, nil
}

var storeys = []struct{ id, name string }{{"first", "First floor"}, {"second", "Second floor"}, {"third", "Third floor"}, {"fourth", "Fourth floor"}, {"fifth", "Fifth floor"}}

func storey(n int) (id, name string) {
	if n < len(storeys) {
		return storeys[n].id, storeys[n].name
	}
	return fmt.Sprintf("floor-%d", n+1), fmt.Sprintf("Floor %d", n+1)
}

// Starter is a fixes file for the scans: every floor and every room under
// its scanned name, to be edited.
func Starter(scans []*scanned) *Fixes {
	f := &Fixes{}
	for i, s := range scans {
		id, name := storey(i)
		q := FloorFix{Scan: s.key, ID: id, Name: name, Rename: map[string]string{}}
		for _, r := range s.rooms {
			q.Rename[r.name] = r.name
		}
		f.Floors = append(f.Floors, q)
	}
	return f
}

// northOf is the side of the first drawing that looks north by its compass.
func northOf(scans []*scanned) string {
	if len(scans) == 0 || scans[0].compass == nil {
		return "up"
	}
	return []string{"up", "left", "down", "right"}[int(math.Round(*scans[0].compass/90)+4)&3]
}
