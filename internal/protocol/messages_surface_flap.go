package protocol

// CapabilitySurfaceFlapV1 is declared by clients that draw the built-in
// `flapboard` node (surface/flapboard_node.go): a split-flap board drawn
// from character codes, whose cells flip to their new characters when
// they change. The gateway lists it in gateway_info.supports whenever the
// surface is on. A client that never declared it is sent each flapboard
// as monospaced text instead (surface.LegacyFlapOp), on the canvas, on
// pinned widgets and on the home screen alike.
const CapabilitySurfaceFlapV1 = "surface.flap.v1"
