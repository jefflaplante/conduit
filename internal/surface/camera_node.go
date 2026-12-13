package surface

import "regexp"

// The built-in "camera" node: one of the owner's cameras, by id. The
// client draws the camera's current picture, fetched from the gateway
// (GET /api/cameras/<id>/snapshot) and refreshed while the node is on
// screen, and opens the live view on a tap. The gateway relays both
// (gateway/cameras.go); nothing about the camera travels in the scene but
// its id, so a scene never holds a picture or an address.
//
// Only clients that declared cameras.v1 draw it; others skip it like any
// node type they do not know. Cameras are security devices: the routes
// take owner tokens, and a member's only while the owner's cameras switch
// for them is on; without it the member is shown "Unavailable" in the
// node's place (shared_view.go).

// Camera node refresh bounds, in seconds.
const (
	CameraRefreshMin = 2
	CameraRefreshMax = 3600
)

var cameraIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ValidCameraID reports whether s has the shape of a camera id.
func ValidCameraID(s string) bool { return cameraIDPattern.MatchString(s) }

// cameraNodeSpec is the built-in "camera" node (listed in specs).
var cameraNodeSpec = nodeSpec{props: map[string]propSpec{
	"camera":          {kind: kindCamera, required: true},
	"label":           str(false),
	"refresh_seconds": rng(false, CameraRefreshMin, CameraRefreshMax),
}}

// validateCameraRef checks a camera node's "camera" property: an id, never
// a name or an address.
func validateCameraRef(val interface{}, path string) error {
	s, ok := val.(string)
	if !ok || !ValidCameraID(s) {
		return verr(path, "must be a camera id (letters, digits, _ and -, at most 64 characters); the UniFi tool's cameras action lists them")
	}
	return nil
}
