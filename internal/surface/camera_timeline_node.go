package surface

import (
	"fmt"
	"slices"
)

// The built-in "camera_timeline" node: what the cameras detected over a
// day, one lane per camera. The client fetches the detections and their
// stills from the gateway (GET /api/cameras/detections) and is told new
// ones over its connection, so the scene holds ids and captions only.
//
// Clients that declared cameras.events.v1 draw it. The others are sent a
// line of text (LegacyCameraTimelineOp). A member needs the recordings
// switch on top of the cameras one (shared_view.go).

// DetectionKinds are the kinds of detection a timeline can be narrowed to.
var DetectionKinds = []string{"person", "vehicle", "animal", "package"}

var cameraTimelineNodeSpec = nodeSpec{props: map[string]propSpec{
	// Left out: every camera, by name.
	"cameras": objects(false, map[string]propSpec{
		"camera": {kind: kindCamera, required: true},
		"label":  str(false),
	}),
	// Left out: every kind.
	"kinds": {kind: kindStrings},
}}

// validateCameraTimeline checks what the property specs cannot.
func validateCameraTimeline(n Node, path string) error {
	if err := validateCameraList(n, path); err != nil {
		return err
	}
	kinds, has := n["kinds"].([]interface{})
	if has && len(kinds) == 0 {
		return verr(path+".kinds", "is empty; leave it out for every kind")
	}
	seen := map[string]bool{}
	for i, k := range kinds {
		s, _ := k.(string)
		if !slices.Contains(DetectionKinds, s) || seen[s] {
			return verr(fmt.Sprintf("%s.kinds[%d]", path, i), "must be one of %v, each once", DetectionKinds)
		}
		seen[s] = true
	}
	return nil
}

// LegacyCameraTimelineOp returns op as a client without cameras.events.v1
// is sent it: each timeline is a line of text. It is op itself when it
// holds none; the stored scene is never changed.
func LegacyCameraTimelineOp(op *Op) *Op {
	is := func(n Node) bool { t, _ := n["type"].(string); return t == "camera_timeline" }
	return rewriteOp(op, is, func(n Node) {
		if !is(n) {
			return
		}
		delete(n, "cameras")
		delete(n, "kinds")
		n["type"], n["value"], n["style"] = "text", "The cameras' timeline needs a newer version of this app.", "caption"
	})
}
