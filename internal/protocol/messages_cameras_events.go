package protocol

import "conduit/internal/camera/detections"

// CapabilityCamerasEventsV1 is declared by clients that draw the built-in
// `camera_timeline` node (surface/camera_timeline_node.go) and want each
// detection as it comes (camera_event). The gateway lists it in
// gateway_info.supports while it stores detections, for the owner's
// connections and for a member's with the recordings switch. A client that
// never declared it is sent a line of text in place of the node.
const CapabilityCamerasEventsV1 = "cameras.events.v1"

// TypeCameraEvent carries one detection that is new or changed, or that the
// gateway began or stopped listening for them.
const TypeCameraEvent MessageType = "camera_event"

// CameraEvent is camera_event: Detection or Listening is set.
type CameraEvent struct {
	BaseMessage
	Detection *detections.Detection `json:"detection,omitempty"`
	Listening *bool                 `json:"listening,omitempty"`
}
