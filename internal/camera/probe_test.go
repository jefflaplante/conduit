//go:build with_unifi

package camera

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"conduit/internal/camera/cameratest"
)

func probeNVR(t *testing.T, f cameratest.Footage) (*cameratest.NVR, []cameratest.Camera) {
	t.Helper()
	cams := []cameratest.Camera{
		{ID: "cam0000000000000000000002", Name: "Porch", Online: true},
		{ID: "cam0000000000000000000001", Name: "Attic", Online: true},
		{ID: "cam0000000000000000000003", Name: "Shed"},
	}
	nvr, err := cameratest.Start(cameratest.Options{Cameras: cams})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nvr.Close)
	f.Username, f.Password = "viewer", "synthetic-word"
	nvr.SetFootage(f)
	return nvr, cams
}

func runProbe(t *testing.T, nvr *cameratest.NVR, mod func(*ProbeOptions)) (string, error) {
	t.Helper()
	var out strings.Builder
	opt := ProbeOptions{URL: nvr.URL, Username: "viewer", Password: "synthetic-word", InsecureTLS: true, Pause: time.Millisecond, Out: &out}
	if mod != nil {
		mod(&opt)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	err := Probe(ctx, opt)
	return out.String(), err
}

func TestProbeMeasures(t *testing.T) {
	nvr, cams := probeNVR(t, cameratest.Footage{Late: 2 * time.Second})
	nvr.SetFootage(cameratest.Footage{Username: "viewer", Password: "synthetic-word", Late: 2 * time.Second,
		Events: cameratest.PastEvents(cams, 150, 5*time.Minute)})
	out, err := runProbe(t, nvr, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{
		"camera 1: connected, h264, 320x180, records: always, oldest recording 10 days ago", "camera 3: not connected",
		"page 1: 200", "100 events", "page 2: 200", "50 events", "by type: motion 75, smartDetectZone 75", "by camera: camera 1 50, camera 2 50, camera 3 50",
		"Nothing was written to disk.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in the report", want)
		}
	}
	if n := strings.Count(out, ", JPEG "); n != 6 {
		t.Errorf("%d pictures measured, want 5 stills and a thumbnail", n)
	}
	if n := len(regexp.MustCompile(`avc1\.[0-9a-f]{6} \d+x\d+, 10\.00 s long, index first, starts about \+(1|2) s`).FindAllString(out, -1)); n != 3 {
		t.Errorf("%d clips measured, want 3", n)
	}
	// Nothing that says whose cameras these are.
	for _, secret := range []string{"Porch", "Attic", "Shed", "cam00", "127.0.0.1", "viewer", "synthetic-word", "fake-session", "fake-csrf", "past0"} {
		if strings.Contains(out, secret) {
			t.Errorf("the report holds %q", secret)
		}
	}
	// It only reads, and little: one sign-in, cameras, 2 pages, 5, 3 and 4.
	asked := nvr.Asked()
	if len(asked) != 16 {
		t.Errorf("%d requests, want 16: %v", len(asked), asked)
	}
	for i, a := range asked {
		if (i == 0) != strings.HasPrefix(a, "POST /api/auth/login") || i > 0 && !strings.HasPrefix(a, "GET ") {
			t.Errorf("request %d is %s", i, a)
		}
	}
	if t.Failed() {
		t.Log(out)
	}
}

func TestProbeWithoutEventsOrClock(t *testing.T) {
	nvr, _ := probeNVR(t, cameratest.Footage{NoClock: true})
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "still-1.jpg"), []byte("mine"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := runProbe(t, nvr, func(o *ProbeOptions) { o.Save = dir })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out, "offset not stated") != 8 || !strings.Contains(out, "1h00m ago") {
		t.Errorf("report:\n%s", out)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	if mine, _ := os.ReadFile(filepath.Join(dir, "still-1.jpg")); len(files) != 10 || string(mine) != "mine" || !strings.Contains(out, "not saved") {
		t.Errorf("files %v, the one that was there now %q", files, mine)
	}
}

// With exports as a console makes them the report says how they join.
func TestProbeSaysHowExportsJoin(t *testing.T) {
	nvr, cams := probeNVR(t, cameratest.Footage{})
	nvr.SetFootage(cameratest.Footage{Username: "viewer", Password: "synthetic-word", Recording: &cameratest.Recording{OneSize: true},
		Events: cameratest.PastEvents(cams, 20, 5*time.Minute)})
	out, err := runProbe(t, nvr, nil)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`repeats the first's last ([\d.]+) s \(they are [\d.]+ s and ([\d.]+) s longer`).FindStringSubmatch(out)
	// The second export may happen to begin at a keyframe: nothing repeats.
	even := strings.Contains(out, "s and 0.00 s longer than asked)") && strings.Contains(out, "repeats none of the first's pictures")
	if !(even || (m != nil && m[1] == m[2])) || !strings.Contains(out, "in a smaller size: 400") || !strings.Contains(out, "as a time-lapse: 200") || !strings.Contains(out, "of a detection: 200") {
		t.Errorf("%q in\n%s", m, out)
	}
}

func TestProbeRefusals(t *testing.T) {
	nvr, _ := probeNVR(t, cameratest.Footage{Refuse: "MFA_AUTH_REQUIRED"})
	if _, err := runProbe(t, nvr, nil); err == nil || !strings.Contains(err.Error(), "second factor") {
		t.Errorf("err = %v", err)
	}
	if n := len(nvr.Asked()); n != 1 {
		t.Errorf("%d requests after a refused sign-in, want 1", n)
	}
	if _, err := runProbe(t, nvr, func(o *ProbeOptions) { o.Password = "" }); err == nil || !strings.Contains(err.Error(), "cameras.password") {
		t.Errorf("err = %v", err)
	}
	if _, err := runProbe(t, nvr, func(o *ProbeOptions) { o.InsecureTLS = false }); err == nil || !strings.Contains(err.Error(), "certificate") || strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("err = %v", err)
	}
	if _, err := runProbe(t, nvr, func(o *ProbeOptions) { o.URL = "http://nvr.example.com" }); err == nil || !strings.Contains(err.Error(), "https") {
		t.Errorf("err = %v", err)
	}

	nvr, _ = probeNVR(t, cameratest.Footage{Status: map[string]int{"recording-snapshot": 403, "export": 404}})
	out, err := runProbe(t, nvr, nil)
	if err != nil || strings.Count(out, "may lack the right") != 5 || strings.Count(out, "nothing there") != 3 {
		t.Errorf("err = %v, report:\n%s", err, out)
	}

	nvr, _ = probeNVR(t, cameratest.Footage{Status: map[string]int{"recording-snapshot": 429}})
	if out, err := runProbe(t, nvr, nil); !errors.Is(err, errLimited) || len(nvr.Asked()) != 4 {
		t.Errorf("err = %v after %v\n%s", err, nvr.Asked(), out)
	}
}

func TestProbeFollowsNoRedirect(t *testing.T) {
	var reached bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer other.Close()
	console := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer console.Close()
	err := Probe(t.Context(), ProbeOptions{URL: console.URL, Username: "viewer", Password: "synthetic-word"})
	if err == nil || reached {
		t.Errorf("err = %v, the password went to another host: %v", err, reached)
	}
}
