package camera

import (
	"context"
	"time"
)

// Retry asks the camera system again now, because a person wants it to: the
// camera list, then the event feed, the pictures that failed and, once the
// console answers, the sign-in for recorded video, whose waits it ends. A
// pause that the console itself asked for (429) is kept.
func (s *Service) Retry(ctx context.Context) error {
	if _, _, err := s.refreshList(ctx, 0); err != nil {
		return err
	}
	select {
	case s.again <- struct{}{}:
	default: // connected, or told already
	}
	s.keep.forgive()
	if s.footage == nil || s.footage.State() == "ok" {
		return nil
	}
	return s.footage.retry(ctx)
}

// forgive lets the cameras whose pictures failed be asked at once.
func (k *keeper) forgive() {
	k.mu.Lock()
	for _, s := range k.shots {
		if s.fails > 0 {
			s.after = time.Time{}
		}
	}
	k.mu.Unlock()
	k.poke()
}

// retry signs in again although a wait after a failure is not over. How
// often it was refused in a row stays, so another refusal waits longer: the
// console may lock the user.
func (f *Footage) retry(ctx context.Context) error {
	f.mu.Lock()
	f.blocked, f.cams = time.Time{}, nil
	f.mu.Unlock()
	_, err := f.Cameras(ctx)
	return err
}
