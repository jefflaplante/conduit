package camera

import (
	"context"
	"errors"
	"strings"
	"time"
)

const (
	// listCache is how long a camera list from the NVR is reused.
	listCache = 10 * time.Second
	// listAfterMiss is that age after a picture did not come: the list
	// says whether the camera is disconnected.
	listAfterMiss = 3 * time.Second
	// listAttempts is how often one refresh of the list asks, each time
	// for listTimeout at most.
	listAttempts = 2
	listTimeout  = 4 * time.Second
)

// Console is whether the camera system answers the gateway, as its last
// camera list request found.
type Console struct {
	OK bool `json:"ok"`
	// Cause is why it does not (a Cause name), "" while it does.
	Cause string `json:"cause,omitempty"`
	// Since is when it stopped answering, in Unix milliseconds.
	Since int64 `json:"since,omitempty"`
}

// listing is the last camera list and the request for a newer one.
type listing struct {
	cams   []Camera
	at     time.Time
	err    error         // of the last refresh
	failed time.Time     // the first failure since the last good list
	flight chan struct{} // closed when the refresh under way ends; nil without one
}

// Cameras lists the NVR's cameras, by name. A list younger than ten
// seconds is reused, and concurrent callers share one request.
func (s *Service) Cameras(ctx context.Context) ([]Camera, error) {
	list, _, err := s.refreshList(ctx, listCache)
	if err != nil {
		return nil, err
	}
	return list, nil
}

// LastCameras is Cameras for a caller that can show a console that does
// not answer: with a list at hand it is never an error, and the console's
// state goes with it.
func (s *Service) LastCameras(ctx context.Context) ([]Camera, Console, error) {
	s.listMu.Lock()
	have := s.list.cams != nil
	s.listMu.Unlock()
	if have {
		short, cancel := context.WithTimeout(ctx, freshWait)
		defer cancel()
		ctx = short
	}
	list, console, err := s.refreshList(ctx, listCache)
	if errors.Is(err, context.DeadlineExceeded) && have {
		s.listMu.Lock()
		defer s.listMu.Unlock()
		return s.listLocked(), s.consoleLocked(), nil
	}
	if list != nil {
		return list, console, nil
	}
	return nil, console, err
}

// refreshList returns the list at hand with the state of the console,
// after asking for a newer one when it is older than maxAge.
func (s *Service) refreshList(ctx context.Context, maxAge time.Duration) ([]Camera, Console, error) {
	s.listMu.Lock()
	if s.list.cams != nil && s.list.err == nil && time.Since(s.list.at) < maxAge {
		defer s.listMu.Unlock()
		return s.listLocked(), Console{OK: true}, nil
	}
	if s.ctx.Err() != nil {
		s.listMu.Unlock()
		return nil, Console{}, ErrClosed
	}
	flight := s.list.flight
	if flight == nil {
		flight = make(chan struct{})
		s.list.flight = flight
		s.wg.Add(1)
		go s.fetchList(flight)
	}
	s.listMu.Unlock()

	select {
	case <-flight:
	case <-ctx.Done():
		return nil, Console{}, ctx.Err()
	}
	s.listMu.Lock()
	defer s.listMu.Unlock()
	return s.listLocked(), s.consoleLocked(), s.list.err
}

// listLocked copies the list, with each camera's last detection.
func (s *Service) listLocked() []Camera {
	if s.list.cams == nil {
		return nil
	}
	out := append([]Camera{}, s.list.cams...)
	for i := range out {
		out[i].LastDetection = s.events.last(out[i].ID)
	}
	return out
}

func (s *Service) consoleLocked() Console {
	if s.list.err == nil {
		return Console{OK: true}
	}
	return Console{Cause: causeOf(s.list.err).String(), Since: s.list.failed.UnixMilli()}
}

func (s *Service) fetchList(flight chan struct{}) {
	defer s.wg.Done()
	start := time.Now()
	var cams []Camera
	var err error
	for i := 0; i < listAttempts; i++ {
		if cams, err = s.askList(); err == nil || causeOf(err) == CauseAuth || causeOf(err) == CauseRateLimited || s.ctx.Err() != nil {
			break
		}
	}
	now := time.Now()
	s.listMu.Lock()
	was := s.list.cams
	hadFailed := s.list.err != nil
	s.list.err, s.list.flight = err, nil
	if err == nil {
		s.list.cams, s.list.at, s.list.failed = cams, now, time.Time{}
		for i := range cams {
			cams[i].OfflineSince = offlineSince(was, cams[i], now)
		}
	} else if s.list.failed.IsZero() {
		s.list.failed = start
	}
	s.listMu.Unlock()
	close(flight)
	switch {
	case err != nil:
		if s.ctx.Err() == nil && !hadFailed {
			s.log.Warn("camera: the camera system does not answer", "cause", causeOf(err).String(), "error", err)
		}
		return
	case hadFailed:
		s.log.Info("camera: the camera system answers again")
	}
	for _, c := range cams {
		old := cameraOf(was, c.ID)
		s.keep.stateChanged(c.ID, c.Online && old.ID != "" && !old.Online)
	}
}

// askList makes one request for the list, at the keeper's pace.
func (s *Service) askList() ([]Camera, error) {
	turn, cancel := context.WithTimeout(s.ctx, listTimeout)
	defer cancel()
	if err := s.keep.turn(turn, false); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(s.ctx, listTimeout)
	defer cancel()
	cams, err := s.nvr.cameras(ctx)
	s.keep.answered(err)
	return cams, err
}

func cameraOf(list []Camera, id string) Camera {
	for _, c := range list {
		if c.ID == id {
			return c
		}
	}
	return Camera{}
}

// offlineSince is when a disconnected camera was first seen that way, 0
// when it already was the first time the gateway looked.
func offlineSince(was []Camera, c Camera, now time.Time) int64 {
	old := cameraOf(was, c.ID)
	switch {
	case c.Online || old.ID == "":
		return 0
	case old.Online:
		return now.UnixMilli()
	}
	return old.OfflineSince
}

// listedOffline reports whether the last camera list named the camera and
// called it disconnected. It never asks the NVR.
func (s *Service) listedOffline(id string) bool {
	s.listMu.Lock()
	defer s.listMu.Unlock()
	c := cameraOf(s.list.cams, id)
	return c.ID != "" && !c.Online
}

// Known is the last camera list, without asking the NVR.
func (s *Service) Known() []Camera {
	s.listMu.Lock()
	defer s.listMu.Unlock()
	return s.listLocked()
}

// Find resolves a camera by id or, ignoring case, by name.
func (s *Service) Find(ctx context.Context, ref string) (Camera, error) {
	ref = strings.TrimSpace(ref)
	list, err := s.Cameras(ctx)
	if err != nil {
		return Camera{}, err
	}
	for _, c := range list {
		if c.ID == ref {
			return c, nil
		}
	}
	for _, c := range list {
		if strings.EqualFold(c.Name, ref) {
			return c, nil
		}
	}
	return Camera{}, ErrNotFound
}

// Stats is what GET /api/status says about the cameras: counts and ages,
// never a name.
type Stats struct {
	Cameras int // in the last list
	Offline int // of them, disconnected
	Watched int // refreshed now because somebody looks at them
	Late    int // of them, the last request brought no picture
	Oldest  time.Duration
	Rate    float64 // requests a second allowed now, 0 before the first
	Console Console
	Asked   bool // the console was asked at least once
	Events  bool // the detection feed is connected
}

// Stats reads the counters. It never asks the NVR.
func (s *Service) Stats() Stats {
	var st Stats
	s.listMu.Lock()
	st.Cameras = len(s.list.cams)
	for _, c := range s.list.cams {
		if !c.Online {
			st.Offline++
		}
	}
	st.Asked = s.list.cams != nil || s.list.err != nil
	st.Console = s.consoleLocked()
	s.listMu.Unlock()
	st.Watched, st.Late, st.Oldest, st.Rate = s.keep.stats()
	st.Events = s.events.connected()
	return st
}

// noteRefused logs a 429 with everything that tells the console's limit.
func (s *Service) noteRefused(err error, wait time.Duration, before, now float64) {
	var f *fault
	if !errors.As(err, &f) {
		return
	}
	s.log.Warn("camera: the camera system limits requests", "cause", CauseRateLimited.String(),
		"retry_after", f.retryAfter, "limit_headers", f.limits, "pause", wait, "rate_before", before, "rate_now", now)
}

// noteSnapshot counts one snapshot request by how it ended and logs a
// failed one with its cause: the first of a run, then every tenth.
func (s *Service) noteSnapshot(id string, err error, fails int) {
	cause := causeOf(err)
	if err != nil && cause != CauseAuth && cause != CauseRateLimited && s.listedOffline(id) {
		cause = CauseOffline
	}
	countSnapshot(cause)
	if err == nil {
		return
	}
	if cause != CauseRateLimited && fails%10 == 1 { // a 429 is logged by noteRefused
		s.log.Warn("camera: no snapshot", "camera", id, "cause", cause.String(), "failures", fails, "error", err)
	}
	if cause != CauseAuth && cause != CauseRateLimited && !errors.Is(err, ErrNotFound) {
		// Only the camera list says whether the camera is disconnected.
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			_, _, _ = s.refreshList(s.ctx, listAfterMiss)
		}()
	}
}
