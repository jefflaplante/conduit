//go:build with_unifi

package camera_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"conduit/internal/camera"
	"conduit/internal/camera/cameratest"
)

var anyAge = camera.PictureOptions{AnyAge: true}

func manyCameras(n int) []cameratest.Camera {
	out := make([]cameratest.Camera, n)
	for i := range out {
		out[i] = cameratest.Camera{ID: fmt.Sprintf("cam%022d", i+1), Name: fmt.Sprintf("Camera %02d", i+1), Online: true}
	}
	return out
}

func startWith(t *testing.T, opt cameratest.Options) *cameratest.NVR {
	t.Helper()
	nvr, err := cameratest.Start(opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nvr.Close)
	return nvr
}

func TestCallersShareOneRequestAndACancelledOneDoesNotEndIt(t *testing.T) {
	t.Parallel()
	nvr := startNVR(t)
	nvr.SetFault(cam1, cameratest.Fault{Hang: 600 * time.Millisecond})
	svc := newService(t, nvr, nil)
	gone, leave := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer leave()
	var wg sync.WaitGroup
	for i := range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx := context.Background()
			if i == 0 {
				ctx = gone
			}
			_, err := svc.Picture(ctx, cam1, anyAge)
			if (err != nil) != (i == 0) {
				t.Errorf("caller %d: %v", i, err)
			}
		}()
	}
	wg.Wait()
	if n := nvr.Snapshots.Load(); n != 1 {
		t.Fatalf("NVR snapshot requests = %d, want 1", n)
	}
}

func TestAMissIsRetriedAndTheLastPictureStays(t *testing.T) {
	t.Parallel()
	nvr := startNVR(t)
	svc := newService(t, nvr, func(o *camera.Options) { o.SnapshotCache = time.Millisecond })
	first, err := svc.Picture(context.Background(), cam1, anyAge)
	if err != nil || first.State != camera.CauseOK {
		t.Fatalf("first = %v, %v", first.State, err)
	}
	time.Sleep(5 * time.Millisecond)
	nvr.SetFault(cam1, cameratest.Fault{Status: 500})
	p, err := svc.Picture(context.Background(), cam1, anyAge)
	if err != nil {
		t.Fatalf("a failing camera with a picture = %v, want the last one", err)
	}
	if p.State != camera.CauseServerError || !p.At.Equal(first.At) {
		t.Fatalf("state %v at %v, want server_error and the first picture", p.State, p.At)
	}
	nvr.SetFault(cam1, cameratest.Fault{})
	eventually(t, "the picture to be new again", 10*time.Second, func() bool {
		p, err := svc.Picture(context.Background(), cam1, anyAge)
		return err == nil && p.State == camera.CauseOK && p.At.After(first.At)
	})
}

// A camera is called offline only by the camera list: a failing snapshot
// is not a reason, and a disconnected camera keeps its last picture for a
// client that can say so.
func TestOfflineComesFromTheCameraList(t *testing.T) {
	t.Parallel()
	nvr := startNVR(t)
	svc := newService(t, nvr, func(o *camera.Options) { o.SnapshotCache = time.Millisecond })
	nvr.SetFault(cam1, cameratest.Fault{Status: 503})
	if _, err := svc.Snapshot(context.Background(), cam1); errors.Is(err, camera.ErrOffline) || !errors.Is(err, camera.ErrUpstream) {
		t.Fatalf("a connected camera answering 503 = %v, want ErrUpstream", err)
	}
	if _, err := svc.Picture(context.Background(), cam2, anyAge); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	nvr.SetOnline(cam2, false)
	eventually(t, "the list to say offline", 15*time.Second, func() bool {
		p, err := svc.Picture(context.Background(), cam2, anyAge)
		if err != nil {
			t.Fatalf("an offline camera lost its last picture: %v", err)
		}
		return p.State == camera.CauseOffline
	})
	if _, err := svc.Snapshot(context.Background(), cam2); !errors.Is(err, camera.ErrOffline) {
		t.Fatalf("offline camera for an older client = %v, want ErrOffline", err)
	}
	list, console, err := svc.LastCameras(context.Background())
	if err != nil || !console.OK {
		t.Fatalf("console = %+v, %v", console, err)
	}
	for _, c := range list {
		if c.ID == cam2 && (c.Online || c.OfflineSince == 0) {
			t.Fatalf("offline camera = %+v, want since when", c)
		}
	}
}

// Many cameras at once stay under a console's limit, and three at a time.
func TestRequestsArePaced(t *testing.T) {
	t.Parallel()
	var now, peak atomic.Int64
	nvr := startWith(t, cameratest.Options{Cameras: manyCameras(12), Snapshot: func(string) []byte {
		if n := now.Add(1); n > peak.Load() {
			peak.Store(n)
		}
		time.Sleep(700 * time.Millisecond)
		now.Add(-1)
		return cameratest.SampleJPEG()
	}})
	nvr.SetRateLimit(6, 1)
	svc := newService(t, nvr, nil)
	var wg sync.WaitGroup
	for _, c := range manyCameras(12) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := svc.Picture(context.Background(), c.ID, anyAge); err != nil {
				t.Errorf("%s: %v", c.ID, err)
			}
		}()
	}
	wg.Wait()
	if peak.Load() > 3 || nvr.RateLimited() != 0 {
		t.Fatalf("peak %d at once and %d refused, want at most 3 and none", peak.Load(), nvr.RateLimited())
	}
}

// A console with a lower limit than the first guess: the rate is found, and
// every camera keeps its picture current meanwhile.
func TestThePaceFindsTheConsolesLimit(t *testing.T) {
	t.Parallel()
	var log lockedBuffer
	nvr := startWith(t, cameratest.Options{Cameras: manyCameras(6)})
	nvr.SetRateLimit(2, 2)
	svc := newService(t, nvr, func(o *camera.Options) { o.Logger = slog.New(slog.NewTextHandler(&log, nil)) })
	end := time.Now().Add(20 * time.Second)
	var wg sync.WaitGroup
	var worst atomic.Int64
	for _, c := range manyCameras(6) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(end) {
				p, err := svc.Picture(context.Background(), c.ID, anyAge)
				if err != nil {
					if time.Until(end) < 10*time.Second {
						t.Errorf("%s: %v", c.ID, err)
					}
				} else if age := int64(time.Since(p.At)); age > worst.Load() {
					worst.Store(age)
				}
				time.Sleep(3 * time.Second)
			}
		}()
	}
	wg.Wait()
	if n := nvr.RateLimited(); n == 0 || n > 6 {
		t.Errorf("%d requests refused, want a few until the rate is found", n)
	}
	if w := time.Duration(worst.Load()); w > 20*time.Second {
		t.Errorf("the oldest picture was %v", w)
	}
	if out := log.String(); !strings.Contains(out, "limits requests") || !strings.Contains(out, "rate_now=2") {
		t.Errorf("the log does not say the rate: %s", out)
	}
	if st := svc.Stats(); st.Rate <= 0 || st.Rate > 3 {
		t.Errorf("rate = %v", st.Rate)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestA429PausesTheWholeQueue(t *testing.T) {
	t.Parallel()
	nvr := startNVR(t)
	svc := newService(t, nvr, nil)
	nvr.SetFault(cam1, cameratest.Fault{Status: 429, RetryAfter: "2"})
	go func() { _, _ = svc.Picture(context.Background(), cam1, anyAge) }()
	time.Sleep(300 * time.Millisecond)
	nvr.SetFault(cam1, cameratest.Fault{})
	start := time.Now()
	if _, err := svc.Picture(context.Background(), cam2, anyAge); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 1200*time.Millisecond || d > 4*time.Second {
		t.Fatalf("the other camera waited %v, want what is left of the 2 s pause", d)
	}
	// A long pause is told at once to a caller without a picture.
	nvr.SetFault(cam1, cameratest.Fault{Status: 429, RetryAfter: "40"})
	svc2 := newService(t, nvr, nil)
	start = time.Now()
	_, err := svc2.Picture(context.Background(), cam1, anyAge)
	if camera.CauseOf(err) != camera.CauseRateLimited || time.Since(start) > 2*time.Second {
		t.Fatalf("long pause = %v after %v", err, time.Since(start))
	}
}

func TestCausesHaveTheirOwnSentences(t *testing.T) {
	t.Parallel()
	nvr := startNVR(t)
	seen := map[string]bool{}
	for _, tc := range []struct {
		cause camera.Cause
		fault cameratest.Fault
	}{
		{camera.CauseServerError, cameratest.Fault{Status: 502}},
		{camera.CauseAuth, cameratest.Fault{Status: 403}},
		{camera.CauseRateLimited, cameratest.Fault{Status: 429, RetryAfter: "50"}},
		{camera.CauseBadPicture, cameratest.Fault{Body: []byte("<html>")}},
		{camera.CauseTimeout, cameratest.Fault{Hang: time.Minute}},
	} {
		nvr.SetFault(cam1, tc.fault)
		_, err := newService(t, nvr, nil).Snapshot(context.Background(), cam1)
		text := camera.PublicError(err)
		if camera.CauseOf(err) != tc.cause || !errors.Is(err, camera.ErrUpstream) || seen[text] || strings.Contains(text, "127.") {
			t.Errorf("%v: err %v, text %q", tc.cause, err, text)
		}
		seen[text] = true
	}
}

// The console is asked only while somebody looks, and Close ends a request
// that hangs.
func TestTheKeeperStops(t *testing.T) {
	t.Parallel()
	nvr := startNVR(t)
	svc := newService(t, nvr, nil)
	nvr.SetFault(cam1, cameratest.Fault{Hang: time.Minute})
	done := make(chan error, 1)
	go func() { _, err := svc.Picture(context.Background(), cam1, anyAge); done <- err }()
	time.Sleep(200 * time.Millisecond)
	start := time.Now()
	svc.Close()
	if err := <-done; !errors.Is(err, camera.ErrClosed) || time.Since(start) > time.Second {
		t.Fatalf("after Close: %v after %v", err, time.Since(start))
	}
	if _, err := svc.Picture(context.Background(), cam2, anyAge); !errors.Is(err, camera.ErrClosed) {
		t.Fatalf("a request after Close = %v", err)
	}
}

func TestConsoleThatStopsAnswering(t *testing.T) {
	t.Parallel()
	nvr, err := cameratest.Start(cameratest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	svc := newService(t, nvr, func(o *camera.Options) { o.SnapshotCache = time.Millisecond })
	if _, console, err := svc.LastCameras(context.Background()); err != nil || !console.OK {
		t.Fatalf("console = %+v, %v", console, err)
	}
	if _, err := svc.Picture(context.Background(), cam1, anyAge); err != nil {
		t.Fatal(err)
	}
	nvr.Close()
	eventually(t, "the console to be called unreachable", 20*time.Second, func() bool {
		if p, err := svc.Picture(context.Background(), cam1, anyAge); err != nil || len(p.Data) == 0 {
			t.Fatalf("the last picture is gone: %v", err)
		}
		list, console, err := svc.LastCameras(context.Background())
		if err != nil || len(list) != 2 {
			t.Fatalf("the last list is gone: %v, %v", list, err)
		}
		return !console.OK && console.Cause != "" && console.Since > 0
	})
	if _, err := svc.Cameras(context.Background()); err == nil {
		t.Fatal("an older client is not told that the console is down")
	}
	if st := svc.Stats(); st.Console.OK || st.Cameras != 2 || st.Watched != 1 {
		t.Fatalf("stats = %+v", st)
	}
}

func TestTheListNamesTheLastDetection(t *testing.T) {
	t.Parallel()
	nvr := startNVR(t)
	svc := newService(t, nvr, nil)
	svc.WatchDetections()
	eventually(t, "the event feed", 5*time.Second, func() bool { return svc.Stats().Events })
	at := time.Now().Add(-3 * time.Second)
	nvr.Detect(cam2, "vehicle", at, false)
	last := func(id string) *camera.Detection {
		list, err := svc.Cameras(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range list {
			if c.ID == id {
				return c.LastDetection
			}
		}
		return nil
	}
	eventually(t, "the detection", 3*time.Second, func() bool { return last(cam2) != nil })
	if d := last(cam2); d.Kind != "vehicle" || d.At != at.UnixMilli() || !d.Active || last(cam1) != nil {
		t.Fatalf("detection = %+v", d)
	}
	// The feed comes back by itself, and nothing is under way meanwhile.
	nvr.DropFeeds()
	eventually(t, "the feed to end", 5*time.Second, func() bool { return !last(cam2).Active })
	eventually(t, "the feed to come back", 10*time.Second, func() bool { return svc.Stats().Events && nvr.Feeds() == 1 })
}
