package surface

import (
	"strings"
	"testing"
)

func TestCameraTimelineValidation(t *testing.T) {
	for _, tc := range []struct{ name, node, err string }{
		{"every camera", `{"type":"camera_timeline"}`, ""},
		{"narrowed", `{"type":"camera_timeline","cameras":[{"camera":"camA","label":"Front"}],"kinds":["person","package"]}`, ""},
		{"no cameras", `{"type":"camera_timeline","cameras":[]}`, "root.cameras"},
		{"twice the same", `{"type":"camera_timeline","cameras":[{"camera":"camA"},{"camera":"camA"}]}`, "root.cameras[1].camera"},
		{"no kinds", `{"type":"camera_timeline","kinds":[]}`, "root.kinds"},
		{"not a kind", `{"type":"camera_timeline","kinds":["person","ghost"]}`, "root.kinds[1]"},
		{"a kind twice", `{"type":"camera_timeline","kinds":["person","person"]}`, "root.kinds[1]"},
	} {
		_, err := Validate(mustNode(t, tc.node), DefaultLimits())
		if (tc.err == "") != (err == nil) || (err != nil && !strings.HasPrefix(err.Error(), tc.err)) {
			t.Errorf("%s: err = %v, want one at %q", tc.name, err, tc.err)
		}
	}
}

func TestLegacyCameraTimeline(t *testing.T) {
	op := &Op{Op: OpCanvasSet, Canvas: &Canvas{Root: mustNode(t, `{"type":"stack","children":[{"type":"camera_timeline","id":"t","cameras":[{"camera":"camA"}],"kinds":["person"]}]}`)}}
	s := string(mustJSON(t, LegacyCameraTimelineOp(op).Canvas.Root))
	if _, err := Validate(mustNode(t, s), DefaultLimits()); err != nil || strings.Contains(s, "camA") || !strings.Contains(s, "newer version") {
		t.Fatalf("legacy form %s: %v", s, err)
	}
	if !strings.Contains(string(mustJSON(t, op.Canvas.Root)), "camera_timeline") {
		t.Error("the stored scene was changed")
	}
}

// The cameras switch alone does not show a member the timeline.
func TestViewForMemberTimelineNeedsRecordings(t *testing.T) {
	view := func(grants ...string) string {
		root := Node{"type": "camera_timeline", "cameras": []interface{}{map[string]interface{}{"camera": "camSECRET01"}}}
		return string(mustJSON(t, ViewForMember(root, func(id string) bool {
			for _, g := range grants {
				if g == id {
					return true
				}
			}
			return false
		})))
	}
	if s := view(CameraGrant); strings.Contains(s, "camSECRET01") || !strings.Contains(s, UnavailableText) {
		t.Fatalf("shown with the cameras switch alone: %s", s)
	}
	if s := view(CameraGrant, RecordingsGrant); !strings.Contains(s, "camSECRET01") {
		t.Fatalf("hidden with both switches: %s", s)
	}
}
