//go:build with_unifi

package cameratest

import (
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Fault is how the fake misbehaves on snapshot requests. The zero value
// is a healthy camera.
type Fault struct {
	// Status answers with this HTTP status instead of a picture.
	Status int
	// RetryAfter is the Retry-After header sent with Status, "" for none.
	RetryAfter string
	// Hang holds the request this long (or until the caller leaves)
	// before it is answered.
	Hang time.Duration
	// Body answers 200 with these bytes instead of a picture.
	Body []byte
}

// faults is the misbehaviour of a fake: per camera, for all of them, and
// a request rate limit on the whole API.
type faults struct {
	mu        sync.Mutex
	byCamera  map[string]Fault
	pick      func(id string) Fault
	perSecond float64
	burst     float64
	tokens    float64
	filled    time.Time
	limited   int64
	feeds     map[*websocket.Conn]struct{}
	event     int
}

// SetFault makes every snapshot of a camera fail this way until it is
// set again. The zero Fault heals it.
func (n *NVR) SetFault(id string, f Fault) {
	n.faults.mu.Lock()
	defer n.faults.mu.Unlock()
	if n.faults.byCamera == nil {
		n.faults.byCamera = map[string]Fault{}
	}
	n.faults.byCamera[id] = f
}

// SetFaults asks pick for the fault of every snapshot request of a camera
// without one of its own, such as a hang now and then. nil stops that.
func (n *NVR) SetFaults(pick func(id string) Fault) {
	n.faults.mu.Lock()
	defer n.faults.mu.Unlock()
	n.faults.pick = pick
}

// SetRateLimit answers 429 to API requests beyond perSecond, of which
// burst may come at once. 0 is no limit.
func (n *NVR) SetRateLimit(perSecond float64, burst int) {
	n.faults.mu.Lock()
	defer n.faults.mu.Unlock()
	f := &n.faults
	f.perSecond, f.burst, f.tokens, f.filled = perSecond, float64(max(burst, 1)), float64(max(burst, 1)), time.Now()
}

// RateLimited is how many requests were answered 429 by the rate limit.
func (n *NVR) RateLimited() int64 {
	n.faults.mu.Lock()
	defer n.faults.mu.Unlock()
	return n.faults.limited
}

// overRate counts one API request against the limit.
func (n *NVR) overRate() bool {
	f := &n.faults
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.perSecond <= 0 {
		return false
	}
	now := time.Now()
	f.tokens = min(f.burst, f.tokens+now.Sub(f.filled).Seconds()*f.perSecond)
	f.filled = now
	if f.tokens < 1 {
		f.limited++
		return true
	}
	f.tokens--
	return false
}

// misbehave applies the camera's fault to a snapshot request and reports
// whether it was answered (or abandoned) by it.
func (n *NVR) misbehave(w http.ResponseWriter, r *http.Request, id string) bool {
	n.faults.mu.Lock()
	f, own := n.faults.byCamera[id]
	pick := n.faults.pick
	n.faults.mu.Unlock()
	if !own && pick != nil {
		f = pick(id)
	}
	if f.Hang > 0 {
		t := time.NewTimer(f.Hang)
		defer t.Stop()
		select {
		case <-t.C:
		case <-r.Context().Done():
			return true
		case <-n.stop:
			return true
		}
	}
	switch {
	case f.Status != 0:
		if f.RetryAfter != "" {
			w.Header().Set("Retry-After", f.RetryAfter)
		}
		http.Error(w, fmt.Sprintf(`{"error":"status %d"}`, f.Status), f.Status)
		return true
	case f.Body != nil:
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(f.Body)
		return true
	}
	return false
}

// Detect sends one smart detection event of a camera to every client of
// the event feed: its start, or with ended its end too. It returns the
// event's id.
func (n *NVR) Detect(id, kind string, start time.Time, ended bool) string {
	n.faults.mu.Lock()
	n.faults.event++
	name := fmt.Sprintf("event%04d-%d", n.faults.event, start.UnixMilli())
	n.faults.mu.Unlock()
	item := map[string]any{"id": name, "modelKey": "event", "type": "smartDetectZone",
		"start": start.UnixMilli(), "device": id, "smartDetectTypes": []string{kind}}
	n.send(map[string]any{"type": "add", "item": item})
	if ended {
		n.EndDetection(name, time.Now())
	}
	return name
}

// EndDetection sends the end of an event, as an update that names only
// that.
func (n *NVR) EndDetection(event string, end time.Time) {
	n.send(map[string]any{"type": "update", "item": map[string]any{"id": event, "end": end.UnixMilli()}})
}

// AlsoDetected sends an update of an event that names one more kind.
func (n *NVR) AlsoDetected(event string, kinds ...string) {
	n.send(map[string]any{"type": "update", "item": map[string]any{"id": event, "smartDetectTypes": kinds}})
}

func (n *NVR) send(v any) {
	n.faults.mu.Lock()
	defer n.faults.mu.Unlock()
	for c := range n.faults.feeds {
		_ = c.SetWriteDeadline(time.Now().Add(2 * time.Second))
		_ = c.WriteJSON(v)
	}
}

// Feeds is the number of clients of the event feed.
func (n *NVR) Feeds() int {
	n.faults.mu.Lock()
	defer n.faults.mu.Unlock()
	return len(n.faults.feeds)
}

// DropFeeds closes every event feed, as a console restart would.
func (n *NVR) DropFeeds() {
	n.faults.mu.Lock()
	defer n.faults.mu.Unlock()
	for c := range n.faults.feeds {
		_ = c.Close()
	}
}

// serveEvents is the event feed: GET /v1/subscribe/events.
func (n *NVR) serveEvents(w http.ResponseWriter, r *http.Request) {
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	c, err := up.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	n.faults.mu.Lock()
	if n.faults.feeds == nil {
		n.faults.feeds = map[*websocket.Conn]struct{}{}
	}
	n.faults.feeds[c] = struct{}{}
	n.faults.mu.Unlock()
	for {
		if _, _, err := c.ReadMessage(); err != nil {
			break
		}
	}
	n.faults.mu.Lock()
	delete(n.faults.feeds, c)
	n.faults.mu.Unlock()
	_ = c.Close()
}
