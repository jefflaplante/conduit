package surface

import (
	"encoding/json"
	"errors"
	"fmt"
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
			return verr(path, "is not a field of this view; fields are: %s", fieldIDs(fields))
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
