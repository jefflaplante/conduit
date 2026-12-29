package house

import "strings"

// A camera of the console the gateway relays (internal/camera) is placed
// like a device, under an id of its own: no home entity's id holds a colon,
// so it is never taken for one, a Home Assistant camera.* included.
const cameraPrefix = "camera:"

// CameraEntity is the id a camera is placed under.
func CameraEntity(id string) string { return cameraPrefix + id }

// CameraOf is the camera placed under entity; ok is false for a home
// entity.
func CameraOf(entity string) (id string, ok bool) { return strings.CutPrefix(entity, cameraPrefix) }
