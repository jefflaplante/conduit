package protocol

// CapabilitySurfaceCompactV1 is declared by clients that draw the compact
// scene additions (surface/compact_nodes.go): an action's `style: "link"`;
// a round action's `size: "s"` with `on` as a ring and `fill`; a picture
// button's `size: "s"` and `badge`; a row's `wrap`; a text's `lines`; a
// list's `image_size`; and a slider's `width`. The gateway lists it in
// gateway_info.supports whenever the surface is on, and in a plugin's view
// request. A client that never declared it is sent the nearest thing it
// draws (surface.LegacyCompactOp), on the canvas, on pinned widgets, on
// the home screen and in sheets alike.
const CapabilitySurfaceCompactV1 = "surface.compact.v1"
