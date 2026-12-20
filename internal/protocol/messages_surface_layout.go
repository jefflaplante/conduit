package protocol

// CapabilitySurfaceLayoutV1 is declared by clients that lay out home
// tiles with the gateway's size limits, page layouts and placement rules
// (docs/rich-client.md, "Tile sizes, page layouts and rules"): a home
// tile's `width`, `max_width`, `max_height`, `compact` and `overridden`,
// and a home page's `layout`. The gateway lists it in
// gateway_info.supports whenever the surface is on. A client that never
// declared it is sent none of those fields (surface.LegacyLayoutOp), so
// its frames are the ones it was sent before they existed.
const CapabilitySurfaceLayoutV1 = "surface.layout.v1"

// TypeSurfaceReset is sent by a layout client to drop the user's own
// placement of one home tile ("Reset to default") or of every tile on one
// page ("Reset page layout").
const TypeSurfaceReset MessageType = "surface_reset"

// SurfaceReset names exactly one of WidgetID and Page (a page id). Only
// owner home connections that declared surface.layout.v1 may send it. It
// is always answered: a widget.put for each tile that moved, or a home
// snapshot when nothing did; refusals are error frames with code
// invalid_request or forbidden.
type SurfaceReset struct {
	BaseMessage
	Scope    string `json:"scope,omitempty"` // "home"
	WidgetID string `json:"widget_id,omitempty"`
	Page     string `json:"page,omitempty"`
}
