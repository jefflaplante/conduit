package protocol

// CapabilityCamerasV1 is declared by clients that draw the built-in
// `camera` node: a snapshot fetched from GET /api/cameras/<id>/snapshot
// and a live view played from /api/cameras/<id>/live/index.m3u8. The
// gateway lists it in gateway_info.supports for owner connections when
// the camera relay is on (config `cameras`, a with_unifi build). The agent
// is told about camera nodes only while such a client is attached; a
// client that never declared it skips the node like any type it does not
// know.
const CapabilityCamerasV1 = "cameras.v1"
