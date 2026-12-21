package protocol

// CapabilitySurfaceBarsV1 is declared by clients that draw the bar
// additions (surface/bars_nodes.go): a list item's `bar`, a chart's
// `stacked` and its `limit` line. The gateway lists it in
// gateway_info.supports whenever the surface is on, and in a plugin's view
// request. A client that never declared it is sent the scene without them
// (surface.LegacyBarsOp).
const CapabilitySurfaceBarsV1 = "surface.bars.v1"
