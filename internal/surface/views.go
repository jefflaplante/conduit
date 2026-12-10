package surface

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Saved views: a named composition the agent can show again without
// restating its layout, so a later show sends only the data that changed.
// A view is a canvas scene, one home tile, or the visible tiles of one
// home page. Its fields are the nodes that carry data; data for a show is
// merged into those nodes' props and the whole scene is validated again.
//
// Views are gateway-wide and owner-only, like the home screen. This file
// holds the model and its rules on plain values; the hub's operations are
// in views_hub.go (state, canvas views) and views_home.go (tile and page
// views, home tile fields).

// View kinds.
const (
	ViewKindCanvas = "canvas"
	ViewKindTile   = "tile"
	ViewKindPage   = "page"
)

const (
	// MaxViews is the most views the gateway keeps.
	MaxViews = 64
	// MaxViewNameLen bounds a view's name; MaxViewDescriptionLen its
	// description and each field's note.
	MaxViewNameLen        = 40
	MaxViewDescriptionLen = 200
	// MaxViewFields bounds the fields of one view: each is listed in tool
	// results and in a refresh prompt.
	MaxViewFields = 128
)

// ViewRefreshSource is the turn source of the background turn the gateway
// starts when a client opens a canvas view that has refresh instructions.
// Such a turn may show views (Canvas show) and nothing else of them.
const ViewRefreshSource = "view_refresh"

var viewNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,39}$`)

// ValidViewName reports whether s is usable as a view name: lowercase
// letters, digits, '_' and '-', starting with a letter or digit, at most
// MaxViewNameLen.
func ValidViewName(s string) bool { return viewNamePattern.MatchString(s) }

// Field is a node of a saved scene that carries data. In a page view its
// ID is "<tile id>/<node id>"; anywhere else it is the node's id. Type is
// the node's type when the field was made.
type Field struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Note string `json:"note,omitempty"`
}

// FieldSpec is a field as the agent names it: an id and an optional note.
type FieldSpec struct {
	ID   string
	Note string
}

// ViewTile is one home tile kept in a tile or page view.
type ViewTile struct {
	ID      string   `json:"id"`
	Title   string   `json:"title,omitempty"`
	Order   int      `json:"order,omitempty"`
	Span    int      `json:"span,omitempty"`
	Refresh *Refresh `json:"refresh,omitempty"`
	Root    Node     `json:"root"`
}

// View is one saved view. Canvas is set for a canvas view; Tiles holds the
// one tile of a tile view or the tiles of a page view, whose page name is
// PageName.
type View struct {
	Name        string  `json:"name"`
	Kind        string  `json:"kind"`
	Description string  `json:"description,omitempty"`
	Fields      []Field `json:"fields,omitempty"`
	// RefreshInstructions (canvas views only) tell a background turn how
	// to fetch fresh data when a client opens the view (surface_view_show).
	RefreshInstructions string      `json:"refresh_instructions,omitempty"`
	Canvas              *Canvas     `json:"canvas,omitempty"`
	Tiles               []*ViewTile `json:"tiles,omitempty"`
	PageName            string      `json:"page_name,omitempty"`
	UpdatedAt           string      `json:"updated_at,omitempty"`
}

// ViewSummary is a view as clients are told about it (surface_views).
type ViewSummary struct {
	Name        string `json:"name"`
	Kind        string `json:"kind"`
	Description string `json:"description"`
}

// Summary returns v as clients are told about it.
func (v *View) Summary() ViewSummary {
	return ViewSummary{Name: v.Name, Kind: v.Kind, Description: v.Description}
}

// ViewInput is what a save is given beyond the scene itself.
type ViewInput struct {
	Name        string
	Description string
	// Fields names the data nodes; nil derives them (DefaultFields).
	Fields []FieldSpec
	// RefreshInstructions applies to canvas views only.
	RefreshInstructions string
}

// cloneView copies v deeply, so a caller cannot reach stored scenes.
func cloneView(v *View) (*View, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out View
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// checkViewText cleans a description or note and bounds it.
func checkViewText(path, s string) (string, error) {
	clean := CleanPageName(s)
	if n := len([]rune(clean)); n > MaxViewDescriptionLen {
		return "", verr(path, "is %d characters, limit is %d", n, MaxViewDescriptionLen)
	}
	return clean, nil
}

// checkViewInput validates the parts of a save that do not depend on the
// scene. It returns the cleaned description and refresh instructions.
func checkViewInput(in ViewInput, kind string) (desc, refresh string, err error) {
	if !ValidViewName(in.Name) {
		return "", "", verr("name", "%q is not a view name: lowercase letters, digits, _ and -, at most %d, e.g. \"energy-today\"", in.Name, MaxViewNameLen)
	}
	if desc, err = checkViewText("description", in.Description); err != nil {
		return "", "", err
	}
	refresh = strings.TrimSpace(in.RefreshInstructions)
	if refresh != "" && kind != ViewKindCanvas {
		return "", "", verr("refresh_instructions", "applies to canvas views only; a tile keeps its own refresh schedule")
	}
	if n := len([]rune(refresh)); n > maxRefreshInstructions {
		return "", "", verr("refresh_instructions", "is %d characters, limit is %d", n, maxRefreshInstructions)
	}
	return desc, refresh, nil
}

// isDataNode reports whether n carries data: a leaf node (not a layout
// container, spacer or divider) with at least one of its own properties.
func isDataNode(n Node) bool {
	typ, _ := n["type"].(string)
	if typ == "spacer" || typ == "divider" {
		return false
	}
	spec, ok := specFor(typ)
	if !ok || spec.container {
		return false
	}
	for key := range spec.props {
		if _, has := n[key]; has {
			return true
		}
	}
	return false
}

// walkNodes calls fn for every node of root in document order.
func walkNodes(root Node, fn func(Node)) {
	var walk func(Node, int)
	walk = func(n Node, depth int) {
		if n == nil || depth > 64 {
			return
		}
		fn(n)
		kids, _ := n["children"].([]interface{})
		for _, k := range kids {
			if child, ok := k.(map[string]interface{}); ok {
				walk(child, depth+1)
			}
		}
	}
	walk(root, 0)
}

// findNode returns the node of root with id, or nil.
func findNode(root Node, id string) Node {
	var found Node
	walkNodes(root, func(n Node) {
		if found == nil {
			if nid, _ := n["id"].(string); nid == id {
				found = n
			}
		}
	})
	return found
}

// DefaultFields are the fields of a scene nobody named: every node with an
// id that carries data, in document order. prefix ("<tile id>/" in a page
// view, else "") goes before each node id.
func DefaultFields(root Node, prefix string) []Field {
	var out []Field
	walkNodes(root, func(n Node) {
		id, _ := n["id"].(string)
		if id == "" || !isDataNode(n) {
			return
		}
		typ, _ := n["type"].(string)
		out = append(out, Field{ID: prefix + id, Type: typ})
	})
	return out
}

// resolveFields turns the fields the agent named into fields of the
// scenes, keyed by tile id ("" for a canvas or single tile; paged makes
// ids "<tile id>/<node id>"). Every id must name a node; nil specs derive
// the fields.
func resolveFields(specs []FieldSpec, scenes map[string]Node, order []string, paged bool) ([]Field, error) {
	var out []Field
	if specs == nil {
		for _, key := range order {
			prefix := ""
			if paged {
				prefix = key + "/"
			}
			out = append(out, DefaultFields(scenes[key], prefix)...)
		}
	} else {
		seen := map[string]bool{}
		for i, s := range specs {
			id := strings.TrimSpace(s.ID)
			path := fmt.Sprintf("fields[%d]", i)
			if seen[id] {
				return nil, verr(path, "%q is named twice", id)
			}
			seen[id] = true
			node, err := fieldNode(scenes, id, paged)
			if err != nil {
				return nil, verr(path, "%s; node ids present: %s", err.Error(), strings.Join(sceneIDs(scenes, order, paged), ", "))
			}
			note, err := checkViewText(path+".note", s.Note)
			if err != nil {
				return nil, err
			}
			typ, _ := node["type"].(string)
			out = append(out, Field{ID: id, Type: typ, Note: note})
		}
	}
	if len(out) > MaxViewFields {
		return nil, verr("fields", "the view has %d fields, limit is %d; name the fields that change", len(out), MaxViewFields)
	}
	return out, nil
}

// fieldNode finds the node a field id names.
func fieldNode(scenes map[string]Node, id string, paged bool) (Node, error) {
	key, nodeID := "", id
	if paged {
		i := strings.Index(id, "/")
		if i < 0 {
			return nil, fmt.Errorf("%q is not <tile id>/<node id>", id)
		}
		key, nodeID = id[:i], id[i+1:]
	}
	scene, ok := scenes[key]
	if !ok || !ValidID(nodeID) {
		return nil, fmt.Errorf("no node %q", id)
	}
	node := findNode(scene, nodeID)
	if node == nil {
		return nil, fmt.Errorf("no node %q", id)
	}
	return node, nil
}

// sceneIDs lists the node ids of the scenes, as field ids.
func sceneIDs(scenes map[string]Node, order []string, paged bool) []string {
	var out []string
	for _, key := range order {
		walkNodes(scenes[key], func(n Node) {
			if id, _ := n["id"].(string); id != "" {
				if paged {
					id = key + "/" + id
				}
				out = append(out, id)
			}
		})
	}
	if len(out) == 0 {
		out = []string{"(none: give the data nodes an id)"}
	}
	return out
}

// checkFieldsPresent reports a field whose node is missing from the
// scenes (a saved view whose scene no longer has it).
func checkFieldsPresent(fields []Field, scenes map[string]Node, paged bool) error {
	for _, f := range fields {
		if _, err := fieldNode(scenes, f.ID, paged); err != nil {
			return fmt.Errorf("field %s: %v", f.ID, err)
		}
	}
	return nil
}

// validateView checks a view as loaded or before it is stored: its name
// and kind, its scenes against the schema, and that every field names a
// node.
func validateView(v *View, lim Limits) error {
	if v == nil {
		return fmt.Errorf("empty view")
	}
	if !ValidViewName(v.Name) {
		return fmt.Errorf("bad name %q", v.Name)
	}
	scenes, order, err := viewScenes(v)
	if err != nil {
		return err
	}
	for _, key := range order {
		if _, err := Validate(scenes[key], lim); err != nil {
			if key != "" {
				return fmt.Errorf("tile %s: %w", key, err)
			}
			return err
		}
	}
	return checkFieldsPresent(v.Fields, scenes, v.Kind == ViewKindPage)
}

// viewScenes returns the scenes of v keyed as field ids address them
// ("" for a canvas or the tile of a tile view; tile ids in a page view),
// with the keys in order. The scenes are v's own, not copies.
func viewScenes(v *View) (map[string]Node, []string, error) {
	switch v.Kind {
	case ViewKindCanvas:
		if v.Canvas == nil || v.Canvas.Root == nil {
			return nil, nil, fmt.Errorf("canvas view has no scene")
		}
		return map[string]Node{"": v.Canvas.Root}, []string{""}, nil
	case ViewKindTile:
		if len(v.Tiles) != 1 || v.Tiles[0] == nil || v.Tiles[0].Root == nil || !ValidID(v.Tiles[0].ID) {
			return nil, nil, fmt.Errorf("tile view needs exactly one tile with a scene")
		}
		return map[string]Node{"": v.Tiles[0].Root}, []string{""}, nil
	case ViewKindPage:
		if len(v.Tiles) == 0 {
			return nil, nil, fmt.Errorf("page view has no tiles")
		}
		scenes := map[string]Node{}
		order := make([]string, 0, len(v.Tiles))
		for _, t := range v.Tiles {
			if t == nil || t.Root == nil || !ValidID(t.ID) {
				return nil, nil, fmt.Errorf("page view has a tile without an id or scene")
			}
			if _, dup := scenes[t.ID]; dup {
				return nil, nil, fmt.Errorf("page view has tile %s twice", t.ID)
			}
			scenes[t.ID] = t.Root
			order = append(order, t.ID)
		}
		return scenes, order, nil
	}
	return nil, nil, fmt.Errorf("unknown view kind %q", v.Kind)
}

// tileFields returns the fields of a page view that belong to tile id,
// with the tile prefix taken off.
func tileFields(fields []Field, id string) []Field {
	var out []Field
	prefix := id + "/"
	for _, f := range fields {
		if strings.HasPrefix(f.ID, prefix) {
			f.ID = f.ID[len(prefix):]
			out = append(out, f)
		}
	}
	return out
}
