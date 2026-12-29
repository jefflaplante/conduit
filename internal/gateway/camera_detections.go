package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"conduit/internal/camera"
	"conduit/internal/camera/detections"
	"conduit/internal/config"
	"conduit/internal/datadir"
	"conduit/internal/housekeeping"
	"conduit/internal/principal"
	"conduit/internal/protocol"
	"conduit/internal/sandbox"
)

// What the cameras recognized (docs/rich-client.md "Detections"): stored
// from the console's event feed (internal/camera/detections), served to
// the owner and to the members the owner gave the recordings switch, and
// sent to their open apps as it comes.
//
//	GET /api/cameras/detections?from=&to=&camera=a,b&kind=person&limit=&before=
//	GET /api/cameras/detections/<n>/still?width=320|640|1280

const (
	detectionsPath = "/api/cameras/detections"
	// detectionsSpan is the period asked for without a from.
	detectionsSpan = 24 * time.Hour
	// maxDetectionCameras bounds the cameras one request names.
	maxDetectionCameras = 64
)

// initDetections starts storing. An error only leaves the history off.
func (g *Gateway) initDetections(cfg *config.Config) {
	c := cfg.Cameras
	db := g.gatewayDB()
	if c.NoDetections || db == nil {
		return
	}
	opt := detections.Options{
		DB: db, Days: c.DetectionDays, StillBytes: int64(c.StillsMB) << 20, Take: g.cameras.Still, Logger: g.logger,
		Fetch:     fetchThumbnail(g.footage()),
		Changed:   func(d detections.Detection) { g.sendCameraEvent(&protocol.CameraEvent{Detection: &d}) },
		Listening: func(on bool) { g.sendCameraEvent(&protocol.CameraEvent{Listening: &on}) },
	}
	if !c.NoStills {
		dd, err := datadir.New(cfg.DataDir)
		if err != nil {
			g.logger.Warn("cameras: no stills of detections", "error", err)
		} else {
			opt.Dir = filepath.Join(dd.Root(), detections.DirName)
			// The agent, which may be answering a member, reads no stills.
			sandbox.DenyTree(opt.Dir)
		}
	}
	rec, err := detections.Start(context.Background(), opt)
	if err != nil {
		g.logger.Error("cameras: detections are not stored", "error", err)
		return
	}
	if err := g.cameras.Record(context.Background(), rec); err != nil {
		g.logger.Warn("cameras: the last detections were not read", "error", err)
	}
	g.detections = rec
}

func isDetections(path string) bool {
	return path == detectionsPath || strings.HasPrefix(path, detectionsPath+"/")
}

// memberRecordingsOn reports whether member p may look back now: the
// cameras switch and the recordings one, read on every request.
func (g *Gateway) memberRecordingsOn(p principal.Principal) bool {
	if !p.IsMember() || g.members == nil {
		return false
	}
	m, err := g.members.Check(p.ID)
	return err == nil && m.RecordingsOn()
}

// handleDetections serves the routes under detectionsPath; rest is what
// follows it. It sits behind camerasGate.
func (g *Gateway) handleDetections(w http.ResponseWriter, r *http.Request, rest []string) {
	rec := g.detections
	if rec == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "detections are not stored on this gateway")
		return
	}
	switch {
	case len(rest) == 0:
		g.listDetections(w, r, rec)
	case len(rest) == 2 && rest[1] == "still":
		id, err := strconv.ParseInt(rest[0], 10, 64)
		if err != nil {
			writeJSONError(w, http.StatusNotFound, "not found")
			return
		}
		data, err := rec.Still(r.Context(), id)
		switch {
		case errors.Is(err, detections.ErrNotFound):
			writeJSONError(w, http.StatusNotFound, "there is no picture of this detection")
			return
		case errors.Is(err, camera.ErrFootageRefused), errors.Is(err, camera.ErrFootageNoRight), errors.Is(err, camera.ErrFootageDenied), errors.Is(err, camera.ErrUpstream):
			g.footageError(w, r, err)
			return
		case err != nil:
			g.detectionsError(w, r, err)
			return
		}
		width, _ := strconv.Atoi(r.URL.Query().Get("width"))
		data = g.cameras.Shrink(data, width)
		h := w.Header()
		h.Set("Content-Type", "image/jpeg")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", "no-store")
		h.Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_, _ = w.Write(data)
		}
	default:
		writeJSONError(w, http.StatusNotFound, "not found")
	}
}

func (g *Gateway) detectionsError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	g.logger.Warn("cameras: detections not read", "path", r.URL.Path, "error", err)
	writeJSONError(w, http.StatusInternalServerError, "the detections could not be read")
}

// detectionsPage is the answer of GET /api/cameras/detections. Times are
// Unix milliseconds.
type detectionsPage struct {
	detections.Page
	// Watched are the periods in [From, To) in which the gateway was
	// listening. Outside them it does not know what happened.
	Watched   []detections.Span `json:"watched"`
	Listening bool              `json:"listening"`
	From      int64             `json:"from"`
	To        int64             `json:"to"`
	Now       int64             `json:"now"`
	Days      int               `json:"days"` // how long detections are kept
}

func (g *Gateway) listDetections(w http.ResponseWriter, r *http.Request, rec *detections.Recorder) {
	q, err := detectionsQuery(r, time.Now())
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	page, err := rec.List(r.Context(), q)
	if errors.Is(err, detections.ErrCursor) {
		writeJSONError(w, http.StatusBadRequest, "before is not one of this list's")
		return
	}
	if err != nil {
		g.detectionsError(w, r, err)
		return
	}
	watched, err := rec.Watched(r.Context(), q.From, q.To)
	if err != nil {
		g.detectionsError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, detectionsPage{Page: page, Watched: watched, Listening: rec.IsListening(),
		From: q.From, To: q.To, Now: time.Now().UnixMilli(), Days: rec.Days()})
}

func detectionsQuery(r *http.Request, now time.Time) (detections.Query, error) {
	v := r.URL.Query()
	q := detections.Query{Before: v.Get("before"), To: now.Add(time.Minute).UnixMilli()}
	for _, f := range []struct {
		name string
		into *int64
	}{{"from", &q.From}, {"to", &q.To}} {
		if s := v.Get(f.name); s != "" {
			n, err := strconv.ParseInt(s, 10, 64)
			if err != nil || n <= 0 {
				return q, fmt.Errorf("%s must be a time in Unix milliseconds", f.name)
			}
			*f.into = n
		}
	}
	if q.From == 0 {
		q.From = q.To - detectionsSpan.Milliseconds()
	}
	if q.From >= q.To {
		return q, errors.New("from must be before to")
	}
	for _, id := range listParam(v.Get("camera")) {
		if !camera.ValidID(id) || len(q.Cameras) == maxDetectionCameras {
			return q, errors.New("camera must be camera ids, separated by commas")
		}
		q.Cameras = append(q.Cameras, id)
	}
	for _, k := range listParam(v.Get("kind")) {
		if detections.KindOf(k) != k {
			return q, fmt.Errorf("kind must be of %s", strings.Join(detections.Kinds, ", "))
		}
		q.Kinds = append(q.Kinds, k)
	}
	if s := v.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > detections.MaxLimit {
			return q, fmt.Errorf("limit must be between 1 and %d", detections.MaxLimit)
		}
		q.Limit = n
	}
	return q, nil
}

func listParam(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

// CameraEventsDeclared reports whether the client declared
// cameras.events.v1.
func (c *Client) CameraEventsDeclared() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cameraEvents
}

func (c *Client) setCameraEvents(v bool) {
	c.mu.Lock()
	c.cameraEvents = v
	c.mu.Unlock()
}

// detectionsOffered: gateway_info.supports lists cameras.events.v1 for
// this client, and it is sent detections as they come.
func (g *Gateway) detectionsOffered(client *Client) bool {
	if g.detections == nil || !g.camerasOffered(client) {
		return false
	}
	return client.Owner || g.memberRecordingsOn(client.TurnPrincipal())
}

// sendCameraEvent sends ev to every connection that may see it.
func (g *Gateway) sendCameraEvent(ev *protocol.CameraEvent) {
	if g.ws == nil {
		return
	}
	now := time.Now()
	ev.BaseMessage = protocol.BaseMessage{Type: protocol.TypeCameraEvent, ID: fmt.Sprintf("ce_%d", now.UnixNano()), Timestamp: now}
	g.ws.ClientMu.RLock()
	var to []*Client
	for _, c := range g.ws.Clients {
		if !c.Gone() && c.CameraEventsDeclared() {
			to = append(to, c)
		}
	}
	g.ws.ClientMu.RUnlock()
	for _, c := range to {
		if g.detectionsOffered(c) {
			g.sendToClient(c, ev)
		}
	}
}

// sweepDetections is the housekeeping task camera_detections_retention.
func (g *Gateway) sweepDetections(ctx context.Context, dryRun bool) housekeeping.Result {
	rec := g.detections
	if rec == nil {
		return housekeeping.Result{OK: true, Summary: "detections are not stored"}
	}
	const what = "%s %d detections older than %d days, %d stills over the size limit and %d small pictures of recordings"
	strip := func() (int, error) {
		if f := g.footage(); f != nil {
			return f.PruneStrip(time.UnixMilli(rec.Cutoff()), dryRun)
		}
		return 0, nil
	}
	if dryRun {
		gone, stills, err := rec.PrunePlan(ctx)
		if err != nil {
			return failResult(err)
		}
		small, err := strip()
		if err != nil {
			return failResult(err)
		}
		return housekeeping.Result{OK: true, Summary: fmt.Sprintf(what, "would delete", gone, rec.Days(), stills, small)}
	}
	gone, stills, err := rec.Prune(ctx)
	small, serr := strip()
	err = errors.Join(err, serr)
	res := housekeeping.Result{OK: err == nil, Err: err, Removed: len(gone), Summary: fmt.Sprintf(what, "deleted", len(gone), rec.Days(), stills, small)}
	if len(gone) > 0 {
		ids := make([]string, len(gone))
		for i, id := range gone {
			ids[i] = strconv.FormatInt(id, 10)
		}
		res.Deleted = []housekeeping.Deletion{{Kind: "camera_detection", IDs: ids}}
	}
	return res
}
