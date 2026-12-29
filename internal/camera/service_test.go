//go:build with_unifi

package camera_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"conduit/internal/camera"
	"conduit/internal/camera/cameratest"
)

const (
	cam1 = "cam0000000000000000000001"
	cam2 = "cam0000000000000000000002"
)

func startNVR(t *testing.T) *cameratest.NVR {
	t.Helper()
	nvr, err := cameratest.Start(cameratest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nvr.Close)
	return nvr
}

func newService(t *testing.T, nvr *cameratest.NVR, mod func(*camera.Options)) *camera.Service {
	t.Helper()
	opt := camera.Options{URL: nvr.URL, APIKey: nvr.APIKey, InsecureTLS: true}
	if mod != nil {
		mod(&opt)
	}
	svc, err := camera.New(opt)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.Close)
	return svc
}

// liveServer serves the service's live route the way the gateway does:
// /<camera id>/<file> or /<camera id>/<quality>/<file>.
func liveServer(t *testing.T, svc *camera.Service) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		quality := ""
		if len(parts) == 3 {
			quality = parts[1]
		}
		svc.ServeLive(w, r, parts[0], quality)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

func eventually(t *testing.T, what string, within time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestCamerasAndFind(t *testing.T) {
	nvr := startNVR(t)
	svc := newService(t, nvr, nil)
	list, err := svc.Cameras(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Name != "Driveway" || list[1].Name != "Front Door" {
		t.Fatalf("cameras = %+v, want two sorted by name", list)
	}
	if !list[0].Online || list[0].State != "connected" {
		t.Fatalf("camera state = %+v", list[0])
	}
	c, err := svc.Find(context.Background(), "front door")
	if err != nil || c.ID != cam1 {
		t.Fatalf("Find by name = %+v, %v", c, err)
	}
	if c, err = svc.Find(context.Background(), cam2); err != nil || c.Name != "Driveway" {
		t.Fatalf("Find by id = %+v, %v", c, err)
	}
	if _, err = svc.Find(context.Background(), "Garage"); !errors.Is(err, camera.ErrNotFound) {
		t.Fatalf("Find unknown = %v, want ErrNotFound", err)
	}
}

func TestWrongKeyIsAnUpstreamErrorWithoutTheAddress(t *testing.T) {
	nvr := startNVR(t)
	svc := newService(t, nvr, func(o *camera.Options) { o.APIKey = "wrong" })
	_, err := svc.Cameras(context.Background())
	if !errors.Is(err, camera.ErrUpstream) {
		t.Fatalf("err = %v, want ErrUpstream", err)
	}
	if strings.Contains(err.Error(), "127.0.0.1") || strings.Contains(err.Error(), "wrong") {
		t.Fatalf("error leaks the address or key: %v", err)
	}
}

func TestSnapshotIsCachedBriefly(t *testing.T) {
	nvr := startNVR(t)
	svc := newService(t, nvr, func(o *camera.Options) { o.SnapshotCache = 300 * time.Millisecond })
	for i := 0; i < 3; i++ {
		data, err := svc.Snapshot(context.Background(), cam1)
		if err != nil {
			t.Fatal(err)
		}
		if len(data) < 3 || data[0] != 0xFF || data[1] != 0xD8 {
			t.Fatalf("snapshot is not a JPEG")
		}
	}
	if n := nvr.Snapshots.Load(); n != 1 {
		t.Fatalf("NVR snapshot requests = %d, want 1 (cached)", n)
	}
	time.Sleep(350 * time.Millisecond)
	if _, err := svc.Snapshot(context.Background(), cam1); err != nil {
		t.Fatal(err)
	}
	if n := nvr.Snapshots.Load(); n != 2 {
		t.Fatalf("NVR snapshot requests after expiry = %d, want 2", n)
	}
}

func TestSnapshotErrors(t *testing.T) {
	nvr := startNVR(t)
	svc := newService(t, nvr, nil)
	if _, err := svc.Snapshot(context.Background(), "../etc"); !errors.Is(err, camera.ErrNotFound) {
		t.Fatalf("bad id = %v, want ErrNotFound", err)
	}
	if _, err := svc.Snapshot(context.Background(), "cam9999999999999999999999"); !errors.Is(err, camera.ErrNotFound) {
		t.Fatalf("unknown id = %v, want ErrNotFound", err)
	}
	nvr.SetOnline(cam2, false)
	if _, err := svc.Snapshot(context.Background(), cam2); !errors.Is(err, camera.ErrOffline) {
		t.Fatalf("offline camera = %v, want ErrOffline", err)
	}
	nvr.Snapshots.Store(0)
	bad := newService(t, func() *cameratest.NVR {
		n, err := cameratest.Start(cameratest.Options{Snapshot: func(string) []byte { return []byte("<html>") }})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(n.Close)
		return n
	}(), nil)
	if _, err := bad.Snapshot(context.Background(), cam1); !errors.Is(err, camera.ErrUpstream) {
		t.Fatalf("non-JPEG body = %v, want ErrUpstream", err)
	}
}

// mediaPlaylist follows the multivariant playlist to the video playlist.
func mediaPlaylist(t *testing.T, base string) (url, body string) {
	t.Helper()
	status, index := get(t, base+"/index.m3u8")
	if status != http.StatusOK || !strings.HasPrefix(index, "#EXTM3U") {
		t.Fatalf("index.m3u8 = %d %q", status, index)
	}
	for _, line := range strings.Split(index, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			url = base + "/" + line
		}
	}
	if url == "" {
		t.Fatalf("no variant in %q", index)
	}
	status, body = get(t, url)
	if status != http.StatusOK {
		t.Fatalf("media playlist = %d %q", status, body)
	}
	return url, body
}

func TestLiveStreamServesFMP4HLS(t *testing.T) {
	t.Parallel()
	nvr := startNVR(t)
	svc := newService(t, nvr, nil)
	srv := liveServer(t, svc)
	base := srv.URL + "/" + cam1

	_, playlist := mediaPlaylist(t, base)
	if !strings.Contains(playlist, "#EXT-X-MAP:URI=") {
		t.Fatalf("media playlist has no init segment (not fMP4):\n%s", playlist)
	}
	var initURI, segURI string
	for _, line := range strings.Split(playlist, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#EXT-X-MAP:URI=") {
			initURI = strings.Trim(strings.TrimPrefix(line, "#EXT-X-MAP:URI="), `"`)
		} else if line != "" && !strings.HasPrefix(line, "#") {
			segURI = line
		}
	}
	status, init := get(t, base+"/"+initURI)
	if status != http.StatusOK || !strings.Contains(init, "ftyp") || !strings.Contains(init, "avc1") {
		t.Fatalf("init segment = %d, %d bytes, want an fMP4 header with H.264", status, len(init))
	}
	status, seg := get(t, base+"/"+segURI)
	if status != http.StatusOK || !strings.Contains(seg, "moof") {
		t.Fatalf("segment %s = %d, %d bytes, want an fMP4 fragment", segURI, status, len(seg))
	}

	// A second viewer shares the relay and the NVR's one stream.
	mediaPlaylist(t, base)
	if svc.ActiveStreams() != 1 || nvr.Plays.Load() != 1 || nvr.Creates.Load() != 1 {
		t.Fatalf("streams=%d plays=%d creates=%d, want 1/1/1", svc.ActiveStreams(), nvr.Plays.Load(), nvr.Creates.Load())
	}
}

func TestLiveStreamStopsWhenIdleAndRestarts(t *testing.T) {
	t.Parallel()
	nvr := startNVR(t)
	svc := newService(t, nvr, func(o *camera.Options) { o.IdleTimeout = time.Second })
	srv := liveServer(t, svc)
	base := srv.URL + "/" + cam1

	mediaPlaylist(t, base)
	if nvr.Viewers() != 1 {
		t.Fatalf("NVR viewers = %d, want 1", nvr.Viewers())
	}
	eventually(t, "the idle relay to stop", 5*time.Second, func() bool {
		return svc.ActiveStreams() == 0 && nvr.Viewers() == 0
	})
	mediaPlaylist(t, base)
	if nvr.Plays.Load() != 2 {
		t.Fatalf("plays = %d, want 2 (restarted on demand)", nvr.Plays.Load())
	}
	// The NVR keeps the stream it made: no second creation.
	if nvr.Creates.Load() != 1 {
		t.Fatalf("creates = %d, want 1", nvr.Creates.Load())
	}
}

func TestLiveStreamCapAndUnknownCamera(t *testing.T) {
	t.Parallel()
	nvr := startNVR(t)
	svc := newService(t, nvr, func(o *camera.Options) { o.MaxStreams = 1 })
	srv := liveServer(t, svc)

	mediaPlaylist(t, srv.URL+"/"+cam1)
	status, body := get(t, srv.URL+"/"+cam2+"/index.m3u8")
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "too many live streams") {
		t.Fatalf("second stream over the cap = %d %q, want 503", status, body)
	}
	if status, _ = get(t, srv.URL+"/cam9999999999999999999999/index.m3u8"); status != http.StatusServiceUnavailable {
		// The cap is checked before the NVR is asked.
		t.Fatalf("unknown camera over the cap = %d, want 503", status)
	}

	svc2 := newService(t, nvr, nil)
	srv2 := liveServer(t, svc2)
	status, body = get(t, srv2.URL+"/cam9999999999999999999999/index.m3u8")
	if status != http.StatusNotFound {
		t.Fatalf("unknown camera = %d %q, want 404", status, body)
	}
	if strings.Contains(body, "127.0.0.1") || strings.Contains(body, "rtsp") {
		t.Fatalf("error body leaks the upstream: %q", body)
	}
	if status, _ = get(t, srv2.URL+"/bad%20id/index.m3u8"); status != http.StatusNotFound {
		t.Fatalf("invalid id = %d, want 404", status)
	}
}

func TestLiveQualities(t *testing.T) {
	t.Parallel()
	nvr := startNVR(t)
	svc := newService(t, nvr, func(o *camera.Options) { o.MaxStreams = 2 })
	srv := liveServer(t, svc)

	mediaPlaylist(t, srv.URL+"/"+cam1)
	mediaPlaylist(t, srv.URL+"/"+cam1+"/medium") // the configured one: the same relay
	if n := svc.ActiveStreams(); n != 1 {
		t.Fatalf("streams = %d, want 1 for the default quality named and unnamed", n)
	}
	mediaPlaylist(t, srv.URL+"/"+cam1+"/high")
	if n := svc.ActiveStreams(); n != 2 {
		t.Fatalf("streams = %d, want one per quality", n)
	}
	if status, _ := get(t, srv.URL+"/"+cam1+"/low/index.m3u8"); status != http.StatusServiceUnavailable {
		t.Fatalf("a third quality over the cap = %d, want 503", status)
	}
	if status, _ := get(t, srv.URL+"/"+cam1+"/best/index.m3u8"); status != http.StatusNotFound {
		t.Fatalf("unknown quality = %d, want 404", status)
	}
}

func TestLiveStreamSurvivesAnNVRDisconnect(t *testing.T) {
	t.Parallel()
	nvr := startNVR(t)
	svc := newService(t, nvr, nil)
	srv := liveServer(t, svc)
	base := srv.URL + "/" + cam1

	mediaPlaylist(t, base)
	nvr.DropViewers()
	eventually(t, "the relay to notice the disconnect", 15*time.Second, func() bool { return svc.ActiveStreams() == 0 })
	mediaPlaylist(t, base)
	if nvr.Plays.Load() != 2 {
		t.Fatalf("plays = %d, want 2", nvr.Plays.Load())
	}
}

func TestOfflineCameraDoesNotStartAndIsRememberedBriefly(t *testing.T) {
	t.Parallel()
	nvr := startNVR(t)
	svc := newService(t, nvr, nil)
	srv := liveServer(t, svc)
	// Make the stream first, then take the camera offline: the fake
	// refuses DESCRIBE for it.
	mediaPlaylist(t, srv.URL+"/"+cam2)
	nvr.SetOnline(cam2, false)
	nvr.DropViewers()
	eventually(t, "the relay to end", 15*time.Second, func() bool { return svc.ActiveStreams() == 0 })

	status, _ := get(t, srv.URL+"/"+cam2+"/index.m3u8")
	if status != http.StatusBadGateway {
		t.Fatalf("offline camera = %d, want 502", status)
	}
	start := time.Now()
	status, _ = get(t, srv.URL+"/"+cam2+"/index.m3u8")
	if status != http.StatusBadGateway || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("retry = %d after %v, want a quick 502 from memory", status, time.Since(start))
	}
}

func TestCloseStopsEveryStream(t *testing.T) {
	t.Parallel()
	nvr := startNVR(t)
	svc := newService(t, nvr, nil)
	srv := liveServer(t, svc)
	mediaPlaylist(t, srv.URL+"/"+cam1)
	mediaPlaylist(t, srv.URL+"/"+cam2)
	if svc.ActiveStreams() != 2 {
		t.Fatalf("streams = %d, want 2", svc.ActiveStreams())
	}
	svc.Close()
	eventually(t, "the NVR sessions to close", 5*time.Second, func() bool { return nvr.Viewers() == 0 })
	if status, _ := get(t, srv.URL+"/"+cam1+"/index.m3u8"); status != http.StatusServiceUnavailable {
		t.Fatalf("after Close = %d, want 503", status)
	}
}

// liveCodecs starts cam1's stream against a fake with the given audio
// track and returns the multivariant playlist, once a media playlist with
// at least one segment exists.
func liveCodecs(t *testing.T, audio string, mod func(*camera.Options)) string {
	t.Helper()
	nvr, err := cameratest.Start(cameratest.Options{Audio: audio})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nvr.Close)
	srv := liveServer(t, newService(t, nvr, mod))
	base := srv.URL + "/" + cam1
	if _, body := mediaPlaylist(t, base); !strings.Contains(body, "#EXTINF") {
		t.Fatalf("media playlist has no segment:\n%s", body)
	}
	_, index := get(t, base+"/index.m3u8")
	return index
}

func TestLiveStreamCarriesAudio(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, audio, want string
		mod               func(*camera.Options)
	}{
		{name: "AAC is passed through", audio: cameratest.AudioAAC, want: "mp4a.40.2"},
		{name: "Opus is passed through", audio: cameratest.AudioOpus, want: "opus"},
		{name: "G.711 plays without sound", audio: cameratest.AudioG711},
		{name: "no microphone", audio: cameratest.AudioNone},
		{name: "no_audio turns it off", audio: cameratest.AudioAAC, mod: func(o *camera.Options) { o.NoAudio = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			index := liveCodecs(t, tc.audio, tc.mod)
			if !strings.Contains(index, "avc1.") {
				t.Fatalf("no video in the playlist:\n%s", index)
			}
			hasAudio := strings.Contains(index, "mp4a.") || strings.Contains(strings.ToLower(index), "opus")
			if tc.want == "" && hasAudio {
				t.Fatalf("audio is relayed, want video only:\n%s", index)
			}
			if tc.want != "" && !strings.Contains(strings.ToLower(index), strings.ToLower(tc.want)) {
				t.Fatalf("playlist does not list %s:\n%s", tc.want, index)
			}
		})
	}
}

func TestAStreamAddressIsKnownAhead(t *testing.T) {
	t.Parallel()
	nvr := startNVR(t)
	svc := newService(t, nvr, func(o *camera.Options) { o.IdleTimeout = time.Second })
	srv := liveServer(t, svc)
	base := srv.URL + "/" + cam1
	mediaPlaylist(t, base) // the console makes the stream
	asked := nvr.AddressAsks.Load()
	eventually(t, "the relay to stop", 5*time.Second, func() bool { return svc.ActiveStreams() == 0 })
	mediaPlaylist(t, base)
	if nvr.AddressAsks.Load() != asked {
		t.Fatal("the address was asked for again")
	}

	// Somebody looks at the pictures of the other camera: its address is
	// asked for once, and no stream made.
	creates := nvr.Creates.Load()
	for range 3 {
		if _, err := svc.Snapshot(context.Background(), cam2); err != nil {
			t.Fatal(err)
		}
	}
	eventually(t, "the address ahead", 6*time.Second, func() bool { return nvr.AddressAsks.Load() == asked+1 })
	if nvr.Creates.Load() != creates {
		t.Fatal("a stream was made ahead")
	}
}

func TestASharpPictureComesFirstAndIsOptional(t *testing.T) {
	sharp := true
	nvr, err := cameratest.Start(cameratest.Options{SharpSnapshot: func(string) []byte { return []byte{0xff, 0xd8, 0xff, 1} }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nvr.Close)
	svc := newService(t, nvr, nil)
	ask := func(id string) []byte {
		p, err := svc.Picture(context.Background(), id, camera.PictureOptions{Sharp: sharp, AnyAge: true, Width: 1920})
		if err != nil {
			t.Fatal(err)
		}
		return p.Data
	}
	done := make(chan int)
	for range 4 {
		go func() { done <- len(ask(cam1)) }()
	}
	for range 4 {
		if n := <-done; n != 4 {
			t.Fatalf("%d bytes, want the sharp picture", n)
		}
	}
	if nvr.SharpSnapshots.Load() != 1 || nvr.Snapshots.Load() != 0 {
		t.Fatalf("%d sharp and %d other requests, want 1 and 0", nvr.SharpSnapshots.Load(), nvr.Snapshots.Load())
	}

	// A camera without one gives the ordinary picture, and is not asked
	// again each time.
	plain := startNVR(t)
	svc = newService(t, plain, nil)
	for range 3 {
		if len(ask(cam1)) <= 4 {
			t.Fatal("no picture")
		}
	}
	if n := plain.SharpSnapshots.Load(); n != 1 {
		t.Fatalf("asked %d times for a sharp picture there is not", n)
	}
}
