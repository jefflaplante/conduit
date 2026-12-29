package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"conduit/internal/camera"
	"conduit/internal/camera/detections"
	"conduit/internal/members"
	"conduit/internal/middleware"
	"conduit/internal/principal"
)

// Recorded video (camera/footage.go): what the console kept, for whoever may
// look back, the owner and members with the recordings switch. It needs a
// local user of the console (cameras.username); without one these routes
// answer 503 and cameras.footage.v1 is not offered.
//
//	GET    /api/cameras/footage                         from when on there is video
//	POST   /api/cameras/<id>/footage/play               starts a stream
//	GET    /api/cameras/<id>/footage/play/<session>/<file>
//	DELETE /api/cameras/<id>/footage/play/<session>     ends it
//	GET    /api/cameras/<id>/footage/still?at=          a picture of the past
//	GET    /api/cameras/<id>/footage/clip?from=&to=     a file to keep

const (
	footagePath = "/api/cameras/footage"
	// clipDeadline is how long making and sending a clip may take.
	clipDeadline = 15 * time.Minute
)

// isFootage reports whether path is about recorded video.
func isFootage(path string) bool {
	parts := cameraParts(path)
	return path == footagePath || (len(parts) >= 2 && parts[1] == "footage")
}

func (g *Gateway) footage() *camera.Footage {
	if g.cameras == nil {
		return nil
	}
	return g.cameras.Footage()
}

// initFootage ties recorded video to the stored detections.
func (g *Gateway) initFootage() {
	f, rec := g.footage(), g.detections
	if f == nil || rec == nil {
		return
	}
	f.Next = func(ctx context.Context, id string, after time.Time) time.Time {
		at, err := rec.NextStart(ctx, id, after.UnixMilli())
		if err != nil || at == 0 {
			return time.Time{}
		}
		return time.UnixMilli(at)
	}
	if rec.Dir() != "" {
		f.StripRoot = rec.Dir()
	}
	f.Backfill(rec)
}

// fetchThumbnail is detections.Options.Fetch.
func fetchThumbnail(f *camera.Footage) func(context.Context, string) ([]byte, error) {
	if f == nil {
		return nil
	}
	return func(ctx context.Context, event string) ([]byte, error) {
		data, err := f.Thumbnail(ctx, event)
		if errors.Is(err, camera.ErrNoFootage) {
			return nil, detections.ErrNotFound
		}
		return data, err
	}
}

// footageOffered: gateway_info.supports lists cameras.footage.v1.
func (g *Gateway) footageOffered(client *Client) bool {
	return g.footage() != nil && g.detectionsOffered(client)
}

// footageAction names a request for the audit log, "" for one that is part
// of another (a stream's files, the stills while somebody scrubs).
func footageAction(r *http.Request) string {
	parts := cameraParts(r.URL.Path)
	switch {
	case r.Method == http.MethodPost && len(parts) == 3 && parts[2] == "play":
		return "play"
	case r.Method == http.MethodGet && len(parts) == 3 && parts[2] == "clip":
		return "clip"
	}
	return ""
}

func (g *Gateway) handleFootage(w http.ResponseWriter, r *http.Request) {
	f := g.footage()
	if f == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "recorded video is not set up on this gateway")
		return
	}
	info := middleware.GetAuthInfo(r.Context())
	if info == nil {
		writeJSONError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	who := httpPrincipal(info)
	parts := cameraParts(r.URL.Path)
	read := r.Method == http.MethodGet || r.Method == http.MethodHead
	if len(parts) == 1 { // footagePath
		if !read {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		g.listFootage(w, r, f)
		return
	}
	id, rest := parts[0], parts[2:]
	if !camera.ValidID(id) {
		writeJSONError(w, http.StatusNotFound, "not found")
		return
	}
	switch {
	case len(rest) == 1 && rest[0] == "play" && r.Method == http.MethodPost:
		g.playFootage(w, r, f, who, id)
	case len(rest) == 2 && rest[0] == "play" && r.Method == http.MethodDelete:
		f.Stop(id, rest[1])
		w.WriteHeader(http.StatusNoContent)
	case len(rest) == 3 && rest[0] == "play" && read:
		f.ServePlayback(w, r, id, rest[1], rest[2])
	case len(rest) == 1 && rest[0] == "still" && read:
		g.footageStill(w, r, f, who, id)
	case len(rest) == 1 && rest[0] == "clip" && r.Method == http.MethodGet:
		g.footageClip(w, r, f, id)
	case len(rest) == 1 && slices.Contains([]string{"play", "still", "clip"}, rest[0]):
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	default:
		writeJSONError(w, http.StatusNotFound, "not found")
	}
}

// footageList is the answer of GET /api/cameras/footage. Times are Unix
// milliseconds.
type footageList struct {
	// State is "ok", or why there is no recorded video now: "refused",
	// "no_answer" or "unreadable".
	State   string                  `json:"state"`
	Cameras []camera.RecordedCamera `json:"cameras"`
	Now     int64                   `json:"now"`
	MaxClip int64                   `json:"max_clip_ms"`
	// Strip is how far apart the pictures of still?strip=1 are.
	Strip int64 `json:"strip_ms"`
}

func (g *Gateway) listFootage(w http.ResponseWriter, r *http.Request, f *camera.Footage) {
	list, err := f.Cameras(r.Context())
	if errors.Is(err, context.Canceled) {
		return
	}
	out := footageList{State: f.State(), Cameras: list, Now: time.Now().UnixMilli(), MaxClip: camera.MaxClip.Milliseconds(), Strip: camera.StripStep.Milliseconds()}
	if err != nil && out.State == "ok" {
		out.State = "no_answer"
	}
	if out.Cameras == nil {
		out.Cameras = []camera.RecordedCamera{}
	}
	writeJSON(w, http.StatusOK, out)
}

// viewerName keeps the names clients give themselves apart by who they are.
func viewerName(who principal.Principal, name string) string {
	if !camera.ValidID(name) {
		return ""
	}
	return who.ID + "/" + name
}

func (g *Gateway) playFootage(w http.ResponseWriter, r *http.Request, f *camera.Footage, who principal.Principal, id string) {
	var ask struct {
		At      int64  `json:"at"`
		Quality string `json:"quality"`
		Client  string `json:"client"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&ask); err != nil || ask.At <= 0 {
		writeJSONError(w, http.StatusBadRequest, "at must be a time in Unix milliseconds")
		return
	}
	if ask.Quality != "" && !slices.Contains(camera.Qualities, ask.Quality) {
		writeJSONError(w, http.StatusBadRequest, "quality must be one of "+strings.Join(camera.Qualities, ", "))
		return
	}
	opt := camera.PlayOptions{At: time.UnixMilli(ask.At), Quality: ask.Quality, Client: viewerName(who, ask.Client)}
	if !who.IsOwner() {
		opt.Reserve = memberStreamReserve
	}
	info, err := f.Play(r.Context(), id, opt)
	if err != nil {
		g.footageError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, info)
}

func (g *Gateway) footageStill(w http.ResponseWriter, r *http.Request, f *camera.Footage, who principal.Principal, id string) {
	q := r.URL.Query()
	at, err := strconv.ParseInt(q.Get("at"), 10, 64)
	if err != nil || at <= 0 {
		writeJSONError(w, http.StatusBadRequest, "at must be a time in Unix milliseconds")
		return
	}
	width, _ := strconv.Atoi(q.Get("width"))
	var data []byte
	var taken time.Time
	if q.Get("strip") == "1" {
		data, taken, err = f.StripStill(r.Context(), id, time.UnixMilli(at))
	} else {
		data, taken, err = f.Still(r.Context(), id, time.UnixMilli(at), width, viewerName(who, q.Get("client")))
	}
	if err != nil {
		g.footageError(w, r, err)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "image/jpeg")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	h.Set(cameraTakenHeader, strconv.FormatInt(taken.UnixMilli(), 10))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(data)
	}
}

func (g *Gateway) footageClip(w http.ResponseWriter, r *http.Request, f *camera.Footage, id string) {
	q := r.URL.Query()
	from, err1 := strconv.ParseInt(q.Get("from"), 10, 64)
	to, err2 := strconv.ParseInt(q.Get("to"), 10, 64)
	quality := q.Get("quality")
	if quality == "" {
		quality = "high"
	}
	if err1 != nil || err2 != nil || from <= 0 || to <= from || to-from > camera.MaxClip.Milliseconds() || !slices.Contains(camera.Qualities, quality) {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("from and to must be times in Unix milliseconds, at most %d minutes apart", int(camera.MaxClip.Minutes())))
		return
	}
	// Longer than the server gives an answer.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(clipDeadline))
	clip, err := f.Clip(r.Context(), id, quality, time.UnixMilli(from), time.UnixMilli(to))
	if err != nil {
		g.footageError(w, r, err)
		return
	}
	defer clip.Close()
	h := w.Header()
	h.Set("Content-Type", "video/mp4")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Disposition", `attachment; filename="clip.mp4"`)
	h.Set(cameraTakenHeader, strconv.FormatInt(clip.Start.UnixMilli(), 10))
	w.WriteHeader(http.StatusOK)
	if err := clip.Write(w); err != nil && r.Context().Err() == nil {
		g.logger.Warn("cameras: a clip was not sent", "error", err)
		panic(http.ErrAbortHandler) // the client must not take it for whole
	}
}

func (g *Gateway) footageError(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusBadGateway
	switch {
	case errors.Is(err, camera.ErrNoFootage), errors.Is(err, camera.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, camera.ErrTooRecent):
		status = http.StatusTooEarly
	case errors.Is(err, camera.ErrSuperseded):
		status = http.StatusConflict
	case errors.Is(err, camera.ErrBusy), errors.Is(err, camera.ErrClosed), errors.Is(err, camera.ErrFootageRefused), errors.Is(err, camera.ErrFootageNoRight):
		status = http.StatusServiceUnavailable
	case errors.Is(err, camera.ErrFootageDenied):
		status = http.StatusForbidden
	case r.Context().Err() != nil:
		return // the client went away
	default:
		g.logger.Warn("cameras: no recorded video for a request", "error", err)
	}
	writeJSONError(w, status, camera.PublicFootageError(err))
}

// auditFootage records a member's request for recorded video.
func (g *Gateway) auditFootage(r *http.Request, p principal.Principal, reason string) {
	action := footageAction(r)
	if action == "" {
		if reason == "ok" {
			return
		}
		action = "footage"
	}
	g.auditMember(members.Event{Event: members.EventCamera, Principal: p.ID, Channel: "http",
		Action: action, Item: cameraIDOf(r.URL.Path), Reason: reason})
}
