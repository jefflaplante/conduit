package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"conduit/internal/camera"
	"conduit/internal/config"
	"conduit/internal/hoststat"
	"conduit/internal/members"
	"conduit/internal/middleware"
	"conduit/internal/monitoring"
	"conduit/internal/principal"
	"conduit/internal/tools/types"
)

// Cameras for rich clients (docs/rich-client.md "Cameras"). The gateway
// relays a UniFi Protect console's cameras (internal/camera): clients ask
// these routes with their device token and never talk to the NVR.
//
//	GET /api/cameras                       the camera list
//	GET /api/cameras/<id>/snapshot         the current JPEG (stale=1: or the last
//	                                       good one; width=320|640|1280: smaller)
//	GET /api/cameras/<id>/live/index.m3u8  live fMP4 HLS, started on demand
//	GET /api/cameras/detections            what they recognized (camera_detections.go)
//	GET /api/cameras/detections/<n>/still  a picture of one
//
// Owner tokens, and the tokens of household members the owner gave the
// cameras switch (`conduit member set <name> --cameras on`; never a
// guest). Cameras are security devices: automation tokens are refused, and
// so is a member without the switch whatever their home grants say. The
// switch is read from the registry on every request, so turning it off, or
// disabling the member, refuses their next still and the next file of a
// live view they have open.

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
		Username:      c.Username,
		Password:      c.Password,
		InsecureTLS:   c.InsecureTLS,
		CAFile:        c.CAFile,
		Quality:       c.Quality,
		MaxStreams:    c.MaxStreams,
		IdleTimeout:   time.Duration(c.IdleTimeoutSeconds) * time.Second,
		SnapshotCache: time.Duration(c.SnapshotCacheSeconds) * time.Second,
		NoAudio:       c.NoAudio,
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
	g.initDetections(cfg)
	svc.WatchDetections()
	g.initFootage()
	g.logger.Info("cameras: relay ready", "quality", svc.Quality(), "max_streams", svc.MaxStreams())
}

// stopCameras ends every live relay. Called from stopAll after the HTTP
// server has shut down, so no request is waiting on one.
func (g *Gateway) stopCameras() {
	if g.cameras != nil {
		g.cameras.Close()
		if g.detections != nil {
			g.detections.Close() // after the feed: its last words are written
		}
	}
}

// camerasGate lets through the tokens that may see cameras (see the top of
// this file) and marks a member's request, so it leaves the owner a live
// stream (camera.WithReserve).
func (g *Gateway) camerasGate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// No auth info means the auth middleware was told to skip this
		// path: cameras are never public, so that is refused too.
		info := middleware.GetAuthInfo(r.Context())
		if info == nil {
			writeJSONError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		p := httpPrincipal(info)
		switch {
		case p.IsOwner():
		case p.IsMember() && isDetections(r.URL.Path) && !g.memberRecordingsOn(p):
			g.auditMember(members.Event{Event: members.EventCamera, Principal: p.ID, Channel: "http",
				Action: "detections", Reason: "off"})
			writeJSONError(w, http.StatusForbidden, "recordings are not available to this token")
			return
		case p.IsMember() && isFootage(r.URL.Path) && !g.memberRecordingsOn(p):
			g.auditFootage(r, p, "off")
			writeJSONError(w, http.StatusForbidden, "recordings are not available to this token")
			return
		case p.IsMember() && g.memberCamerasOn(p):
			if isFootage(r.URL.Path) {
				g.auditFootage(r, p, "ok")
			}
			if isDetections(r.URL.Path) && r.URL.Path == detectionsPath && r.URL.Query().Get("before") == "" {
				g.auditMember(members.Event{Event: members.EventCamera, Principal: p.ID, Channel: "http",
					Action: "detections", Reason: "ok"})
			}
			if isLivePlaylist(r.URL.Path) {
				g.auditMember(members.Event{Event: members.EventCamera, Principal: p.ID, Channel: "http",
					Action: "live", Item: cameraIDOf(r.URL.Path), Reason: "ok"})
			}
			r = r.WithContext(camera.WithReserve(r.Context(), memberStreamReserve))
		default:
			if p.IsMember() {
				g.auditMember(members.Event{Event: members.EventCamera, Principal: p.ID, Channel: "http",
					Action: cameraAction(r.URL.Path), Item: cameraIDOf(r.URL.Path), Reason: "off"})
			}
			writeJSONError(w, http.StatusForbidden, "cameras are not available to this token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// memberStreamReserve is how many live streams members leave free for the
// owner: a member cannot start the last one (unless the cap is one).
const memberStreamReserve = 1

// memberCamerasOn reports whether member p may see cameras now: active in
// the registry, not a guest, with the cameras switch on.
func (g *Gateway) memberCamerasOn(p principal.Principal) bool {
	if !p.IsMember() || g.members == nil {
		return false
	}
	m, err := g.members.Check(p.ID)
	return err == nil && m.CamerasOn()
}

func cameraParts(path string) []string {
	return strings.Split(strings.Trim(strings.TrimPrefix(path, "/api/cameras"), "/"), "/")
}

// cameraIDOf is the camera a route names ("" for the list, or for an id
// that is not one: the audit log holds no text a member chose).
func cameraIDOf(path string) string {
	if parts := cameraParts(path); camera.ValidID(parts[0]) && !isDetections(path) && path != footagePath {
		return parts[0]
	}
	return ""
}

// isLivePlaylist reports whether path opens a live view: the player asks
// for index.m3u8 once, then for the media playlist and its segments.
func isLivePlaylist(path string) bool {
	_, file, ok := liveParts(cameraParts(path))
	return ok && file == "index.m3u8"
}

// liveParts splits <id>/live/<file> and <id>/live/<quality>/<file>.
// quality is "" in the first form: the configured one.
func liveParts(parts []string) (quality, file string, ok bool) {
	switch {
	case len(parts) == 3 && parts[1] == "live":
		file = parts[2]
	case len(parts) == 4 && parts[1] == "live" && slices.Contains(camera.Qualities, parts[2]):
		quality, file = parts[2], parts[3]
	}
	return quality, file, file != ""
}

func cameraAction(path string) string {
	parts := cameraParts(path)
	if _, _, ok := liveParts(parts); ok {
		return "live"
	}
	switch {
	case len(parts) == 2 && parts[1] == "snapshot":
		return "snapshot"
	}
	return "list"
}

// handleCameras serves the three camera routes. It sits behind camerasGate.
func (g *Gateway) handleCameras(w http.ResponseWriter, r *http.Request) {
	if isFootage(r.URL.Path) {
		g.handleFootage(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	svc := g.cameras
	if svc == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "cameras are not available on this gateway")
		return
	}
	parts := cameraParts(r.URL.Path)
	quality, _, live := liveParts(parts)
	switch {
	case isDetections(r.URL.Path):
		g.handleDetections(w, r, parts[1:])
	case len(parts) == 1 && parts[0] == "":
		ask := svc.LastCameras
		if !staleOK(r) {
			ask = func(ctx context.Context) ([]camera.Camera, camera.Console, error) {
				list, err := svc.Cameras(ctx)
				return list, camera.Console{OK: true}, err
			}
		}
		list, console, err := ask(r.Context())
		if err != nil {
			g.cameraError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"cameras": list, "console": console})
	case len(parts) == 2 && parts[1] == "snapshot":
		start := time.Now()
		width, _ := strconv.Atoi(r.URL.Query().Get("width"))
		p, err := svc.Picture(r.Context(), parts[0], camera.PictureOptions{AnyAge: staleOK(r), Width: width, Sharp: r.URL.Query().Get("quality") == "high"})
		data := p.Data
		monitoring.Perf().CameraSnapshotDuration.At(monitoring.OutcomeOf(err)).ObserveSince(start)
		if err != nil {
			g.cameraError(w, r, err)
			return
		}
		h := w.Header()
		h.Set("Content-Type", "image/jpeg")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Length", fmt.Sprint(len(data)))
		h.Set(cameraStateHeader, p.State.String())
		h.Set(cameraTakenHeader, strconv.FormatInt(p.At.UnixMilli(), 10))
		h.Set(cameraAgeHeader, strconv.FormatInt(max(0, time.Since(p.At).Milliseconds()), 10))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	case live:
		// A playlist request may wait for the stream's first segment: that
		// stays well inside the server's write timeout.
		svc.ServeLive(w, r, parts[0], quality)
	default:
		writeJSONError(w, http.StatusNotFound, "not found")
	}
}

// The headers of a snapshot. A client that asks with stale=1 is given the
// last good picture however old it is, and reads here how old that is and
// why there is no newer one.
const (
	cameraStateHeader = "X-Camera-State"       // "ok", "offline" or a cause; also on an error
	cameraTakenHeader = "X-Camera-Captured-At" // Unix milliseconds
	cameraAgeHeader   = "X-Camera-Age"         // milliseconds, for a client whose clock differs
)

// staleOK reports whether the client said that it shows a picture's age
// (or a console that does not answer), so the last one is better than an
// error.
func staleOK(r *http.Request) bool { return r.URL.Query().Get("stale") == "1" }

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
	w.Header().Set(cameraStateHeader, camera.CauseOf(err).String())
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

// camerasOffered: gateway_info.supports lists cameras.v1 for this client:
// the owner's, and a member's while their cameras switch is on (the member
// watcher sends gateway_info again when that changes, ws_members_watch.go).
func (g *Gateway) camerasOffered(client *Client) bool {
	if g.surface == nil || g.cameras == nil {
		return false
	}
	return client.Owner || g.memberCamerasOn(client.TurnPrincipal())
}

// camerasCheck is the cameras' line in GET /api/status: counts and ages,
// never a name.
func (g *Gateway) camerasCheck() (hoststat.Check, bool) {
	if g.config == nil || (!g.config.Cameras.Enabled && g.cameras == nil) {
		return hoststat.Check{}, false
	}
	c := hoststat.Check{Name: "cameras", State: hoststat.OK}
	if g.cameras == nil {
		c.State, c.Detail = hoststat.Warn, g.CameraStatus().Reason
		return c, true
	}
	st := g.cameras.Stats()
	if !st.Asked {
		c.Detail = "not asked yet"
		return c, true
	}
	notes := []string{fmt.Sprintf("%d online, %d offline", st.Cameras-st.Offline, st.Offline)}
	if !st.Console.OK {
		c.State = hoststat.Warn
		since := time.Since(time.UnixMilli(st.Console.Since)).Round(time.Second)
		notes = append(notes, fmt.Sprintf("the camera system does not answer for %s (%s)", since, st.Console.Cause))
	}
	if st.Watched > 0 {
		notes = append(notes, fmt.Sprintf("%d watched, oldest picture %s", st.Watched, st.Oldest.Round(time.Second)))
	}
	if st.Late > 0 {
		c.State = hoststat.Warn
		notes = append(notes, fmt.Sprintf("%d without a new picture", st.Late))
	}
	if st.Rate > 0 {
		notes = append(notes, fmt.Sprintf("at most %.1f requests/s", st.Rate))
	}
	if !st.Events {
		notes = append(notes, "detections not connected")
	}
	if g.detections != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if t, err := g.detections.Totals(ctx); err == nil {
			notes = append(notes, fmt.Sprintf("%d detections kept, %d stills (%d MB)", t.Detections, t.Stills, t.Bytes>>20))
		}
	}
	if f := g.footage(); f != nil {
		switch state := f.State(); state {
		case "ok":
			notes = append(notes, fmt.Sprintf("recorded video on, %d playing", f.Playing()))
		case "refused":
			c.State = hoststat.Warn
			notes = append(notes, "recorded video: the camera system refuses the sign-in of the user (cameras.username, cameras.password)")
		case "no_right":
			c.State = hoststat.Warn
			notes = append(notes, "recorded video: the user is let in, but has no right to see the cameras (its role in the camera system)")
		case "unreadable":
			c.State = hoststat.Warn
			notes = append(notes, "recorded video: the camera system answers in a new way (conduit cameras probe shows which part)")
		default:
			c.State = hoststat.Warn
			notes = append(notes, "recorded video: no answer")
		}
	}
	c.Detail = strings.Join(notes, "; ")
	return c, true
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
