package protocol

// CapabilitySurfaceMediaV1 is declared by clients that draw the media
// scene additions (surface/media_nodes.go): the `slider` node (they send
// surface_slider), a progress node's `playhead`, and an action's `icon`
// and round style. The gateway lists it in gateway_info.supports whenever
// the surface is on. A client that never declared it is sent a form made
// of nodes it knows (surface.LegacyMediaOp), on the canvas, on pinned
// widgets, on the home screen and in sheets alike.
const CapabilitySurfaceMediaV1 = "surface.media.v1"

// client -> gateway: the user let go of a slider; answered with a
// surface_ack or an error_response.
const TypeSurfaceSlider MessageType = "surface_slider"

// SurfaceSlider says the user set the slider NodeID of the plugin tile or
// sheet WidgetID to Value. It is sent once, when the user lets go, not
// while dragging. The gateway clamps the value to the slider's range,
// snaps it to its step and calls the slider's plugin tool with it; the
// answer is a SurfaceAck whose ActionID is the node id, or an
// ErrorResponse, both with RequestID echoed.
type SurfaceSlider struct {
	BaseMessage
	Scope     string   `json:"scope,omitempty"` // "home"
	RequestID string   `json:"request_id,omitempty"`
	WidgetID  string   `json:"widget_id"`
	NodeID    string   `json:"node_id"`
	Value     *float64 `json:"value"`
}
