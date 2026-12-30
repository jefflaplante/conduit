package houseplan

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

const maxFile = 64 << 20

// scanned is one floor of one export, in the drawing's own frame.
type scanned struct {
	key      string // "1.2": export 1, floor 2
	file     string // the export's base name, for messages
	export   int
	rooms    []room
	walls    []ring
	doors    []passage
	windows  []passage
	openings []passage
	things   []thing
	lines    map[string][][]Point // loose furniture lines, by layer
	table    *table
	compass  *float64
}

type room struct {
	name string
	ring ring
}

// passage is a door, window or opening: the pieces to cut from the wall or
// draw as a leaf, and the lines a drawing shows.
type passage struct {
	fill ring
	line []Point
}

// Read opens Polycam floor plan exports: each a zip, a folder with the
// unpacked files, or a DXF with its CSV beside it.
func Read(paths []string) ([]*scanned, []string, error) {
	var out []*scanned
	var notes []string
	for i, p := range paths {
		dxf, csv, err := open(p)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", filepath.Base(p), err)
		}
		f, n, err := readExport(dxf, csv)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", filepath.Base(p), err)
		}
		for _, s := range f {
			s.export, s.file = i+1, filepath.Base(p)
			s.key = strconv.Itoa(i+1) + "." + s.key
		}
		for _, s := range n {
			// Not by its file name: that can be the address.
			notes = append(notes, fmt.Sprintf("export %d: %s", i+1, s))
		}
		out = append(out, f...)
	}
	return out, notes, nil
}

func open(path string) (dxf, csv []byte, err error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, nil, errors.Unwrap(err)
	}
	pick := func(names []string) (d, c string, err error) {
		for _, n := range names {
			base := filepath.Base(n)
			if strings.HasPrefix(base, ".") || strings.Contains(n, "__MACOSX") {
				continue
			}
			switch strings.ToLower(filepath.Ext(n)) {
			case ".dxf":
				if d != "" {
					return "", "", errors.New("holds more than one DXF; name the one to use")
				}
				d = n
			case ".csv":
				c = n
			}
		}
		if d == "" {
			return "", "", errors.New("holds no DXF: export the floor plan from Polycam with DXF and CSV")
		}
		return d, c, nil
	}
	file := func(name string) ([]byte, error) {
		if name == "" {
			return nil, nil
		}
		f, err := os.Open(name)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return bounded(f)
	}
	switch {
	case info.IsDir():
		list, err := os.ReadDir(path)
		if err != nil {
			return nil, nil, err
		}
		var names []string
		for _, e := range list {
			names = append(names, filepath.Join(path, e.Name()))
		}
		d, c, err := pick(names)
		if err != nil {
			return nil, nil, err
		}
		if dxf, err = file(d); err != nil {
			return nil, nil, err
		}
		csv, err = file(c)
		return dxf, csv, err
	case strings.EqualFold(filepath.Ext(path), ".zip"):
		z, err := zip.OpenReader(path)
		if err != nil {
			return nil, nil, errors.New("is not a zip file")
		}
		defer z.Close()
		var names []string
		by := map[string]*zip.File{}
		for _, f := range z.File {
			names, by[f.Name] = append(names, f.Name), f
		}
		d, c, err := pick(names)
		if err != nil {
			return nil, nil, err
		}
		member := func(n string) ([]byte, error) {
			if n == "" {
				return nil, nil
			}
			r, err := by[n].Open()
			if err != nil {
				return nil, err
			}
			defer r.Close()
			return bounded(r)
		}
		if dxf, err = member(d); err != nil {
			return nil, nil, err
		}
		csv, err = member(c)
		return dxf, csv, err
	case strings.EqualFold(filepath.Ext(path), ".dxf"):
		if dxf, err = file(path); err != nil {
			return nil, nil, err
		}
		beside := strings.TrimSuffix(path, filepath.Ext(path)) + ".csv"
		if _, err := os.Stat(beside); err != nil {
			return dxf, nil, nil
		}
		csv, err = file(beside)
		return dxf, csv, err
	}
	return nil, nil, errors.New("is not a zip, a folder or a DXF file")
}

func bounded(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxFile+1))
	if len(b) > maxFile {
		return nil, fmt.Errorf("is larger than %d MiB", maxFile>>20)
	}
	return b, err
}

func readExport(dxf, csv []byte) ([]*scanned, []string, error) {
	all, err := readDXF(dxf)
	if err != nil {
		return nil, nil, err
	}
	if len(all) == 0 {
		return nil, nil, errors.New("the drawing has no Polycam floor layers. Use Polycam's Floor Plan export, not the DXF of the 3D scan or its point cloud")
	}
	var notes []string
	tab := &tables{floors: map[string]*table{}}
	if csv == nil {
		notes = append(notes, "no CSV beside the drawing: heights are assumed and there is no furniture")
	} else if tab, err = readTable(csv); err != nil {
		return nil, nil, err
	}
	by := map[string]*scanned{}
	labels := map[string][]drawn{}
	get := func(id string) *scanned {
		if by[id] == nil {
			by[id] = &scanned{key: id, lines: map[string][][]Point{}, table: tab.floor(id), compass: tab.compass}
		}
		return by[id]
	}
	for _, d := range all {
		m := floorLayer.FindStringSubmatch(d.layer)
		id, layer := m[1], m[2]
		f := get(id)
		fill := d.kind == "fill" && len(openRing(d.path)) > 2
		pass := func(to *[]passage) {
			switch {
			case fill:
				*to = append(*to, passage{fill: openRing(d.path).ccw()})
			case d.kind == "line" && len(d.path) > 1:
				*to = append(*to, passage{line: d.path})
			}
		}
		switch layer {
		case "Floors":
			if r := openRing(d.path); d.kind == "line" && len(r) > 2 {
				f.rooms = append(f.rooms, room{ring: r.ccw()})
			}
		case "Labels-Rooms":
			if d.kind == "text" {
				labels[id] = append(labels[id], d)
			}
		case "Walls-Hatch":
			if fill {
				f.walls = append(f.walls, openRing(d.path).ccw())
			}
		case "Openings-Doors":
			pass(&f.doors)
		case "Openings-Windows":
			pass(&f.windows)
		case "Openings-Openings":
			pass(&f.openings)
		case "Objects-Furniture", "Objects-Fixtures", "Objects-Appliances":
			if d.kind == "line" && len(d.path) > 1 {
				f.lines[layer] = append(f.lines[layer], d.path)
			}
		}
	}
	ids := make([]string, 0, len(by))
	for id := range by {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, _ := strconv.Atoi(ids[i])
		b, _ := strconv.Atoi(ids[j])
		return a < b
	})
	var out []*scanned
	for _, id := range ids {
		f := by[id]
		if len(f.rooms) == 0 {
			notes = append(notes, "floor "+id+" has no rooms and is left out")
			continue
		}
		notes = append(notes, f.nameRooms(labels[id])...)
		if left := f.findThings(); len(left) > 0 {
			var s []string
			for _, t := range left {
				s = append(s, fmt.Sprintf("%s (%s)", t.typ, t.room))
			}
			notes = append(notes, "in the table but not found on the drawing: "+strings.Join(s, ", "))
		}
		out = append(out, f)
	}
	if len(out) == 0 {
		return nil, nil, errors.New("the drawing has no rooms")
	}
	return out, notes, nil
}

// nameRooms gives each room the label inside it.
func (f *scanned) nameRooms(labels []drawn) []string {
	var notes []string
	used := map[string]bool{}
	for _, l := range labels {
		hit := false
		for i := range f.rooms {
			if r := &f.rooms[i]; r.name == "" && r.ring.contains(l.path[0]) {
				r.name, hit = l.text, true
				used[l.text] = true
				break
			}
		}
		if !hit {
			notes = append(notes, "a room label lies in no room of its own on floor "+f.key)
		}
	}
	n := 0
	for i := range f.rooms {
		for f.rooms[i].name == "" {
			n++
			if name := "Unnamed " + strconv.Itoa(n); !used[name] {
				f.rooms[i].name = name
			}
		}
	}
	return notes
}
