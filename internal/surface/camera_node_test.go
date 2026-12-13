package surface

import (
	"strings"
	"testing"
)

func TestCameraNodeValidation(t *testing.T) {
	for _, tc := range []struct {
		name, node, err string
	}{
		{"minimal", `{"type":"camera","camera":"cam0000000000000000000001"}`, ""},
		{"all props", `{"type":"camera","id":"c1","span":2,"camera":"cam-1_a","label":"Front Door","refresh_seconds":5}`, ""},
		{"slowest refresh", `{"type":"camera","camera":"a","refresh_seconds":3600}`, ""},
		{"missing camera", `{"type":"camera","label":"x"}`, "root.camera"},
		{"a name is not an id", `{"type":"camera","camera":"Front Door"}`, "root.camera"},
		{"an address is not an id", `{"type":"camera","camera":"rtsps://nvr.example.com/x"}`, "root.camera"},
		{"path traversal", `{"type":"camera","camera":"../snapshot"}`, "root.camera"},
		{"too long", `{"type":"camera","camera":"` + strings.Repeat("a", 65) + `"}`, "root.camera"},
		{"empty", `{"type":"camera","camera":""}`, "root.camera"},
		{"not a string", `{"type":"camera","camera":7}`, "root.camera"},
		{"refresh too fast", `{"type":"camera","camera":"a","refresh_seconds":1}`, "root.refresh_seconds"},
		{"refresh too slow", `{"type":"camera","camera":"a","refresh_seconds":3601}`, "root.refresh_seconds"},
		{"leaf", `{"type":"camera","camera":"a","children":[]}`, "root.children"},
		{"no picture in the scene", `{"type":"camera","camera":"a","url":"https://example.com/x.jpg"}`, "root.url"},
	} {
		_, err := Validate(mustNode(t, tc.node), DefaultLimits())
		switch {
		case tc.err == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.err != "" && (err == nil || !strings.HasPrefix(err.Error(), tc.err)):
			t.Errorf("%s: err = %v, want one at %s", tc.name, err, tc.err)
		}
	}
}

func TestCameraNodeIsBuiltInAndDescribed(t *testing.T) {
	if !strings.Contains(SchemaIndexBuiltin(), "- camera:") {
		t.Fatal("camera is missing from the built-in schema index")
	}
	doc := Describe([]string{"camera"}, "")
	for _, want := range []string{"camera*=camera id", "refresh_seconds", "live view"} {
		if !strings.Contains(doc, want) {
			t.Errorf("describe camera lacks %q:\n%s", want, doc)
		}
	}
}

// A camera is a security device: a member sees one only with the cameras
// switch (CameraGrant), never because of an entity or area grant.
func TestViewForMemberHidesCamerasWithoutTheSwitch(t *testing.T) {
	root := Node{"type": "stack", "children": []interface{}{
		map[string]interface{}{"type": "camera", "camera": "camSECRET01", "label": "Nursery"},
		map[string]interface{}{"type": "text", "value": "kept"},
	}}
	entitiesOnly := func(id string) bool { return id != CameraGrant }
	for name, allowed := range map[string]func(string) bool{"no grants": nil, "every entity granted": entitiesOnly} {
		s := string(mustJSON(t, ViewForMember(root, allowed)))
		if strings.Contains(s, "camSECRET01") || strings.Contains(s, "Nursery") || strings.Contains(s, `"camera"`) {
			t.Fatalf("%s: a member's view names a camera: %s", name, s)
		}
		if !strings.Contains(s, UnavailableText) || !strings.Contains(s, "kept") {
			t.Fatalf("%s: view = %s, want the camera replaced and the rest kept", name, s)
		}
	}
	s := string(mustJSON(t, ViewForMember(root, func(id string) bool { return id == CameraGrant })))
	if !strings.Contains(s, "camSECRET01") || !strings.Contains(s, "Nursery") {
		t.Fatalf("with the cameras switch the camera node is gone: %s", s)
	}
}
