package surface

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// Data for saved views: merging the values a show or a tile patch carries
// into the field nodes of a scene, and rendering fields for the agent.

// FieldList renders fields for a tool result or a prompt:
// "power (metric: kW now), flow (gauge)".
func FieldList(fields []Field) string {
	if len(fields) == 0 {
		return "none"
	}
	parts := make([]string, len(fields))
	for i, f := range fields {
		inner := f.Type
		if f.Note != "" {
			inner += ": " + f.Note
		}
		parts[i] = f.ID + " (" + inner + ")"
	}
	return strings.Join(parts, ", ")
}

func fieldIDs(fields []Field) string {
	if len(fields) == 0 {
		return "none"
	}
	ids := make([]string, len(fields))
	for i, f := range fields {
		ids[i] = f.ID
	}
	return strings.Join(ids, ", ")
}

// mergeData merges data into the field nodes of scenes, in place: for
// each field id, its props replace the node's props of the same name and a
// null removes one. A node keeps its id and type. scenes must be copies.
// An unknown field id is an error that lists the fields.
func mergeData(scenes map[string]Node, fields []Field, data map[string]interface{}, paged bool) error {
	known := map[string]bool{}
	for _, f := range fields {
		known[f.ID] = true
	}
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, id := range keys {
		path := "data." + id
		if !known[id] {
			return verr(path, "is not a field; fields are: %s", fieldIDs(fields))
		}
		props, ok := data[id].(map[string]interface{})
		if !ok {
			return verr(path, "must be an object of the node's props to change, e.g. {\"value\": \"42\"}")
		}
		node, err := fieldNode(scenes, id, paged)
		if err != nil {
			return verr(path, "%v", err)
		}
		pkeys := make([]string, 0, len(props))
		for k := range props {
			pkeys = append(pkeys, k)
		}
		sort.Strings(pkeys)
		for _, k := range pkeys {
			if k == "id" || k == "type" {
				return verr(path+"."+k, "cannot be changed by data: a field keeps its id and type")
			}
			if props[k] == nil {
				delete(node, k)
				continue
			}
			node[k] = props[k]
		}
	}
	return nil
}

// checkMerged validates each node data changed on its own, so a value
// the schema refuses is reported against its field ("data.flow.value")
// rather than a path inside the scene.
func checkMerged(scenes map[string]Node, data map[string]interface{}, paged bool, lim Limits) error {
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, id := range keys {
		node, err := fieldNode(scenes, id, paged)
		if err != nil {
			return verr("data."+id, "%v", err)
		}
		if _, err := Validate(node, lim); err != nil {
			var ve *ValidationError
			if errors.As(err, &ve) {
				return verr("data."+id+strings.TrimPrefix(ve.Path, "root"), "%s", ve.Msg)
			}
			return verr("data."+id, "%v", err)
		}
	}
	return nil
}

// DataArg reads show/patch data as tool arguments carry it: an object of
// field id to props, or the same as JSON text. nil means no data.
func DataArg(raw interface{}) (map[string]interface{}, error) {
	switch v := raw.(type) {
	case nil:
		return nil, nil
	case map[string]interface{}:
		if len(v) == 0 {
			return nil, nil
		}
		return v, nil
	case string:
		if strings.TrimSpace(v) == "" {
			return nil, nil
		}
		var out map[string]interface{}
		if err := json.Unmarshal([]byte(v), &out); err != nil {
			return nil, fmt.Errorf("data is a string but not a JSON object: %v", err)
		}
		return out, nil
	}
	return nil, fmt.Errorf("data must be an object of field id to props")
}

// sameFields reports whether two field lists are equal.
func sameFields(a, b []Field) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// resolveTouched imports the pictures of the nodes data changed, and only
// those: an image the data gave a new `path` or `url` (its old source and
// stored media are dropped first), the entries of an html node whose
// `images` the data replaced, and any picture under a changed node that
// has no media yet. A picture that already carries media is left as it
// is, so a data update never fetches the view's other pictures again and
// a picture elsewhere that can no longer be fetched cannot fail it. With
// own (a member's scene) a stored picture under a changed node is looked up
// as the caller's own, so data cannot name one somebody else stored.
func (h *Hub) resolveTouched(ctx context.Context, scenes map[string]Node, data map[string]interface{}, paged, own bool) error {
	if len(data) == 0 {
		return nil
	}
	h.mu.RLock()
	importer := h.images
	h.mu.RUnlock()
	keys := make([]string, 0, len(data))
	for k := range data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	count := 0
	for _, id := range keys {
		node, err := fieldNode(scenes, id, paged)
		if err != nil {
			return verr("data."+id, "%v", err)
		}
		props, _ := data[id].(map[string]interface{})
		_, newPath := props["path"]
		_, newURL := props["url"]
		_, newImages := props["images"]
		typ, _ := node["type"].(string)
		if typ == "image" && (newPath || newURL) {
			for _, k := range []string{"media", "media_type", "w", "h"} {
				delete(node, k)
			}
			if !newURL {
				delete(node, "url")
			}
			if !newPath {
				delete(node, "path")
			}
		}
		err = walkImages(node, 0, func(img Node) error {
			force := (typ == "html" && newImages) || (typ == "image" && (newPath || newURL) && sameNode(img, node))
			if media, _ := img["media"].(string); media != "" && !force {
				if own && importer != nil {
					only := Node{"type": "image", "media": media}
					return resolveImage(ctx, importer, only)
				}
				return nil
			}
			count++
			if count > maxImagesPerScene {
				return verr("data", "more than %d images to import", maxImagesPerScene)
			}
			if importer == nil {
				return errors.New("images are not available: this gateway has no media store")
			}
			return resolveImage(ctx, importer, img)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// sameNode reports whether a and b are the same map.
func sameNode(a, b Node) bool {
	return reflect.ValueOf(a).Pointer() == reflect.ValueOf(b).Pointer()
}
