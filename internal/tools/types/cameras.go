package types

import "context"

// CameraInfo is one camera as a tool sees it.
type CameraInfo struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	State  string `json:"state"`
	Online bool   `json:"online"`
}

// CameraStatus is the camera relay's state for a tool's SelfTest.
type CameraStatus struct {
	// Enabled: the relay is running. When false, Reason says why (off in
	// the config, built without with_unifi, failed to start).
	Enabled       bool
	Reason        string
	ActiveStreams int
}

// CameraService is the gateway's camera relay (internal/camera) as tools
// see it: which cameras exist, and whether a client that can draw them is
// watching. Nil unless config `cameras` is enabled. Errors are safe to
// show: they never carry the NVR's address.
type CameraService interface {
	CameraStatus() CameraStatus
	CameraList(ctx context.Context) ([]CameraInfo, error)
	// CameraFind resolves a camera by id or by name (case ignored).
	CameraFind(ctx context.Context, ref string) (CameraInfo, error)
	// CameraClientAttached reports whether a client that declared
	// cameras.v1 has the session open.
	CameraClientAttached(sessionKey string) bool
}
