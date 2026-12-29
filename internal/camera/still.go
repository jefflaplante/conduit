package camera

import (
	"context"
	"time"

	"conduit/internal/camera/detections"
)

const (
	// stillWidth is the width a detection's still is kept in.
	stillWidth = 1280
	// stillLimit bounds a still that could not be scaled down.
	stillLimit = 1 << 20
)

// Record hands every detection of the feed to rec from now on, and takes
// the last ones it stored as the cameras' last. Call it before
// WatchDetections.
func (s *Service) Record(ctx context.Context, rec *detections.Recorder) error {
	latest, err := rec.Latest(ctx)
	s.events.mu.Lock()
	defer s.events.mu.Unlock()
	s.events.rec = rec
	for _, d := range latest {
		if len(s.events.byCam) < maxShots {
			s.events.byCam[d.Camera] = Detection{Kind: d.Kind, At: d.Start}
		}
	}
	return err
}

// Still is a picture of the camera taken at after or later, scaled down: the
// keeper's when it has one, otherwise one asked for at the console's pace.
// While the console limits requests there is none: the pictures people are
// looking at go first.
func (s *Service) Still(ctx context.Context, id string, after time.Time) ([]byte, error) {
	if !ValidID(id) {
		return nil, ErrNotFound
	}
	k := s.keep
	k.mu.Lock()
	var data []byte
	if e := k.shots[id]; e != nil && e.data != nil && !e.at.Before(after) {
		data = e.data
	}
	paused := time.Now().Before(k.pace.paused)
	k.mu.Unlock()
	if data == nil {
		if paused {
			return nil, errPaused
		}
		if s.listedOffline(id) {
			return nil, ErrOffline
		}
		if err := k.turn(ctx, false); err != nil {
			return nil, err
		}
		start := time.Now()
		ask, cancel := context.WithTimeout(ctx, attemptTimeout)
		defer cancel()
		var err error
		data, err = s.nvr.snapshot(ask, id)
		k.answered(err)
		if err != nil {
			return nil, err
		}
		k.offer(id, data, start)
	}
	s.scaleMu.Lock()
	small, ok := scaleJPEG(data, stillWidth)
	s.scaleMu.Unlock()
	if ok {
		return small, nil
	}
	if len(data) > stillLimit {
		return nil, &fault{cause: CauseBadPicture, detail: "the picture could not be scaled down"}
	}
	return data, nil
}

// Shrink is a stored still at one of Widths, or as it is.
func (s *Service) Shrink(data []byte, width int) []byte {
	for _, w := range Widths {
		if w == width {
			s.scaleMu.Lock()
			defer s.scaleMu.Unlock()
			if small, ok := scaleJPEG(data, width); ok {
				return small
			}
		}
	}
	return data
}

// offer gives the keeper a picture taken for another purpose. A camera
// nobody is looking at is not remembered for it.
func (k *keeper) offer(id string, data []byte, at time.Time) {
	k.mu.Lock()
	defer k.mu.Unlock()
	s := k.shots[id]
	if s == nil || s.busy || !s.at.Before(at) {
		return
	}
	s.data, s.at, s.sized = data, at, nil
	s.err, s.fails, s.after = nil, 0, time.Time{}
	k.trimLocked(s)
	k.signalLocked(s)
}
