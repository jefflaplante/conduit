package camera

import (
	"context"
	"errors"
	"fmt"
	"net"

	"conduit/internal/monitoring"
)

// Cause is how one request to the camera system ended: CauseOK, or why it
// brought nothing.
type Cause int

// The causes, in the order of monitoring.CameraSnapshotCauseLabel.
const (
	CauseOK          Cause = monitoring.CameraSnapshotOK
	CauseRateLimited Cause = monitoring.CameraSnapshotRateLimited
	CauseTimeout     Cause = monitoring.CameraSnapshotTimeout
	CauseAuth        Cause = monitoring.CameraSnapshotAuth
	CauseOffline     Cause = monitoring.CameraSnapshotOffline
	CauseServerError Cause = monitoring.CameraSnapshotServerError
	CauseBadPicture  Cause = monitoring.CameraSnapshotBadPicture
	CauseOther       Cause = monitoring.CameraSnapshotOther
)

func (c Cause) String() string {
	if c < 0 || int(c) >= len(monitoring.CameraSnapshotCauseLabel.Values) {
		return "other"
	}
	return monitoring.CameraSnapshotCauseLabel.Values[c]
}

// fault is a request to the camera system that failed. Its text never
// carries the console's address or the key.
type fault struct {
	cause  Cause
	status int // the HTTP status, 0 without an answer
	detail string
	base   error // what errors.Is finds; nil is ErrUpstream
}

func (f *fault) Unwrap() error {
	if f.base != nil {
		return f.base
	}
	return ErrUpstream
}

func (f *fault) Error() string {
	if f.status != 0 {
		return fmt.Sprintf("%v: %s (status %d)", f.Unwrap(), f.detail, f.status)
	}
	return fmt.Sprintf("%v: %s", f.Unwrap(), f.detail)
}

// causeOf is the cause an error of this package stands for.
func causeOf(err error) Cause {
	var f *fault
	switch {
	case err == nil:
		return CauseOK
	case errors.As(err, &f):
		return f.cause
	case errors.Is(err, ErrOffline):
		return CauseOffline
	}
	return CauseOther
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}

// noteSnapshot counts one snapshot request by how it ended and logs a
// failed one with its cause. A failure of a camera the last list called
// disconnected counts as offline, whatever the NVR answered.
func (s *Service) noteSnapshot(id string, err error) {
	cause := causeOf(err)
	if err != nil && cause != CauseAuth && cause != CauseRateLimited && s.listedOffline(id) {
		cause = CauseOffline
	}
	monitoring.Perf().CameraSnapshots.At(int(cause)).Inc()
	if err != nil && !errors.Is(err, context.Canceled) {
		s.log.Warn("camera: no snapshot", "camera", id, "cause", cause.String(), "error", err)
	}
}

// listedOffline reports whether the last camera list named the camera and
// called it disconnected. It never asks the NVR.
func (s *Service) listedOffline(id string) bool {
	if !s.listMu.TryLock() {
		return false // a list request is under way: do not wait for it
	}
	defer s.listMu.Unlock()
	for _, c := range s.list {
		if c.ID == id {
			return !c.Online
		}
	}
	return false
}
