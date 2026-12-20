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
