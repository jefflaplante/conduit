// Package house keeps the owner's house plans and where the home devices
// are in them (docs/rich-client.md "House view").
//
// A plan is a parametric floor plan: floors, named parameters with their
// default values, and drawn entities whose points move with the
// parameters. It is private: it lives in <data_dir>/houses, outside what
// the agent's tools can read, and only an owner's client is sent it. The
// agent is told floor and room names and where devices are, never the
// drawing.
package house

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// What a plan may hold.
const (
	Format  = "parametric-floor-plan"
	Version = 2

	MaxPlanBytes  = 4 << 20
	maxFloors     = 16
	maxParameters = 200
	maxEntities   = 20000
	maxNumbers    = 4096 // coordinates of one entity
	maxMoves      = 64   // parameters that move one entity
	maxText       = 4000
	maxName       = 80
	maxCoordinate = 1000 // metres
)

var (
	idPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)
	paramPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	layerPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)
)

// ValidID reports whether id can name a house.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// Floor is one storey, lowest first as the plan lists them.
type Floor struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Room is a named area at the parameters' default values.
type Room struct {
	Floor string
	Name  string
	// Ring is the outline as x, y pairs in the plan's frame.
	Ring []float64
	// Bottom is the height of its floor in the building.
	Bottom float64
}

// Plan is a validated plan. Raw is the file as it was imported.
type Plan struct {
	Raw    []byte
	Tag    string // names the content
	Floors []Floor
	Rooms  []Room
	// Parameters and Entities are counts, for the CLI.
	Parameters, Entities int
}

type document struct {
	Format     string            `json:"format"`
	Version    int               `json:"version"`
	Units      string            `json:"units"`
	Frame      map[string]string `json:"frame"`
	About      string            `json:"about"`
	Floors     []Floor           `json:"floors"`
	Parameters []struct {
		ID      string   `json:"id"`
		Name    string   `json:"name"`
		Group   string   `json:"group"`
		Default *float64 `json:"default"`
		Min     *float64 `json:"min"`
		Max     *float64 `json:"max"`
		Source  string   `json:"source"`
		Note    string   `json:"note"`
	} `json:"parameters"`
	Entities []struct {
		Floor  string               `json:"floor"`
		Layer  string               `json:"layer"`
		Kind   string               `json:"kind"`
		Type   string               `json:"type"`
		Name   string               `json:"name"`
		Points []float64            `json:"p"`
		Moves  map[string][]float64 `json:"d"`
		Z      []float64            `json:"z"`
		ZMoves map[string][]float64 `json:"zd"`
		Label  []float64            `json:"label"`
		Slope  []float64            `json:"slope"`
		Sloped map[string][]float64 `json:"sloped"`
	} `json:"entities"`
}

// Parse validates a plan file. Its errors name positions in the file, never
// the file's text.
func Parse(raw []byte) (*Plan, error) {
	if len(raw) > MaxPlanBytes {
		return nil, fmt.Errorf("the plan is larger than %d MiB", MaxPlanBytes>>20)
	}
	var doc document
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&doc); err != nil {
		return nil, decodeError(err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("there is text after the plan's JSON")
	}
	switch {
	case doc.Format != Format:
		return nil, fmt.Errorf("format must be %q", Format)
	case doc.Version != Version:
		return nil, fmt.Errorf("version must be %d", Version)
	case doc.Units != "m":
		return nil, errors.New(`units must be "m"`)
	case len(doc.Floors) == 0 || len(doc.Floors) > maxFloors:
		return nil, fmt.Errorf("a plan has 1 to %d floors", maxFloors)
	case len(doc.Parameters) > maxParameters:
		return nil, fmt.Errorf("a plan has at most %d parameters", maxParameters)
	case len(doc.Entities) == 0 || len(doc.Entities) > maxEntities:
		return nil, fmt.Errorf("a plan has 1 to %d entities", maxEntities)
	case !cleanText(doc.About, maxText):
		return nil, errors.New("about is too long or holds control characters")
	}
	sum := sha256.Sum256(raw)
	p := &Plan{Raw: raw, Tag: hex.EncodeToString(sum[:16]), Floors: doc.Floors,
		Parameters: len(doc.Parameters), Entities: len(doc.Entities)}

	floors := map[string]bool{}
	for i, f := range doc.Floors {
		if !ValidID(f.ID) || floors[f.ID] || strings.TrimSpace(f.Name) == "" || !cleanText(f.Name, maxName) {
			return nil, fmt.Errorf("floors[%d]: needs a unique id (a-z, 0-9, _ and -) and a name", i)
		}
		floors[f.ID] = true
	}
	params := map[string]bool{}
	for i, q := range doc.Parameters {
		at := fmt.Sprintf("parameters[%d]", i)
		if !paramPattern.MatchString(q.ID) || params[q.ID] {
			return nil, fmt.Errorf("%s: needs a unique id of letters, digits and _", at)
		}
		params[q.ID] = true
		for _, s := range []string{q.Name, q.Group, q.Source, q.Note} {
			if !cleanText(s, maxText) {
				return nil, fmt.Errorf("%s: a text is too long or holds control characters", at)
			}
		}
		if q.Default == nil || q.Min == nil || q.Max == nil ||
			!numbers(*q.Default, *q.Min, *q.Max) || *q.Min > *q.Default || *q.Default > *q.Max {
			return nil, fmt.Errorf("%s: needs min, default and max, in that order", at)
		}
	}
	moves := func(m map[string][]float64, ok func(n int) bool) error {
		if len(m) > maxMoves {
			return fmt.Errorf("moves with more than %d parameters", maxMoves)
		}
		for k, v := range m {
			switch {
			case !params[k]:
				return errors.New("moves with a parameter the plan does not have")
			case !ok(len(v)):
				return errors.New("a parameter's list has the wrong length")
			case !numbers(v...):
				return errors.New("a number is out of range")
			}
		}
		return nil
	}
	for i, e := range doc.Entities {
		bad := func(format string, a ...any) error {
			return fmt.Errorf("entities[%d]: %s", i, fmt.Sprintf(format, a...))
		}
		least := 6
		switch e.Kind {
		case "area", "hole":
		case "line":
			least = 4
		default:
			return nil, bad("kind must be area, hole or line")
		}
		n := len(e.Points)
		switch {
		case !floors[e.Floor]:
			return nil, bad("is on a floor the plan does not have")
		case !layerPattern.MatchString(e.Layer):
			return nil, bad("needs a layer")
		case !cleanText(e.Name, maxName) || !cleanText(e.Type, maxName):
			return nil, bad("name or type is too long or holds control characters")
		case n < least || n > maxNumbers || n%2 != 0:
			return nil, bad("p must be %d to %d numbers in pairs", least, maxNumbers)
		case len(e.Z) != 0 && len(e.Z) != 2, len(e.Label) != 0 && len(e.Label) != 2, len(e.Slope) != 0 && len(e.Slope) != 2:
			return nil, bad("z, label and slope are pairs")
		case !numbers(e.Points...) || !numbers(e.Z...) || !numbers(e.Label...) || !numbers(e.Slope...):
			return nil, bad("a number is out of range")
		}
		pair := func(k int) bool { return k == 2 }
		for _, err := range []error{
			moves(e.Moves, func(k int) bool { return k == 2 || k == n }),
			moves(e.ZMoves, pair), moves(e.Sloped, pair),
		} {
			if err != nil {
				return nil, bad("%s", err)
			}
		}
		if e.Layer != "rooms" || e.Kind != "area" || strings.TrimSpace(e.Name) == "" {
			continue
		}
		r := Room{Floor: e.Floor, Name: e.Name, Ring: e.Points}
		if len(e.Z) == 2 {
			r.Bottom = e.Z[0]
		}
		p.Rooms = append(p.Rooms, r)
	}
	return p, nil
}

// decodeError says where the JSON is wrong without quoting it.
func decodeError(err error) error {
	var syn *json.SyntaxError
	var typ *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syn):
		return fmt.Errorf("not valid JSON at byte %d", syn.Offset)
	case errors.As(err, &typ):
		return fmt.Errorf("the value at byte %d has the wrong type", typ.Offset)
	}
	return errors.New("not a complete JSON document")
}

func numbers(v ...float64) bool {
	for _, f := range v {
		if math.IsNaN(f) || math.Abs(f) > maxCoordinate {
			return false
		}
	}
	return true
}

// cleanText: at most limit bytes of printable text (line breaks allowed).
func cleanText(s string, limit int) bool {
	if len(s) > limit || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Cf, r)) {
			return false
		}
	}
	return true
}

// HasFloor reports whether the plan has the floor.
func (p *Plan) HasFloor(id string) bool {
	for _, f := range p.Floors {
		if f.ID == id {
			return true
		}
	}
	return false
}

// Room returns a floor's room by its name, ignoring case.
func (p *Plan) Room(floor, name string) (Room, bool) {
	for _, r := range p.Rooms {
		if r.Floor == floor && strings.EqualFold(r.Name, name) {
			return r, true
		}
	}
	return Room{}, false
}

// RoomAt returns the smallest room of the floor that holds the point.
func (p *Plan) RoomAt(floor string, x, y float64) (Room, bool) {
	var best Room
	found := false
	for _, r := range p.Rooms {
		if r.Floor == floor && r.Contains(x, y) && (!found || r.area() < best.area()) {
			best, found = r, true
		}
	}
	return best, found
}

// Contains is the even-odd rule.
func (r Room) Contains(x, y float64) bool {
	in := false
	n := len(r.Ring) / 2
	for i, j := 0, n-1; i < n; j, i = i, i+1 {
		xi, yi, xj, yj := r.Ring[2*i], r.Ring[2*i+1], r.Ring[2*j], r.Ring[2*j+1]
		if (yi > y) != (yj > y) && x < (xj-xi)*(y-yi)/(yj-yi)+xi {
			in = !in
		}
	}
	return in
}

func (r Room) area() float64 {
	sum := 0.0
	n := len(r.Ring) / 2
	for i, j := 0, n-1; i < n; j, i = i, i+1 {
		sum += r.Ring[2*j]*r.Ring[2*i+1] - r.Ring[2*i]*r.Ring[2*j+1]
	}
	return math.Abs(sum) / 2
}

func (r Room) box() (x0, y0, x1, y1 float64) {
	x0, y0, x1, y1 = math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for i := 0; i+1 < len(r.Ring); i += 2 {
		x0, x1 = math.Min(x0, r.Ring[i]), math.Max(x1, r.Ring[i])
		y0, y1 = math.Min(y0, r.Ring[i+1]), math.Max(y1, r.Ring[i+1])
	}
	return x0, y0, x1, y1
}

// fraction is where a point is in the room's box.
func (r Room) fraction(x, y float64) (dx, dy float64) {
	x0, y0, x1, y1 := r.box()
	dx, dy = 0.5, 0.5
	if x1 > x0 {
		dx = (x - x0) / (x1 - x0)
	}
	if y1 > y0 {
		dy = (y - y0) / (y1 - y0)
	}
	return dx, dy
}

// at is the point of its box these fractions name.
func (r Room) at(dx, dy float64) (x, y float64) {
	x0, y0, x1, y1 := r.box()
	return x0 + dx*(x1-x0), y0 + dy*(y1-y0)
}

// Middle is a point inside the room: the middle of its box, or, in a room
// bent around that, the middle of the widest stretch of a line through the room.
func (r Room) Middle() (x, y float64) {
	x0, y0, x1, y1 := r.box()
	x, y = (x0+x1)/2, (y0+y1)/2
	if r.Contains(x, y) {
		return x, y
	}
	best := -1.0
	n := len(r.Ring) / 2
	for i := range n {
		// Lines halfway between neighbouring corners never run along a wall
		// of a right-angled room.
		cy := (r.Ring[2*i+1] + r.Ring[2*((i+1)%n)+1]) / 2
		var xs []float64
		for a, b := 0, n-1; a < n; b, a = a, a+1 {
			xa, ya, xb, yb := r.Ring[2*a], r.Ring[2*a+1], r.Ring[2*b], r.Ring[2*b+1]
			if (ya > cy) != (yb > cy) {
				xs = append(xs, (xb-xa)*(cy-ya)/(yb-ya)+xa)
			}
		}
		for _, a := range xs {
			for _, b := range xs {
				if b-a > best && r.Contains((a+b)/2, cy) {
					best, x, y = b-a, (a+b)/2, cy
				}
			}
		}
	}
	return x, y
}
