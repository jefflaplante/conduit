package surface

// ViewForMember returns a copy of root for a household member's screen:
// every entity node whose entity allowed refuses, and every metric, gauge
// or spark whose `source` names such an entity, becomes an "unavailable"
// text node with nothing of the original but its template slot (no node
// id, label, entity id, value or area: the owner's node ids and labels may
// name the device, and a value written by a refresh is its state). An
// action node loses its `mqtt` binding (owner infrastructure; members
// never publish). A camera node stays only when allowed(CameraGrant).
// A node type an owner's client declared becomes
// unavailable too: a member's client draws built-in types only. A nil allowed refuses every entity. The input is not
// changed; a scene that cannot be copied becomes one unavailable node.
func ViewForMember(root Node, allowed func(entity string) bool) Node {
	if root == nil {
		return nil
	}
	clone, err := deepCloneNode(root)
	if err != nil {
		return unavailableNode()
	}
	if out, ok := filterForMember(clone, allowed, 0).(map[string]interface{}); ok {
		return out
	}
	return unavailableNode()
}

// CameraGrant is what ViewForMember asks its allowed function to learn
// whether the member may see camera nodes. It is not an entity id (those
// hold no colon), so a test of entity grants refuses it.
const CameraGrant = "camera:*"

// RecordingsGrant is the same for camera_timeline nodes: what the cameras
// detected is behind a switch of its own.
const RecordingsGrant = "camera:recordings"

// UnavailableText is what a member sees in place of a device they were
// not granted.
const UnavailableText = "Unavailable"

func unavailableNode() Node {
	return Node{"type": "text", "value": UnavailableText, "style": "caption"}
}

// filterForMember walks every nested object and array (not only
// "children"), so no binding escapes by nesting.
func filterForMember(v interface{}, allowed func(string) bool, depth int) interface{} {
	if depth > 64 {
		return nil
	}
	switch t := v.(type) {
	case map[string]interface{}:
		typ, _ := t["type"].(string)
		if _, builtin := specs[typ]; typ != "" && !builtin {
			// A node type one of the owner's clients declared: members'
			// clients draw the built-in vocabulary only.
			return unavailableNode()
		}
		switch typ {
		case "entity":
			id, _ := t["entity"].(string)
			if allowed == nil || !allowed(id) {
				return unavailableNode()
			}
		case "camera", "camera_wall":
			// Cameras are security devices: shown only to a member the
			// owner gave the cameras switch, which allowed answers for
			// CameraGrant. No entity or area grant covers one.
			if allowed == nil || !allowed(CameraGrant) {
				return unavailableNode()
			}
		case "camera_timeline":
			if allowed == nil || !allowed(CameraGrant) || !allowed(RecordingsGrant) {
				return unavailableNode()
			}
		case "action":
			delete(t, "mqtt")
		}
		if _, isSource := t["source"]; isSource && typ != "" {
			id, _, ok := sourceOf(t)
			if !ok || allowed == nil || !allowed(id) {
				return unavailableNode()
			}
		}
		for k, child := range t {
			switch child.(type) {
			case map[string]interface{}, []interface{}:
				t[k] = filterForMember(child, allowed, depth+1)
			}
		}
		return t
	case []interface{}:
		for i, child := range t {
			t[i] = filterForMember(child, allowed, depth+1)
		}
		return t
	}
	return v
}
