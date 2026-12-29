package surface

import (
	"fmt"
	"strings"
)

// Plugin tiles in the household (docs/plugins.md "Sharing a tile with the
// household"). The owner names views of a plugin in its config entry
// (household_views); the gateway hands the ids of those tiles, as they are
// on the owner's own home screen, to SetOwnerHouseholdTiles, and members
// with a home are sent a copy (buttons are removed, devices granted to the
// member still work) beside the owner's other shared tiles. The
// config is the only way: ShareHome refuses a plugin tile, and a Shared
// flag on one counts for nothing.
//
// A plugin's scene carries more than it draws: refs, tool arguments,
// sheet arguments, addresses, prefilled text. So the copy is built, not
// filtered: memberProps names every property that is drawn, everything
// else is dropped, and a property or node type added to the schema later
// is dropped until it is named here (TestMemberPropsCoverSchema makes
// that a decision).

// PluginTileGrant is what the allowed function of MemberHomeView is asked
// to learn whether the member may be shown the owner's household plugin
// tiles (a guest may not). Like CameraGrant it is not an entity id.
const PluginTileGrant = "plugin-tiles:*"

// PluginNoteID is the node id of the note the gateway draws in place of a
// plugin's view that failed. The reason in it is the owner's to read.
const PluginNoteID = "plugin-note"

// SetOwnerHouseholdTiles names the plugin tiles of the owner's home screen
// that members are shown, replacing the last set. Members' homes are sent
// again when the set changed.
func (h *Hub) SetOwnerHouseholdTiles(ids []string) {
	next := map[string]bool{}
	for _, id := range ids {
		if IsPluginTile(id) {
			next[id] = true
		}
	}
	h.home.mu.Lock()
	defer h.home.mu.Unlock()
	same := len(next) == len(h.home.household)
	for id := range next {
		same = same && h.home.household[id]
	}
	h.home.household = next
	if !same && h.home.onShared != nil {
		h.home.onShared()
	}
}

// sharedLocked reports whether owner tile w is shared with members: by the
// config for a plugin's tile, by its flag for any other. Caller holds the
// home lock.
func (h *Hub) sharedLocked(w *Widget) bool {
	if w == nil {
		return false
	}
	if IsPluginTile(w.ID) {
		return h.home.household[w.ID]
	}
	return w.Shared
}

// drawnProps names the properties that are drawn. A nil value is plain
// data (a string, number or boolean, or arrays of them); a non-nil one is
// an object, or an array of objects, with these fields.
type drawnProps map[string]drawnProps

func drawn(names string, nested ...drawnProps) drawnProps {
	out := drawnProps{}
	for _, n := range strings.Fields(names) {
		out[n] = nil
	}
	for _, more := range nested {
		for k, v := range more {
			out[k] = v
		}
	}
	return out
}

var (
	drawnImage  = drawn("alt media media_type w h")
	drawnSource = drawnProps{"source": drawn("entity attribute")}
	// drawnAlways are taken from every node, beside its own.
	drawnAlways = drawn("tone span grow width height place slot")
)

// memberProps is what a member's copy of a plugin tile keeps of each node
// type. A type that is not here is left out of the copy (memberLeftOut) or,
// if it is not known at all, replaced by "Unavailable". Ids of rows, lanes
// and graph nodes are replaced by their positions.
var memberProps = map[string]drawnProps{
	"stack":    drawn("axis gap align pad wrap"),
	"grid":     drawn("columns min_cell gap"),
	"panel":    drawn("title subtitle"),
	"template": drawn("name"),
	"spacer":   drawn("size"),
	"divider":  {},
	"text":     drawn("value style size weight italic align lines"),
	"markdown": drawn("value"), // through plainMarkdown
	"image":    drawn("alt caption fit media media_type w h"),
	"metric":   drawn("label value unit delta trend icon size sig_digits", drawnSource),
	"forecast": {"days": drawn("label icon high low detail")},
	"icon":     drawn("name size label"),
	"gauge": drawn("label value min max unit style sig_digits", drawnSource,
		drawnProps{"center": drawn("value label")}),
	"progress": drawn("label value", drawnProps{"playhead": drawn("position_ms duration_ms playing as_of")}),
	"spark":    drawn("label values sig_digits", drawnSource),
	"chart": drawn("kind highlight axis legend title x_labels stacked", drawnProps{
		"series":    drawn("name values low high tone kind"),
		"reference": drawn("value label"),
		"limit":     drawn("value label"),
	}),
	"rings": drawn("size", drawnProps{"rings": drawn("label value goal unit tone")}),
	"spans": drawn("from to ticks", drawnProps{
		"lanes": drawn("id label tone"),
		"spans": drawn("lane from to"),
	}),
	"status_list": {"items": drawn("label state detail")},
	"checklist":   {"items": drawn("id label done detail")},
	"timeline":    {"events": drawn("time label detail tone")},
	"log":         {"lines": drawn("ts level text")},
	"table":       drawn("columns rows"),
	"kv":          {"pairs": drawn("k v tone icon")},
	"graph": {
		"nodes": drawn("id label group tone"),
		"edges": drawn("from to label tone"),
	},
	"path": drawn("width height", drawnProps{"shapes": drawn("d stroke fill line_width opacity")}),
	// A device or camera follows the member's own grants (ViewForMember).
	"entity":          drawn("entity label show icon style control sig_digits"),
	"camera":          drawn("camera label refresh_seconds"),
	"camera_wall":     drawn("lead refresh_seconds", drawnProps{"cameras": drawn("camera label")}),
	"camera_timeline": drawn("kinds", drawnProps{"cameras": drawn("camera label")}),
	"flapboard":       drawn("rows cols cells device caption"),
	"list": drawn("empty max_rows image_size", drawnProps{
		"items": drawn("id title title_style subtitle preview meta unread flagged badge icon tone "+
			"signifiers struck indent lead value value_detail", drawnProps{
			"image": drawnImage,
			"bar": drawn("label", drawnProps{
				"parts": drawn("value tone"),
				"marks": drawn("at tone"),
			}),
		}),
	}),
}

// memberLeftOut are the node types a member's copy never holds: controls
// of the plugin (not of home devices: an entity node stays), a page whose
// markup may hide anything, and the owner's house, which only the owner's
// own shared house tile opens (SharedHouses). A link is kept as its words
// (memberNode).
var memberLeftOut = map[string]bool{"action": true, "slider": true, "html": true, "link": true, "house": true}

// PluginViewForMember builds the household's copy of a scene a plugin drew
// for the owner: what is drawn and nothing behind it, then the same entity
// and camera rules as any shared tile (ViewForMember). The input is not
// changed.
func PluginViewForMember(root Node, allowed func(string) bool) Node {
	if root == nil {
		return nil
	}
	if id, _ := root["id"].(string); id == PluginNoteID {
		return unavailableNode()
	}
	clone, err := deepCloneNode(root)
	if err != nil {
		return unavailableNode()
	}
	out, ok := memberNode(clone, 0)
	if !ok {
		return unavailableNode()
	}
	return ViewForMember(out, allowed)
}

// memberNode copies the drawn part of n. ok is false for a node that is
// left out, and for a container left with none of its children.
func memberNode(n Node, depth int) (Node, bool) {
	typ, _ := n["type"].(string)
	if depth > 64 {
		return nil, false
	}
	if typ == "link" {
		return memberLink(n), true
	}
	if memberLeftOut[typ] {
		return nil, false
	}
	keep, known := memberProps[typ]
	if !known {
		return unavailableNode(), true
	}
	out := keepDrawn(n, keep)
	for k, v := range keepDrawn(n, drawnAlways) {
		out[k] = v
	}
	out["type"] = typ
	if kids, had := n["children"].([]interface{}); had && specs[typ].container {
		left := []interface{}{}
		for _, k := range kids {
			if child, ok := k.(map[string]interface{}); ok {
				if c, ok := memberNode(child, depth+1); ok {
					left = append(left, map[string]interface{}(c))
				}
			}
		}
		if len(kids) > 0 && len(left) == 0 {
			return nil, false
		}
		out["children"] = left
	}
	switch typ {
	case "image":
		if m, _ := out["media"].(string); m == "" {
			return nil, false
		}
	case "markdown":
		s, _ := out["value"].(string)
		out["value"] = plainMarkdown(s)
	case "list":
		numberRows(out["items"])
		for _, it := range asObjects(out["items"]) {
			if img, has := it["image"].(map[string]interface{}); has {
				if m, _ := img["media"].(string); m == "" {
					delete(it, "image")
				}
			}
		}
	case "checklist":
		numberRows(out["items"])
	case "spans":
		out["spans"] = renumber(out["lanes"], out["spans"], "lane")
	case "graph":
		if _, has := out["edges"]; has {
			out["edges"] = renumber(out["nodes"], out["edges"], "from", "to")
		} else {
			numberRows(out["nodes"])
		}
	}
	return out, true
}

// memberLink is a link's words without its address.
func memberLink(n Node) Node {
	label, _ := n["label"].(string)
	if d, _ := n["detail"].(string); d != "" {
		label += "\n" + d
	}
	out := keepDrawn(n, drawnAlways)
	out["type"], out["value"] = "text", label
	return out
}

func keepDrawn(obj map[string]interface{}, keep drawnProps) Node {
	out := Node{}
	for k, nested := range keep {
		v, has := obj[k]
		if !has {
			continue
		}
		if nested == nil {
			if plainData(v, 0) {
				out[k] = v
			}
			continue
		}
		switch t := v.(type) {
		case map[string]interface{}:
			out[k] = map[string]interface{}(keepDrawn(t, nested))
		case []interface{}:
			items := []interface{}{}
			for _, e := range t {
				if o, ok := e.(map[string]interface{}); ok {
					items = append(items, map[string]interface{}(keepDrawn(o, nested)))
				}
			}
			out[k] = items
		}
	}
	return out
}

// plainData reports whether v holds no object at any depth.
func plainData(v interface{}, depth int) bool {
	switch t := v.(type) {
	case map[string]interface{}:
		return false
	case []interface{}:
		for _, e := range t {
			if depth > 4 || !plainData(e, depth+1) {
				return false
			}
		}
	}
	return true
}

// numberRows replaces the id of each object in rows, which may be the
// plugin's own handle for what the row shows, with its position. It
// returns the new id of each old one.
func numberRows(rows interface{}) map[string]string {
	ids := map[string]string{}
	for i, r := range asObjects(rows) {
		old, _ := r["id"].(string)
		r["id"] = fmt.Sprintf("r%d", i+1)
		ids[old] = fmt.Sprintf("r%d", i+1)
	}
	return ids
}

// renumber is numberRows for rows other objects name in fields; those that
// name none are dropped.
func renumber(rows, refs interface{}, fields ...string) []interface{} {
	ids := numberRows(rows)
	out := []interface{}{}
	for _, r := range asObjects(refs) {
		ok := true
		for _, f := range fields {
			old, _ := r[f].(string)
			id, known := ids[old]
			r[f], ok = id, ok && known
		}
		if ok {
			out = append(out, r)
		}
	}
	return out
}
