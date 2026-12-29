package surface

import "fmt"

// The built-in "camera_wall" node: several of the owner's cameras as one
// mosaic, one of them large. The client fetches the camera list and the
// pictures from the gateway like the `camera` node's (camera_node.go), so
// the scene holds ids and captions only.
//
// The large picture is the camera with the latest detection
// (GET /api/cameras, last_detection), or the one `lead` pins. Which one
// that is changes without the scene changing.
//
// Clients that declared cameras.wall.v1 draw it. The others are sent a grid
// of `camera` nodes (LegacyCameraWallOp). A member needs the cameras
// switch, as for a `camera` node (shared_view.go).

// MaxWallCameras is how many cameras one wall names or shows.
const MaxWallCameras = 32

var cameraWallNodeSpec = nodeSpec{props: map[string]propSpec{
	// Left out: every camera, by name.
	"cameras": objects(false, map[string]propSpec{
		"camera": {kind: kindCamera, required: true},
		"label":  str(false),
	}),
	"lead":            {kind: kindCamera},
	"refresh_seconds": rng(false, CameraRefreshMin, CameraRefreshMax),
}}

// validateCameraWall checks what the property specs cannot: the number of
// cameras, that each is named once, and that the lead is one of them.
func validateCameraWall(n Node, path string) error {
	if err := validateCameraList(n, path); err != nil {
		return err
	}
	cams := asObjects(n["cameras"])
	lead, _ := n["lead"].(string)
	if lead == "" || len(cams) == 0 {
		return nil
	}
	for _, c := range cams {
		if id, _ := c["camera"].(string); id == lead {
			return nil
		}
	}
	return verr(path+".lead", "is not one of this node's cameras")
}

// validateCameraList checks a node's optional list of cameras.
func validateCameraList(n Node, path string) error {
	cams := asObjects(n["cameras"])
	if _, has := n["cameras"]; has && len(cams) == 0 {
		return verr(path+".cameras", "is empty; leave it out for every camera")
	}
	if len(cams) > MaxWallCameras {
		return verr(path+".cameras", "has %d cameras, limit is %d", len(cams), MaxWallCameras)
	}
	seen := map[string]bool{}
	for i, c := range cams {
		id, _ := c["camera"].(string)
		if seen[id] {
			return verr(fmt.Sprintf("%s.cameras[%d].camera", path, i), "names a camera that is listed already")
		}
		seen[id] = true
	}
	return nil
}

// WallCamera is one camera of a wall that names none, for the legacy form.
type WallCamera struct{ ID, Name string }

// LegacyCameraWallOp returns op as a client without cameras.wall.v1 is
// sent it: each wall is a grid of `camera` nodes, the lead first. all are
// the cameras of a wall that names none. It is op itself when it holds no
// wall; the stored scene is never changed.
func LegacyCameraWallOp(op *Op, all func() []WallCamera) *Op {
	return rewriteOp(op, isCameraWall, func(n Node) { legacyCameraWall(n, all) })
}

func isCameraWall(n Node) bool { t, _ := n["type"].(string); return t == "camera_wall" }

func legacyCameraWall(n Node, all func() []WallCamera) {
	if !isCameraWall(n) {
		return
	}
	lead, _ := n["lead"].(string)
	refresh, timed := n["refresh_seconds"]
	var kids []interface{}
	add := func(id, label string) {
		kid := map[string]interface{}{"type": "camera", "camera": id}
		if label != "" {
			kid["label"] = label
		}
		if timed {
			kid["refresh_seconds"] = refresh
		}
		if id == lead {
			kids = append([]interface{}{kid}, kids...)
		} else {
			kids = append(kids, kid)
		}
	}
	if cams := asObjects(n["cameras"]); len(cams) > 0 {
		for _, c := range cams {
			id, _ := c["camera"].(string)
			label, _ := c["label"].(string)
			add(id, label)
		}
	} else if all != nil {
		for i, c := range all() {
			if i == MaxWallCameras {
				break
			}
			add(c.ID, c.Name)
		}
	}
	for _, k := range []string{"cameras", "lead", "refresh_seconds"} {
		delete(n, k)
	}
	if len(kids) == 0 {
		n["type"], n["value"] = "text", "No cameras to show at the moment."
		return
	}
	n["type"], n["children"] = "grid", kids
	if len(kids) > 1 {
		n["columns"] = float64(2)
	}
}
