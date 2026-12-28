//go:build with_unifi

package camera_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"conduit/internal/camera"
	"conduit/internal/camera/cameratest"
	"conduit/internal/monitoring"
)

func snapshots(cause camera.Cause) int64 {
	return int64(monitoring.Perf().CameraSnapshots.At(int(cause)).Value())
}

// Every snapshot request is counted once by its cause, and a failed one
// is logged with it: an answer of 5xx included, which said nothing before.
func TestSnapshotsAreCountedByCause(t *testing.T) {
	for i, want := range []string{"ok", "rate_limited", "timeout", "auth", "offline", "server_error", "bad_picture", "other"} {
		if got := camera.Cause(i).String(); got != want {
			t.Errorf("cause %d = %q, want %q", i, got, want)
		}
	}
	var log bytes.Buffer
	nvr := startNVR(t)
	svc := newService(t, nvr, func(o *camera.Options) { o.Logger = slog.New(slog.NewTextHandler(&log, nil)) })
	ok, failed := snapshots(camera.CauseOK), snapshots(camera.CauseServerError)
	if _, err := svc.Snapshot(context.Background(), cam1); err != nil {
		t.Fatal(err)
	}
	if got := snapshots(camera.CauseOK) - ok; got != 1 {
		t.Errorf("ok counted %d times, want 1", got)
	}
	nvr.SetFault(cam2, cameratest.Fault{Status: 500})
	if _, err := svc.Snapshot(context.Background(), cam2); err == nil {
		t.Fatal("a 500 gave a picture")
	}
	if got := snapshots(camera.CauseServerError) - failed; got == 0 {
		t.Error("a 500 is not counted as server_error")
	}
	if out := log.String(); !strings.Contains(out, "cause=server_error") || strings.Contains(out, "127.0.0.1") {
		t.Errorf("log = %s", out)
	}
}
