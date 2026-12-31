package camera

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"conduit/internal/camera/detections"
)

// The kinds of detection a client is told, by how much they matter when
// one event names several.
var DetectionKinds = detections.Kinds

// Detection is the last thing a camera recognized. The history of them is
// the recorder's (detections.Recorder), when there is one.
type Detection struct {
	Kind string `json:"kind"`
	At   int64  `json:"at"` // when it began, Unix milliseconds
	// Active: the console has not said that it ended.
	Active bool `json:"active,omitempty"`
}

const (
	eventsPath      = "/subscribe/events"
	eventsHandshake = 10 * time.Second
	// eventsIdle ends a connection that is silent, pongs included.
	eventsIdle     = 90 * time.Second
	eventsPing     = 30 * time.Second
	eventsRetryMin = 2 * time.Second
	eventsRetryMax = 2 * time.Minute
	eventsMaxFrame = 1 << 20
	// maxOpenEvents bounds the events remembered while they last: an
	// update names only the event, not always its camera.
	maxOpenEvents = 512
	// maxActive is how long a detection counts as under way without news
	// of its end.
	maxActive = 10 * time.Minute
)

type openEvent struct {
	camera string
	kind   string
	start  int64
	ended  bool
}

// events holds the last detection per camera.
type events struct {
	mu    sync.Mutex
	up    bool
	byCam map[string]Detection
	open  map[string]openEvent
	order []string // the ids of open, oldest first
	rec   *detections.Recorder
}

func newEvents() *events {
	return &events{byCam: map[string]Detection{}, open: map[string]openEvent{}}
}

func (e *events) connected() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.up
}

func (e *events) setUp(up bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.rec != nil && e.up != up {
		e.rec.Feed(up)
	}
	e.up = up
	if !up {
		// The end of an event may be missed now: none is under way.
		e.open, e.order = map[string]openEvent{}, nil
		for id, d := range e.byCam {
			d.Active = false
			e.byCam[id] = d
		}
	}
}

func (e *events) last(id string) *Detection {
	e.mu.Lock()
	defer e.mu.Unlock()
	d, ok := e.byCam[id]
	if !ok {
		return nil
	}
	if d.Active && time.Since(time.UnixMilli(d.At)) > maxActive {
		d.Active = false
	}
	return &d
}

// eventFrame is one message of the feed. An update may carry only what
// changed.
type eventFrame struct {
	Type string `json:"type"`
	Item struct {
		ID     string          `json:"id"`
		Type   string          `json:"type"`
		Start  json.RawMessage `json:"start"`
		End    json.RawMessage `json:"end"`
		Device string          `json:"device"`
		Types  []string        `json:"smartDetectTypes"`
	} `json:"item"`
}

// add takes one message. Anything it does not know is skipped.
func (e *events) add(raw []byte, now time.Time) {
	var f eventFrame
	if json.Unmarshal(raw, &f) != nil || f.Item.ID == "" || len(f.Item.ID) > 128 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	ev, known := e.open[f.Item.ID]
	if !known && f.Item.Type != "" && !strings.HasPrefix(f.Item.Type, "smartDetect") {
		return
	}
	if ValidID(f.Item.Device) {
		ev.camera = f.Item.Device
	}
	if k := detectionKind(f.Item.Types); k != "" {
		ev.kind = k
	}
	if t := millis(f.Item.Start); t > 0 {
		ev.start = min(t, now.UnixMilli())
	}
	if ev.start == 0 {
		ev.start = now.UnixMilli()
	}
	if millis(f.Item.End) > 0 {
		ev.ended = true
	}
	if !known {
		if len(e.order) >= maxOpenEvents {
			delete(e.open, e.order[0])
			e.order = e.order[1:]
		}
		e.order = append(e.order, f.Item.ID)
	}
	e.open[f.Item.ID] = ev
	if e.rec != nil {
		told := detections.Event{ID: f.Item.ID, Camera: ev.camera, Kinds: f.Item.Types, End: millis(f.Item.End)}
		if len(told.Kinds) == 0 && ev.kind != "" {
			told.Kinds = []string{ev.kind}
		}
		if millis(f.Item.Start) > 0 || !known {
			told.Start = ev.start
		}
		e.rec.Event(told)
	}
	if ev.camera == "" || ev.kind == "" {
		return
	}
	if have, ok := e.byCam[ev.camera]; ok && have.At > ev.start {
		return
	}
	if _, ok := e.byCam[ev.camera]; !ok && len(e.byCam) >= maxShots {
		return
	}
	e.byCam[ev.camera] = Detection{Kind: ev.kind, At: ev.start, Active: !ev.ended}
}

// millis reads a time in Unix milliseconds; 0 for null or anything else.
func millis(raw json.RawMessage) int64 {
	var v float64
	if len(raw) == 0 || json.Unmarshal(raw, &v) != nil || v < 0 || v > 1e14 {
		return 0
	}
	return int64(v)
}

// detectionKind is the kind a set of the console's types stands for.
func detectionKind(types []string) string {
	best := -1
	for _, t := range types {
		if i := slices.Index(DetectionKinds, detections.KindOf(t)); i >= 0 && (best < 0 || i < best) {
			best = i
		}
	}
	if best < 0 {
		return ""
	}
	return DetectionKinds[best]
}

// WatchDetections follows the console's event feed until Close, so the
// camera list can name each camera's last detection, after reading the list
// once. It connects again
// after a failure, more and more slowly.
func (s *Service) WatchDetections() {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		_, _ = s.Cameras(s.ctx) // so Known has an answer before anybody asks
		wait := eventsRetryMin
		told := false
		for s.ctx.Err() == nil {
			start := time.Now()
			err := s.followEvents()
			s.events.setUp(false)
			if s.ctx.Err() != nil {
				return
			}
			if time.Since(start) > time.Minute {
				wait, told = eventsRetryMin, false
			}
			if !told {
				told = true
				s.log.Warn("camera: the detection feed is not connected; trying again", "cause", causeOf(err).String(), "error", err)
			}
			select {
			case <-time.After(jitter(wait)):
			case <-s.again:
				wait = eventsRetryMin
			case <-s.ctx.Done():
				return
			}
			wait = min(wait*2, eventsRetryMax)
		}
	}()
}

// followEvents reads the feed until it breaks. Its errors never carry the
// console's address.
func (s *Service) followEvents() error {
	d := websocket.Dialer{HandshakeTimeout: eventsHandshake, TLSClientConfig: s.tls.Clone()}
	ctx, cancel := context.WithTimeout(s.ctx, eventsHandshake)
	defer cancel()
	if err := s.keep.turn(ctx, false); err != nil {
		return err
	}
	conn, resp, err := d.DialContext(ctx, "ws"+strings.TrimPrefix(s.nvr.base, "http")+eventsPath,
		http.Header{"X-API-KEY": []string{s.nvr.key}})
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		switch {
		case resp != nil && resp.StatusCode != http.StatusSwitchingProtocols:
			err := statusError(resp)
			s.keep.answered(err)
			if causeOf(err) != CauseOther {
				return err
			}
			return &fault{cause: CauseOther, status: resp.StatusCode, detail: "no event feed"}
		case isTimeout(err):
			return &fault{cause: CauseTimeout, detail: "no event feed in time"}
		}
		return &fault{cause: CauseOther, detail: "no event feed"}
	}
	stop := context.AfterFunc(s.ctx, func() { _ = conn.Close() })
	defer stop()
	defer conn.Close()
	conn.SetReadLimit(eventsMaxFrame)
	alive := func() { _ = conn.SetReadDeadline(time.Now().Add(eventsIdle)) }
	alive()
	conn.SetPongHandler(func(string) error { alive(); return nil })
	s.events.setUp(true)
	select {
	case <-s.again: // asked for while it connected
	default:
	}

	done := make(chan struct{})
	defer close(done)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		t := time.NewTicker(eventsPing)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				_ = conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second))
			case <-done:
				return
			}
		}
	}()
	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return &fault{cause: CauseOther, detail: "the event feed closed"}
		}
		alive()
		s.events.add(raw, time.Now())
	}
}
