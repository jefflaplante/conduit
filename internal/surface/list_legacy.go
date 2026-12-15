package surface

import (
	"encoding/json"
	"strings"
)

// Lists for a client that does not know the journal additions
// (list_gestures.go, list_input.go): one that declared surface.list.v1 but
// not surface.list.v2, or draws lists read-only. Such a client ignores the
// properties it does not know, so most of a journal's list reaches it
// unharmed. Two things would not:
//
//   - an icon name it has no artwork for. Each journal icon becomes the
//     nearest of the icons every list client has, or is left out;
//   - an action that needs something the client cannot send: a choice
//     (`options`) or typed text (`input`). It is taken off the sides of
//     the rows, so the client never offers a swipe the gateway would
//     refuse.
//
// The stored tile is never changed: the client is sent a copy.

// legacyIcons maps a journal icon to the icon an older client draws for
// it; "" leaves the icon out.
var legacyIcons = map[string]string{
	"bujo-task":        "",
	"bujo-done":        "check",
	"bujo-migrated":    "reply",
	"bujo-scheduled":   "clock",
	"bujo-struck":      "trash",
	"bujo-event":       "",
	"bujo-note":        "",
	"bujo-priority":    "flag",
	"bujo-inspiration": "star",
	"bujo-explore":     "eye",
}

const journalIconPrefix = "bujo-"

// LegacyListOp returns op as a client without surface.list.v2 is sent it.
// It is op itself when nothing in it needs changing.
func LegacyListOp(op *Op) *Op {
	if op == nil {
		return nil
	}
	changed := false
	out := *op
	if op.Widget != nil {
		if w := legacyWidget(op.Widget); w != op.Widget {
			out.Widget, changed = w, true
		}
	}
	if len(op.Widgets) > 0 {
		ws := make([]*Widget, len(op.Widgets))
		for i, w := range op.Widgets {
			ws[i] = legacyWidget(w)
			if ws[i] != w {
				changed = true
			}
		}
		out.Widgets = ws
	}
	if !changed {
		return op
	}
	return &out
}

func legacyWidget(w *Widget) *Widget {
	if w == nil || w.Root == nil || !needsLegacy(w.Root, 0) {
		return w
	}
	raw, err := json.Marshal(w.Root)
	if err != nil {
		return w
	}
	var root Node
	if err := json.Unmarshal(raw, &root); err != nil {
		return w
	}
	legacyNode(root, 0)
	c := *w
	c.Root = root
	return &c
}

// needsLegacy reports whether a list under n uses a journal icon, or an
// action that asks for a choice or for text.
func needsLegacy(n Node, depth int) bool {
	if n == nil || depth > 64 {
		return false
	}
	if t, _ := n["type"].(string); t == "list" {
		for _, raw := range asObjects(n["actions"]) {
			if _, has := raw["options"]; has {
				return true
			}
			if _, has := raw["input"]; has {
				return true
			}
			for _, k := range []string{"icon", "alt_icon", "pending_icon"} {
				if s, _ := raw[k].(string); strings.HasPrefix(s, journalIconPrefix) {
					return true
				}
			}
		}
		for _, it := range asObjects(n["items"]) {
			if s, _ := it["icon"].(string); strings.HasPrefix(s, journalIconPrefix) {
				return true
			}
		}
	}
	for _, child := range asObjects(n["children"]) {
		if needsLegacy(child, depth+1) {
			return true
		}
	}
	return false
}

func asObjects(v interface{}) []map[string]interface{} {
	arr, _ := v.([]interface{})
	out := make([]map[string]interface{}, 0, len(arr))
	for _, x := range arr {
		if obj, ok := x.(map[string]interface{}); ok {
			out = append(out, obj)
		}
	}
	return out
}

// legacyNode rewrites the lists under n in place (n is a private copy).
func legacyNode(n Node, depth int) {
	if n == nil || depth > 64 {
		return
	}
	if t, _ := n["type"].(string); t == "list" {
		legacyList(n)
	}
	for _, child := range asObjects(n["children"]) {
		legacyNode(child, depth+1)
	}
}

func legacyIcon(obj map[string]interface{}, key string) {
	s, _ := obj[key].(string)
	if !strings.HasPrefix(s, journalIconPrefix) {
		return
	}
	if to := legacyIcons[s]; to != "" {
		obj[key] = to
	} else {
		delete(obj, key)
	}
}

func legacyList(list Node) {
	// The sides as they are before anything is taken away: a list that
	// names none has its first actions on the trailing side.
	sides := map[string][]string{"leading": listSide(list, "leading"), "trailing": listSide(list, "trailing")}
	needs := map[string]bool{} // actions the client cannot run
	for _, a := range asObjects(list["actions"]) {
		id, _ := a["id"].(string)
		_, options := a["options"]
		_, input := a["input"]
		if options || input {
			needs[id] = true
		}
		for _, k := range []string{"icon", "alt_icon", "pending_icon"} {
			legacyIcon(a, k)
		}
	}
	without := func(ids []string) []interface{} {
		out := []interface{}{}
		for _, id := range ids {
			if !needs[id] {
				out = append(out, id)
			}
		}
		return out
	}
	if len(needs) > 0 {
		for side, ids := range sides {
			list[side] = without(ids)
		}
	}
	for _, it := range asObjects(list["items"]) {
		legacyIcon(it, "icon")
		if len(needs) == 0 {
			continue
		}
		for _, side := range []string{"leading", "trailing"} {
			if ids, ok := stringsOf(it[side]); ok {
				it[side] = without(ids)
			}
		}
	}
}
