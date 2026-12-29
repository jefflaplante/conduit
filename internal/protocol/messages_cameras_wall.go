package protocol

// CapabilityCamerasWallV1 is declared by clients that draw the built-in
// `camera_wall` node (surface/camera_wall_node.go): several cameras in one
// mosaic with a large lead picture. The gateway lists it in
// gateway_info.supports wherever it lists cameras.v1. A client that never
// declared it is sent a grid of `camera` nodes in its place
// (surface.LegacyCameraWallOp).
const CapabilityCamerasWallV1 = "cameras.wall.v1"
