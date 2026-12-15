package protocol

// CapabilitySurfaceFlapV1 is declared by clients that draw the built-in
// `flapboard` node (surface/flapboard_node.go): a split-flap board drawn
// from character codes, whose cells flip to their new characters when
// they change. Such a client also knows a board's `compose` (it sends
// surface_board_action) and an action's `form` (it sends `form` with a
// surface_item_action and a surface_event). The gateway lists it in gateway_info.supports whenever the
// surface is on. A client that never declared it is sent each flapboard
// as monospaced text instead (surface.LegacyFlapOp), on the canvas, on
// pinned widgets and on the home screen alike.
const CapabilitySurfaceFlapV1 = "surface.flap.v1"

// client -> gateway: the user pressed a button under a board's compose
// field; answered with a surface_item_result.
const TypeSurfaceBoardAction MessageType = "surface_board_action"

// SurfaceBoardAction says the user pressed Action under the compose field
// of the flapboard NodeID on the plugin tile WidgetID
// (surface/flapboard_compose.go). Text is what the field held, with real
// line breaks between its lines, and Align the alignment chosen. Form is
// the values of the action's form, by field name, for an action that has
// one. OpID is minted and resent like a row action's. Always answered with
// a SurfaceItemResult; how the action then stands is the item state of the
// row "_compose" of that node.
type SurfaceBoardAction struct {
	BaseMessage
	Scope    string            `json:"scope,omitempty"` // "home"
	WidgetID string            `json:"widget_id"`
	NodeID   string            `json:"node_id"`
	Action   string            `json:"action"`
	Text     string            `json:"text,omitempty"`
	Align    string            `json:"align,omitempty"`
	Form     map[string]string `json:"form,omitempty"`
	OpID     string            `json:"op_id"`
}
