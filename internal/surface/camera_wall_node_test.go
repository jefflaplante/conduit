package surface

import (
	"strings"
	"testing"
)

func TestCameraWallValidation(t *testing.T) {
	for _, tc := range []struct{ name, node, err string }{
		{"every camera", `{"type":"camera_wall"}`, ""},
		{"a pinned lead of every camera", `{"type":"camera_wall","lead":"camA","refresh_seconds":15}`, ""},
		{"a list", `{"type":"camera_wall","cameras":[{"camera":"camA","label":"Front"},{"camera":"camB"}],"lead":"camB"}`, ""},
		{"an empty list", `{"type":"camera_wall","cameras":[]}`, "root.cameras"},
		{"twice the same", `{"type":"camera_wall","cameras":[{"camera":"camA"},{"camera":"camA"}]}`, "root.cameras[1].camera"},
		{"a name is not an id", `{"type":"camera_wall","cameras":[{"camera":"Front Door"}]}`, "root.cameras[0].camera"},
		{"a lead that is not there", `{"type":"camera_wall","cameras":[{"camera":"camA"}],"lead":"camB"}`, "root.lead"},
		{"too many", `{"type":"camera_wall","cameras":[` + strings.TrimSuffix(manyWallCameras(MaxWallCameras+1), ",") + `]}`, "root.cameras"},
		{"refresh too fast", `{"type":"camera_wall","refresh_seconds":1}`, "root.refresh_seconds"},
		{"leaf", `{"type":"camera_wall","children":[]}`, "root.children"},
	} {
		_, err := Validate(mustNode(t, tc.node), DefaultLimits())
		if (tc.err == "") != (err == nil) || (err != nil && !strings.HasPrefix(err.Error(), tc.err)) {
			t.Errorf("%s: err = %v, want one at %q", tc.name, err, tc.err)
		}
	}
	doc := Describe([]string{"camera_wall"}, "")
	for _, want := range []string{"camera*=camera id", "lead", "latest detection"} {
		if !strings.Contains(doc, want) {
			t.Errorf("describe camera_wall lacks %q:\n%s", want, doc)
		}
	}
}

func manyWallCameras(n int) string {
	var b strings.Builder
	for i := range n {
		b.WriteString(`{"camera":"cam` + strings.Repeat("x", i+1) + `"},`)
	}
	return b.String()
}

func TestLegacyCameraWall(t *testing.T) {
	all := func() []WallCamera { return []WallCamera{{"camA", "Front"}, {"camB", "Yard"}} }
	op := func(node string) *Op { return &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: mustNode(t, node)}} }
	text := func(o *Op) string {
		s := string(mustJSON(t, o.Canvas.Root))
		if _, err := Validate(mustNode(t, s), DefaultLimits()); err != nil {
			t.Errorf("the legacy form is not valid: %v\n%s", err, s)
		}
		return s
	}

	stored := op(`{"type":"stack","children":[{"type":"camera_wall","id":"w","lead":"camB","refresh_seconds":20}]}`)
	s := text(LegacyCameraWallOp(stored, all))
	if strings.Contains(s, "camera_wall") || !strings.Contains(s, `"type":"grid"`) || !strings.Contains(s, `"refresh_seconds":20`) ||
		strings.Index(s, "camB") > strings.Index(s, "camA") || !strings.Contains(s, `"label":"Yard"`) {
		t.Errorf("every camera = %s", s)
	}
	if !strings.Contains(string(mustJSON(t, stored.Canvas.Root)), "camera_wall") {
		t.Error("the stored scene was changed")
	}
	s = text(LegacyCameraWallOp(op(`{"type":"camera_wall","cameras":[{"camera":"camC","label":"Shed"}]}`), all))
	if !strings.Contains(s, "camC") || !strings.Contains(s, "Shed") || strings.Contains(s, "camA") {
		t.Errorf("a list = %s", s)
	}
	if s = text(LegacyCameraWallOp(op(`{"type":"camera_wall"}`), nil)); !strings.Contains(s, "No cameras") {
		t.Errorf("no list yet = %s", s)
	}
	plain := op(`{"type":"text","value":"x"}`)
	if LegacyCameraWallOp(plain, all) != plain {
		t.Error("a scene without a wall was copied")
	}
}

func TestViewForMemberHidesACameraWallWithoutTheSwitch(t *testing.T) {
	root := Node{"type": "camera_wall", "cameras": []interface{}{map[string]interface{}{"camera": "camSECRET01", "label": "Nursery"}}}
	s := string(mustJSON(t, ViewForMember(root, func(id string) bool { return id != CameraGrant })))
	if strings.Contains(s, "camSECRET01") || strings.Contains(s, "Nursery") || !strings.Contains(s, UnavailableText) {
		t.Fatalf("a member's view names a camera: %s", s)
	}
	if s = string(mustJSON(t, ViewForMember(root, func(id string) bool { return id == CameraGrant }))); !strings.Contains(s, "camSECRET01") {
		t.Fatalf("with the switch the wall is gone: %s", s)
	}
}
