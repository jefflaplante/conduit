//go:build with_unifi

package cameratest

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/pmp4"
)

// Footage is the console's unofficial API: a local user's sign-in and what
// was recorded. The zero value has no user, so every sign-in is refused.
type Footage struct {
	Username, Password string
	// Refuse is the code a sign-in is refused with, whoever it is.
	Refuse string
	// Events of the past, any order.
	Events []Event
	// Late is how much later than asked stills and clips start.
	Late time.Duration
	// NoClock leaves the time out of both.
	NoClock bool
	// Status answers every request for this path's last word with a status
	// ("events", "thumbnail", "recording-snapshot", "export", "cameras").
	Status map[string]int
	// Deny is the status to refuse a request with, 0 for none.
	Deny func(path string, query url.Values) int
	// Recording, when set, is what exports and stills are parts of.
	Recording *Recording
	// Oldest is when the recordings begin (zero: 250 hours ago).
	Oldest time.Time
	// SlowFirst is how long the first page of events takes.
	SlowFirst time.Duration
	// StillTime is how long a still takes, nil for no time.
	StillTime func() time.Duration
}

// Event is one past event of a camera.
type Event struct {
	ID, Camera, Type string
	Kinds            []string // smartDetectTypes
	Start            time.Time
	Length           time.Duration
}

const (
	sessionCookie = "TOKEN"
	sessionValue  = "fake-session"
	sessionCSRF   = "fake-csrf"
)

// SetFootage changes the unofficial API.
func (n *NVR) SetFootage(f Footage) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.footage = f
}

// Asked lists the requests to the unofficial API: method, path and query.
func (n *NVR) Asked() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]string(nil), n.asked...)
}

// serveFootage answers a request to the unofficial API, and reports
// whether it was one.
func (n *NVR) serveFootage(w http.ResponseWriter, r *http.Request) bool {
	path, private := strings.CutPrefix(r.URL.Path, "/proxy/protect/api/")
	login := r.URL.Path == "/api/auth/login"
	if !private && !login {
		return false
	}
	n.mu.Lock()
	f := n.footage
	cams := append([]Camera(nil), n.cams...)
	session := fmt.Sprintf("%s-%d", sessionValue, n.signIns)
	slow := f.SlowFirst
	if path == "events" {
		if n.paged {
			slow = 0
		}
		n.paged = true
	}
	n.asked = append(n.asked, strings.TrimSuffix(r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery, "?"))
	n.mu.Unlock()
	if n.overRate() {
		http.Error(w, `{"error":"too many requests"}`, http.StatusTooManyRequests)
		return true
	}
	if login {
		f.login(w, r, session)
		return true
	}
	if c, err := r.Cookie(sessionCookie); err != nil || c.Value != session || r.Header.Get("X-CSRF-Token") != sessionCSRF {
		http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
		return true
	}
	parts := strings.Split(path, "/")
	status := f.Status[parts[len(parts)-1]]
	if f.Deny != nil && status == 0 {
		status = f.Deny(path, r.URL.Query())
	}
	if status != 0 {
		http.Error(w, `{"error":"synthetic"}`, status)
		return true
	}
	q := r.URL.Query()
	switch {
	case r.Method != http.MethodGet:
		http.Error(w, `{"error":"read only"}`, http.StatusForbidden)
	case path == "cameras":
		writeJSON(w, privateCameras(cams, f.Oldest))
	case path == "events":
		time.Sleep(slow)
		f.events(w, q.Get("start"), q.Get("end"), q.Get("limit"), q.Get("offset"))
	case len(parts) == 3 && parts[0] == "events" && parts[2] == "thumbnail":
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(sampleJPEG)
	case len(parts) == 3 && parts[0] == "cameras" && parts[2] == "recording-snapshot":
		at, ok := queryTime(q.Get("ts"))
		if !ok {
			http.Error(w, `{"error":"ts"}`, http.StatusBadRequest)
			return true
		}
		if f.StillTime != nil {
			time.Sleep(f.StillTime())
		}
		if !f.NoClock {
			w.Header().Set("Last-Modified", at.Add(f.Late).UTC().Format(http.TimeFormat))
		}
		if f.Recording != nil && !f.Recording.has(at) {
			http.NotFound(w, r)
			return true
		}
		w.Header().Set("Content-Type", "image/jpeg")
		if n.opt.SnapshotAt != nil {
			_, _ = w.Write(n.opt.SnapshotAt(parts[1], at))
			return true
		}
		_, _ = w.Write(n.opt.Snapshot(parts[1]))
	case path == "video/export":
		from, ok := queryTime(q.Get("start"))
		to, ok2 := queryTime(q.Get("end"))
		if !ok || !ok2 || !to.After(from) || q.Get("camera") == "" {
			http.Error(w, `{"error":"start, end and camera"}`, http.StatusBadRequest)
			return true
		}
		if f.Recording != nil {
			if f.Recording.OneSize && q.Get("channel") != "0" {
				http.Error(w, `{"error":"channel"}`, http.StatusBadRequest)
				return true
			}
			clip, err := n.export(*f.Recording, from, to)
			switch {
			case err != nil:
				http.Error(w, err.Error(), http.StatusInternalServerError)
			case clip == nil:
				http.Error(w, `{"error":"no recording"}`, http.StatusNotFound)
			default:
				w.Header().Set("Content-Type", "video/mp4")
				_, _ = w.Write(clip)
			}
			return true
		}
		made := from.Add(f.Late)
		if f.NoClock {
			made = time.Time{}
		}
		clip, err := n.clip(to.Sub(from), made)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return true
		}
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write(clip)
	default:
		http.NotFound(w, r)
	}
	return true
}

func (f Footage) login(w http.ResponseWriter, r *http.Request, session string) {
	var who struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	_ = json.NewDecoder(r.Body).Decode(&who)
	code := f.Refuse
	if code == "" && (f.Username == "" || who.Username != f.Username || who.Password != f.Password) {
		code = "AUTHENTICATION_FAILED_INVALID_CREDENTIALS"
	}
	if r.Method != http.MethodPost || code != "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "message": "refused"})
		return
	}
	http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: session, Path: "/", HttpOnly: true, Secure: true})
	w.Header().Set("X-CSRF-Token", sessionCSRF)
	writeJSON(w, map[string]string{"username": who.Username})
}

func privateCameras(cams []Camera, oldest time.Time) []map[string]any {
	if oldest.IsZero() {
		oldest = time.Now().Add(-250 * time.Hour)
	}
	out := make([]map[string]any, 0, len(cams))
	for _, c := range cams {
		out = append(out, map[string]any{
			"id": c.ID, "name": c.Name, "isConnected": c.Online, "videoCodec": "h264",
			"channels":          []map[string]any{{"id": 0, "width": 320, "height": 180}},
			"recordingSettings": map[string]any{"mode": "always"},
			"stats":             map[string]any{"video": map[string]any{"recordingStart": oldest.UnixMilli()}},
		})
	}
	return out
}

func (f Footage) events(w http.ResponseWriter, start, end, limit, offset string) {
	from, ok := queryTime(start)
	to, ok2 := queryTime(end)
	n, err := strconv.Atoi(limit)
	skip, err2 := strconv.Atoi(offset)
	if !ok || !ok2 || err != nil || err2 != nil {
		http.Error(w, `{"error":"start, end, limit and offset"}`, http.StatusBadRequest)
		return
	}
	out := []map[string]any{}
	for _, e := range f.Events {
		if e.Start.Before(from) || e.Start.After(to) {
			continue
		}
		if skip > 0 {
			skip--
			continue
		}
		if len(out) == n {
			break
		}
		out = append(out, map[string]any{"id": e.ID, "modelKey": "event", "type": e.Type, "camera": e.Camera, "smartDetectTypes": append([]string{}, e.Kinds...),
			"start": e.Start.UnixMilli(), "end": e.Start.Add(e.Length).UnixMilli()})
	}
	writeJSON(w, out)
}

// clip is the test pattern as an MP4 file of this length that says it was
// made at a time (zero: does not say).
func (n *NVR) clip(length time.Duration, made time.Time) ([]byte, error) {
	aus, err := accessUnits(n.opt.H264)
	if err != nil {
		return nil, err
	}
	const scale = 90000
	video := &codecs.H264{}
	track := &pmp4.Track{ID: 1, TimeScale: scale, Codec: video}
	step := time.Second / time.Duration(n.opt.FPS)
	for at, i := time.Duration(0), 0; at < length; at, i = at+step, i+1 {
		au := aus[i%len(aus)]
		var pictures [][]byte
		key := false
		for _, nalu := range au {
			switch h264.NALUType(nalu[0] & 0x1f) {
			case h264.NALUTypeSPS:
				video.SPS = nalu
				continue
			case h264.NALUTypePPS:
				video.PPS = nalu
				continue
			case h264.NALUTypeIDR:
				key = true
			}
			pictures = append(pictures, nalu)
		}
		data, err := h264.AVCC(pictures).Marshal()
		if err != nil {
			return nil, err
		}
		track.Samples = append(track.Samples, &pmp4.Sample{
			Duration: uint32(scale / n.opt.FPS), IsNonSyncSample: !key, PayloadSize: uint32(len(data)),
			GetPayload: func() ([]byte, error) { return data, nil },
		})
	}
	var buf bytes.Buffer
	if err := (pmp4.Presentation{Tracks: []*pmp4.Track{track}}).Marshal(&buf); err != nil {
		return nil, err
	}
	out := buf.Bytes()
	if i := bytes.Index(out, []byte("mvhd")); i >= 0 && !made.IsZero() {
		epoch := time.Date(1904, 1, 1, 0, 0, 0, 0, time.UTC)
		binary.BigEndian.PutUint32(out[i+8:], uint32(made.Unix()-epoch.Unix()))
	}
	return out, nil
}

func queryTime(ms string) (time.Time, bool) {
	v, err := strconv.ParseInt(ms, 10, 64)
	return time.UnixMilli(v), err == nil && v > 0
}

// PastEvents makes n events in the last hours, turn by turn of the
// cameras, newest first.
func PastEvents(cams []Camera, n int, every time.Duration) []Event {
	kinds := []string{"motion", "smartDetectZone"}
	things := []string{"person", "vehicle", "animal", "package"}
	out := make([]Event, 0, n)
	for i := range n {
		var saw []string
		if i%len(kinds) == 1 {
			saw = []string{things[i/len(kinds)%len(things)]}
		}
		out = append(out, Event{Kinds: saw, ID: fmt.Sprintf("past%020d", i), Camera: cams[i%len(cams)].ID, Type: kinds[i%len(kinds)],
			Start: time.Now().Add(-every * time.Duration(i+1)), Length: 20 * time.Second})
	}
	return out
}
