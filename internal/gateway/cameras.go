package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"conduit/internal/camera"
	"conduit/internal/config"
	"conduit/internal/tools/types"
)

// Cameras for rich clients (docs/rich-client.md "Cameras"). The gateway
// relays a UniFi Protect console's cameras (internal/camera): clients ask
// these routes with their device token and never talk to the NVR.
//
//	GET /api/cameras                       the camera list
//	GET /api/cameras/<id>/snapshot         a fresh JPEG (cached about 2 s)
//	GET /api/cameras/<id>/live/index.m3u8  live fMP4 HLS, started on demand
//
// Owner tokens only: cameras are security devices, so member and
// automation tokens are refused whatever a member's home grants say.

// camerasOffReason says why g.cameras is nil; "" while it runs.
func camerasOffReason(cfg *config.Config) string {
	switch {
	case cfg == nil || !cfg.Cameras.Enabled:
		return "cameras are off (config cameras.enabled)"
	case !camera.Available:
		return camera.ErrNotBuilt.Error()
	}
	return ""
}

// initCameras builds the relay when config `cameras` is enabled. An error
// only leaves the feature off: nothing else depends on it.
func (g *Gateway) initCameras(cfg *config.Config) {
	if !cfg.Cameras.Enabled {
		return
	}
	if !camera.Available {
		g.logger.Warn("cameras: enabled in the config, but this binary was built without the with_unifi tag; cameras stay off")
		return
	}
	c := cfg.Cameras
	svc, err := camera.New(camera.Options{
		URL:           c.URL,
		APIKey:        c.APIKey,
		InsecureTLS:   c.InsecureTLS,
		CAFile:        c.CAFile,
		Quality:       c.Quality,
		MaxStreams:    c.MaxStreams,
		IdleTimeout:   time.Duration(c.IdleTimeoutSeconds) * time.Second,
		SnapshotCache: time.Duration(c.SnapshotCacheSeconds) * time.Second,
		Logger:        g.logger,
	})
	if err != nil {
		g.logger.Error("cameras: not started", "error", err)
		return
	}
	if c.InsecureTLS {
		g.logger.Warn("cameras: certificate verification for the NVR is off (cameras.insecure_tls)")
	}
	g.cameras = svc
	g.logger.Info("cameras: relay ready", "quality", svc.Quality(), "max_streams", svc.MaxStreams())
}

// stopCameras ends every live relay. Called from stopAll after the HTTP
// server has shut down, so no request is waiting on one.
func (g *Gateway) stopCameras() {
	if g.cameras != nil {
		g.cameras.Close()
	}
}

// handleCameras serves the three camera routes. It sits behind ownerOnly.
func (g *Gateway) handleCameras(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	svc := g.cameras
	if svc == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "cameras are not available on this gateway")
		return
	}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/cameras"), "/"), "/")
	switch {
	case len(parts) == 1 && parts[0] == "":
		list, err := svc.Cameras(r.Context())
		if err != nil {
			g.cameraError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"cameras": list})
	case len(parts) == 2 && parts[1] == "snapshot":
		data, err := svc.Snapshot(r.Context(), parts[0])
		if err != nil {
			g.cameraError(w, r, err)
			return
		}
		h := w.Header()
		h.Set("Content-Type", "image/jpeg")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Length", fmt.Sprint(len(data)))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	case len(parts) == 3 && parts[1] == "live" && parts[2] != "":
		// A playlist request may wait for the stream's first segment: that
		// stays well inside the server's write timeout.
		svc.ServeLive(w, r, parts[0])
	default:
		writeJSONError(w, http.StatusNotFound, "not found")
	}
}

// cameraError maps a relay error to a status and one of the relay's own
// sentences: the NVR's address never reaches a client.
func (g *Gateway) cameraError(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusBadGateway
	switch {
	case errors.Is(err, camera.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, camera.ErrOffline):
		status = http.StatusConflict
	case errors.Is(err, camera.ErrBusy), errors.Is(err, camera.ErrClosed):
		status = http.StatusServiceUnavailable
	case errors.Is(err, context.Canceled):
		return // the client went away
	default:
		g.logger.Warn("cameras: request failed", "path", r.URL.Path, "error", err)
	}
	writeJSONError(w, status, camera.PublicError(err))
}

// CamerasCapable reports whether the client declared cameras.v1 and is an
// owner's surface client, while the relay is on.
func (c *Client) CamerasCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cameras
}

func (c *Client) setCamerasCapable(v bool) {
	c.mu.Lock()
	c.cameras = v
	c.mu.Unlock()
}

func (g *Gateway) helloCameras(client *Client, declared bool) {
	client.setCamerasCapable(declared && client.Owner && client.SurfaceCapable() && g.cameras != nil)
}

// camerasOffered: gateway_info.supports lists cameras.v1 for this client.
func (g *Gateway) camerasOffered(client *Client) bool {
	return client.Owner && g.surface != nil && g.cameras != nil
}

// The gateway is the tools' types.CameraService.

// CameraStatus implements types.CameraService.
func (g *Gateway) CameraStatus() types.CameraStatus {
	if g.cameras == nil {
		reason := camerasOffReason(g.config)
		if reason == "" {
			reason = "the camera relay did not start (see the gateway log)"
		}
		return types.CameraStatus{Reason: reason}
	}
	return types.CameraStatus{Enabled: true, ActiveStreams: g.cameras.ActiveStreams()}
}

// CameraList implements types.CameraService.
func (g *Gateway) CameraList(ctx context.Context) ([]types.CameraInfo, error) {
	if g.cameras == nil {
		return nil, errors.New(g.CameraStatus().Reason)
	}
	list, err := g.cameras.Cameras(ctx)
	if err != nil {
		return nil, errors.New(camera.PublicError(err))
	}
	out := make([]types.CameraInfo, 0, len(list))
	for _, c := range list {
		out = append(out, types.CameraInfo{ID: c.ID, Name: c.Name, State: c.State, Online: c.Online})
	}
	return out, nil
}

// CameraFind implements types.CameraService.
func (g *Gateway) CameraFind(ctx context.Context, ref string) (types.CameraInfo, error) {
	if g.cameras == nil {
		return types.CameraInfo{}, errors.New(g.CameraStatus().Reason)
	}
	c, err := g.cameras.Find(ctx, ref)
	if err != nil {
		return types.CameraInfo{}, errors.New(camera.PublicError(err))
	}
	return types.CameraInfo{ID: c.ID, Name: c.Name, State: c.State, Online: c.Online}, nil
}

// CameraClientAttached implements types.CameraService.
func (g *Gateway) CameraClientAttached(sessionKey string) bool {
	if g.ws == nil || sessionKey == "" {
		return false
	}
	g.ws.ClientMu.RLock()
	defer g.ws.ClientMu.RUnlock()
	for _, c := range g.ws.Clients {
		if c.CamerasCapable() && c.Watches(sessionKey) {
			return true
		}
	}
	return false
}
