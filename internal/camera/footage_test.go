//go:build with_unifi

package camera

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/pmp4"
	_ "modernc.org/sqlite"

	"conduit/internal/camera/cameratest"
	"conduit/internal/camera/detections"
	"conduit/internal/database"
)

const recCam = "cam0000000000000000000001"

func footageNVR(t *testing.T, rec cameratest.Recording, mod func(*cameratest.Footage)) (*cameratest.NVR, *Footage) {
	t.Helper()
	nvr, err := cameratest.Start(cameratest.Options{Cameras: []cameratest.Camera{{ID: recCam, Name: "Porch", Online: true}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nvr.Close)
	f := cameratest.Footage{Username: "viewer", Password: "synthetic-word", Recording: &rec}
	if mod != nil {
		mod(&f)
	}
	nvr.SetFootage(f)
	s, err := New(Options{URL: nvr.URL, APIKey: nvr.APIKey, InsecureTLS: true, Username: "viewer", Password: "synthetic-word"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	s.keep.mu.Lock()
	s.keep.pace.rate, s.keep.pace.changed = 200, time.Now().Add(time.Hour)
	s.keep.mu.Unlock()
	return nvr, s.Footage()
}

// shown is one picture as a player gets it.
type shown struct {
	stream time.Duration // on the player's clock
	clock  time.Time     // what the playlist says the time is
	real   time.Time     // what the picture shows
	fresh  bool          // the first after a discontinuity
}

var segmentLine = regexp.MustCompile(`(?m)^(#EXT-X-DISCONTINUITY\n)?(?:#EXT-X-MAP:URI="(init\d+\.mp4)"\n)?#EXT-X-PROGRAM-DATE-TIME:(\S+)\n#EXTINF:([\d.]+),\nseg(\d+)\.m4s$`)

type watcher struct {
	t       *testing.T
	f       *Footage
	info    PlayInfo
	next    int
	scale   map[int]uint32
	frames  []shown
	soundTo uint64
	ended   bool
}

func (w *watcher) get(file string) []byte {
	w.t.Helper()
	rec := httptest.NewRecorder()
	w.f.ServePlayback(rec, httptest.NewRequest(http.MethodGet, "/", nil), recCam, w.info.Session, file)
	if rec.Code != http.StatusOK {
		w.t.Fatalf("%s: status %d %s", file, rec.Code, rec.Body)
	}
	return rec.Body.Bytes()
}

// watch reads the stream like a player until it has seen length of it.
func (w *watcher) watch(length time.Duration) {
	w.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !w.ended {
		list := string(w.get("index.m3u8"))
		for _, m := range segmentLine.FindAllStringSubmatch(list, -1) {
			n, _ := strconv.Atoi(m[5])
			if m[2] != "" {
				var init fmp4.Init
				if err := init.Unmarshal(bytes.NewReader(w.get(m[2]))); err != nil {
					w.t.Fatal(err)
				}
				w.scale = map[int]uint32{}
				for _, tr := range init.Tracks {
					w.scale[tr.ID] = tr.TimeScale
				}
			}
			if n < w.next {
				continue
			}
			if n > w.next {
				w.t.Fatalf("segment %d after %d", n, w.next-1)
			}
			w.next++
			clock, err := time.Parse(time.RFC3339, m[3])
			if err != nil {
				w.t.Fatal(err)
			}
			w.segment(w.get("seg"+m[5]+".m4s"), clock, m[1] != "")
		}
		w.ended = strings.Contains(list, "#EXT-X-ENDLIST")
		if len(w.frames) > 0 && w.frames[len(w.frames)-1].stream-w.frames[0].stream >= length {
			return
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("no more pictures after %d", len(w.frames))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (w *watcher) segment(body []byte, clock time.Time, fresh bool) {
	w.t.Helper()
	var parts fmp4.Parts
	if err := parts.Unmarshal(body); err != nil {
		w.t.Fatal(err)
	}
	for _, part := range parts {
		for _, tr := range part.Tracks {
			at := tr.BaseTime
			if tr.ID == audioTrackID {
				if w.soundTo != 0 && !fresh && at != w.soundTo {
					w.t.Errorf("the sound jumps by %d units", int64(at)-int64(w.soundTo))
				}
				for _, s := range tr.Samples {
					at += uint64(s.Duration)
				}
				w.soundTo = at
				continue
			}
			for i, s := range tr.Samples {
				realTime, ok := cameratest.FrameTime(s.Payload)
				if !ok {
					w.t.Fatal("a picture without a number")
				}
				w.frames = append(w.frames, shown{stream: unitsToTime(int64(at), int64(w.scale[tr.ID])),
					clock: clock.Add(unitsToTime(int64(at-tr.BaseTime), int64(w.scale[tr.ID]))), real: realTime, fresh: fresh && i == 0})
				at += uint64(s.Duration)
			}
		}
	}
}

func play(t *testing.T, f *Footage, at time.Time, quality string) *watcher {
	t.Helper()
	info, err := f.Play(t.Context(), recCam, PlayOptions{At: at, Quality: quality, Client: "one"})
	if err != nil {
		t.Fatal(err)
	}
	return &watcher{t: t, f: f, info: info}
}

// check proves that no picture is left out, shown twice or given a wrong
// time.
func (w *watcher) check(tolerance time.Duration) {
	w.t.Helper()
	const step = 100 * time.Millisecond // the fake's 10 pictures a second
	for i, p := range w.frames {
		if d := p.clock.Sub(p.real).Abs(); d > tolerance {
			w.t.Fatalf("picture %d of %v is said to be of %v", i, p.real, p.clock)
		}
		if i == 0 {
			continue
		}
		if d := p.stream - w.frames[i-1].stream; d < step-time.Millisecond || d > step+time.Millisecond {
			w.t.Fatalf("picture %d comes %v after the one before", i, d)
		}
		if d := p.real.Sub(w.frames[i-1].real); !p.fresh && (d < step-time.Millisecond || d > step+time.Millisecond) {
			w.t.Fatalf("picture %d shows a moment %v after the one before", i, d)
		}
	}
}

func TestPlaybackIsWithoutGaps(t *testing.T) {
	_, f := footageNVR(t, cameratest.Recording{}, nil)
	for _, off := range []time.Duration{0, 1300 * time.Millisecond, 2900 * time.Millisecond} {
		at := time.Now().Add(-time.Hour).Truncate(3 * time.Second).Add(off)
		w := play(t, f, at, "high")
		w.watch(50 * time.Second)
		w.check(110 * time.Millisecond)
		// What the player shows first is what was asked for.
		start := w.frames[0].stream + time.Duration(w.info.Skip*float64(time.Second))
		i := slices.IndexFunc(w.frames, func(s shown) bool { return s.stream >= start-time.Millisecond })
		if d := w.frames[i].real.Sub(at).Abs(); d > 200*time.Millisecond {
			t.Errorf("asked for +%v, shown %v away", off, d)
		}
		if w.info.Start != at.UnixMilli() || !w.info.Audio || w.soundTo == 0 || w.info.Width == 0 || w.info.Codec != "h264" {
			t.Errorf("info %+v", w.info)
		}
	}
}

func TestPlaybackOfFilesThatEndLate(t *testing.T) {
	_, f := footageNVR(t, cameratest.Recording{EndsLate: true}, nil)
	at := time.Now().Add(-time.Hour).Truncate(3 * time.Second)
	w := play(t, f, at, "high")
	w.watch(50 * time.Second)
	// The first files are taken for ones that began early; the joins prove
	// otherwise. No picture may be lost over it.
	for i := range w.frames[1:] {
		if d := w.frames[i+1].real.Sub(w.frames[i].real); d < 99*time.Millisecond || d > 101*time.Millisecond {
			t.Fatalf("picture %d shows a moment %v after the one before", i+1, d)
		}
	}
	w = play(t, f, at.Add(-time.Minute), "high")
	w.watch(30 * time.Second)
	w.check(110 * time.Millisecond)
}

func TestPlaybackSkipsWhatIsMissing(t *testing.T) {
	base := time.Now().Add(-2 * time.Hour).Truncate(3 * time.Second)
	missing := []cameratest.Period{
		{From: base.Add(17 * time.Second), To: base.Add(24 * time.Second)},                     // within one export
		{From: base.Add(40 * time.Second), To: base.Add(3*time.Minute + 700*time.Millisecond)}, // over several
	}
	for _, one := range []bool{false, true} {
		_, f := footageNVR(t, cameratest.Recording{Missing: missing, OneSize: one}, nil)
		w := play(t, f, base, "low")
		w.watch(60 * time.Second)
		for i, p := range w.frames {
			// Around a hole inside a file the file does not say where the
			// hole is: only the pictures' order counts there.
			if i > 0 && !p.real.After(w.frames[i-1].real) {
				t.Fatalf("picture %d goes back in time", i)
			}
		}
		last := w.frames[len(w.frames)-1]
		if last.clock.Sub(last.real).Abs() > 110*time.Millisecond {
			t.Errorf("after the holes the time is off by %v", last.clock.Sub(last.real))
		}
		cams, err := f.Cameras(t.Context())
		if err != nil || len(cams[0].Gaps) == 0 {
			t.Fatalf("gaps %+v, %v", cams, err)
		}
		big := cams[0].Gaps[len(cams[0].Gaps)-1]
		if d := time.UnixMilli(big.From).Sub(missing[1].From).Abs(); d > 3*time.Second {
			t.Errorf("the hole begins %v away", d)
		}
		if d := time.UnixMilli(big.To).Sub(missing[1].To).Abs(); d > 3500*time.Millisecond {
			t.Errorf("the hole ends %v away", d)
		}
	}
	// Asked for a moment that is missing.
	_, f := footageNVR(t, cameratest.Recording{Missing: missing}, nil)
	w := play(t, f, base.Add(time.Minute), "high")
	if d := time.UnixMilli(w.info.Start).Sub(missing[1].To); d < 0 || d > 3500*time.Millisecond || w.info.Asked != base.Add(time.Minute).UnixMilli() {
		t.Errorf("starts %v after the hole", d)
	}
	w.watch(5 * time.Second)
	w.check(110 * time.Millisecond)
}

func TestPlaybackOfNothing(t *testing.T) {
	_, f := footageNVR(t, cameratest.Recording{Missing: []cameratest.Period{{To: time.Now().Add(time.Hour)}}}, nil)
	if _, err := f.Play(t.Context(), recCam, PlayOptions{At: time.Now().Add(-10 * time.Minute)}); !errors.Is(err, ErrNoFootage) {
		t.Errorf("got %v", err)
	}
	if _, err := f.Play(t.Context(), recCam, PlayOptions{At: time.Now()}); !errors.Is(err, ErrTooRecent) {
		t.Errorf("got %v", err)
	}
}

func TestPlaybackStopsWithItsViewer(t *testing.T) {
	nvr, f := footageNVR(t, cameratest.Recording{}, nil)
	at := time.Now().Add(-time.Hour)
	first := play(t, f, at, "high")
	time.Sleep(500 * time.Millisecond)
	if n := strings.Count(strings.Join(nvr.Asked(), "\n"), "video/export"); n > 6 {
		t.Errorf("%d exports for a viewer who has seen nothing", n)
	}
	second := play(t, f, at.Add(time.Minute), "high") // the same client
	if f.session(recCam, first.info.Session) != nil {
		t.Error("the first stream goes on")
	}
	f.Stop(recCam, second.info.Session)
	eventually(t, func() bool { return f.Playing() == 0 })
	for i := range maxPlaybacks {
		if _, err := f.Play(t.Context(), recCam, PlayOptions{At: at, Client: fmt.Sprint("viewer", i)}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.Play(t.Context(), recCam, PlayOptions{At: at, Client: "more"}); !errors.Is(err, ErrBusy) {
		t.Errorf("one too many: %v", err)
	}
}

func eventually(t *testing.T, ok func() bool) {
	t.Helper()
	for range 200 {
		if ok() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("it did not come to that")
}

func TestPlaybackKeepsItsWindow(t *testing.T) {
	_, f := footageNVR(t, cameratest.Recording{}, nil)
	w := play(t, f, time.Now().Add(-time.Hour), "high")
	w.watch(2 * time.Minute)
	p := f.session(recCam, w.info.Session)
	p.mu.Lock()
	defer p.mu.Unlock()
	if held := p.made - p.segments[0].from; held > playAhead+playBehind+chunkLength+5*time.Second || !p.segments[0].key {
		t.Errorf("%v held, begins with a keyframe: %v", held, p.segments[0].key)
	}
	if p.breaks != 0 {
		t.Errorf("%d breaks", p.breaks)
	}
}

func TestFootageSession(t *testing.T) {
	nvr, f := footageNVR(t, cameratest.Recording{}, nil)
	logins := func() int { return strings.Count(strings.Join(nvr.Asked(), "\n"), "/api/auth/login") }
	at := time.Now().Add(-time.Hour)
	if _, _, err := f.Still(t.Context(), recCam, at, 640, ""); err != nil {
		t.Fatal(err)
	}
	// An hour later the session has run out.
	f.now = func() time.Time { return time.Now().Add(time.Hour) }
	nvr.ExpireSession()
	if _, _, err := f.Still(t.Context(), recCam, at.Add(time.Minute), 640, ""); err != nil {
		t.Fatal(err)
	}
	if n := logins(); n != 2 || f.State() != "ok" {
		t.Errorf("%d sign-ins, %s", n, f.State())
	}
}

func TestFootageRefusedIsLeftAlone(t *testing.T) {
	nvr, f := footageNVR(t, cameratest.Recording{}, func(f *cameratest.Footage) { f.Password = "another" })
	for i := range 5 {
		if _, _, err := f.Still(t.Context(), recCam, time.Now().Add(-time.Hour-time.Duration(i)*time.Minute), 640, ""); !errors.Is(err, ErrFootageRefused) {
			t.Fatalf("got %v", err)
		}
	}
	if len(nvr.Asked()) != 1 || f.State() != "refused" {
		t.Errorf("%d requests, %s", len(nvr.Asked()), f.State())
	}
	// Later once more, and then not for longer.
	f.now = func() time.Time { return time.Now().Add(refusedFirst + time.Second) }
	for range 3 {
		_, _ = f.Cameras(t.Context())
	}
	if len(nvr.Asked()) != 2 {
		t.Errorf("%d requests", len(nvr.Asked()))
	}
}

// A refusal for recorded video slows every request to the console down, and
// nothing is asked during the pause.
func TestFootageOverTheLimit(t *testing.T) {
	nvr, f := footageNVR(t, cameratest.Recording{}, func(f *cameratest.Footage) { f.Status = map[string]int{"recording-snapshot": 429} })
	f.keep.mu.Lock()
	before := f.keep.pace.rate
	f.keep.mu.Unlock()
	if _, _, err := f.Still(t.Context(), recCam, time.Now().Add(-time.Hour), 640, ""); causeOf(err) != CauseRateLimited {
		t.Fatalf("got %v", err)
	}
	f.keep.mu.Lock()
	rate, pause := f.keep.pace.rate, time.Until(f.keep.pace.gate())
	f.keep.mu.Unlock()
	if rate >= before || pause <= 0 {
		t.Errorf("rate %v after %v, pause %v", rate, before, pause)
	}
	asked := len(nvr.Asked())
	ctx, cancel := context.WithTimeout(t.Context(), pause/2)
	defer cancel()
	if _, _, err := f.Still(ctx, recCam, time.Now().Add(-2*time.Hour), 640, ""); err == nil {
		t.Error("a still during the pause")
	}
	if n := len(nvr.Asked()); n != asked {
		t.Errorf("%d requests during the pause", n-asked)
	}
	if f.State() != "ok" {
		t.Errorf("state %s: the sign-in is good", f.State())
	}
}

func signIns(nvr *cameratest.NVR) int {
	return strings.Count(strings.Join(nvr.Asked(), "\n"), "/api/auth/login")
}

// One thing the user may not see does not take the rest away, whichever of
// the two refusals the console uses for it.
func TestFootageRefusedInPart(t *testing.T) {
	const other = "cam0000000000000000000002"
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		nvr, f := footageNVR(t, cameratest.Recording{}, func(f *cameratest.Footage) {
			f.Deny = func(path string, q url.Values) int {
				if strings.HasSuffix(path, "/thumbnail") || strings.Contains(path, other) || q.Get("camera") == other {
					return status
				}
				return 0
			}
		})
		var log bytes.Buffer
		f.log = slog.New(slog.NewTextHandler(&log, nil))
		at := time.Now().Add(-time.Hour)
		for range 3 {
			if _, err := f.Thumbnail(t.Context(), "event0000000000000000001"); !errors.Is(err, ErrFootageDenied) {
				t.Errorf("%d thumbnail: %v", status, err)
			}
		}
		if _, _, err := f.Still(t.Context(), other, at, 640, ""); !errors.Is(err, ErrFootageDenied) {
			t.Errorf("%d still: %v", status, err)
		}
		for _, quality := range []string{"high", "medium"} {
			if _, err := f.export(t.Context(), other, quality, at, at.Add(10*time.Second), clipLimit); !errors.Is(err, ErrFootageDenied) {
				t.Errorf("%d export: %v", status, err)
			}
		}
		if _, _, err := f.Still(t.Context(), recCam, at, 640, ""); err != nil {
			t.Errorf("%d the other camera: %v", status, err)
		}
		if _, err := f.export(t.Context(), recCam, "medium", at, at.Add(10*time.Second), clipLimit); err != nil {
			t.Errorf("%d the other camera: %v", status, err)
		}
		if f.State() != "ok" || signIns(nvr) != 1 {
			t.Errorf("%d: state %s, %d sign-ins", status, f.State(), signIns(nvr))
		}
		if n := strings.Count(log.String(), "request=thumbnail"); n != 1 || !strings.Contains(log.String(), fmt.Sprintf(`request="export, channel 0" status=%d`, status)) {
			t.Errorf("%d: %d lines for thumbnails in\n%s", status, n, &log)
		}
		if strings.Contains(log.String(), "event0000") || strings.Contains(log.String(), "cam0000") {
			t.Errorf("an id in\n%s", &log)
		}
	}
}

// Where the user may not export the smaller size, the full one is played.
func TestFootageSmallSizeRefused(t *testing.T) {
	nvr, f := footageNVR(t, cameratest.Recording{}, func(f *cameratest.Footage) {
		f.Deny = func(path string, q url.Values) int {
			if path == "video/export" && q.Get("channel") != "0" {
				return http.StatusForbidden
			}
			return 0
		}
	})
	at := time.Now().Add(-time.Hour)
	c, err := f.Clip(t.Context(), recCam, "medium", at, at.Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
	for i := range 4 {
		from := at.Add(time.Duration(i) * time.Minute)
		if _, err := f.export(t.Context(), recCam, "medium", from, from.Add(10*time.Second), clipLimit); err != nil {
			t.Fatal(err)
		}
	}
	// Asked for by the clip and twice more, then no longer.
	small := 0
	for _, r := range nvr.Asked() {
		if strings.Contains(r, "video/export") && !strings.Contains(r, "channel=0") {
			small++
		}
	}
	if small != 3 || f.State() != "ok" {
		t.Errorf("%d requests for the small size, state %s", small, f.State())
	}
}

// Many requests at once when the session has run out: one sign-in, and
// nobody is taken for refused.
func TestFootageSessionEndsUnderMany(t *testing.T) {
	nvr, f := footageNVR(t, cameratest.Recording{}, nil)
	if _, err := f.Cameras(t.Context()); err != nil {
		t.Fatal(err)
	}
	for round := range 10 {
		f.mu.Lock()
		f.signed = f.signed.Add(-time.Hour)
		f.mu.Unlock()
		nvr.ExpireSession()
		before := signIns(nvr)
		got := make(chan error, 12)
		for i := range 12 {
			go func() {
				_, _, err := f.Still(t.Context(), recCam, time.Now().Add(-time.Duration(round*12+i+60)*time.Minute), 640, "")
				got <- err
			}()
		}
		for range 12 {
			if err := <-got; err != nil {
				t.Errorf("round %d: %v", round, err)
			}
		}
		if n := signIns(nvr) - before; n != 1 || f.State() != "ok" {
			t.Errorf("round %d: %d sign-ins, state %s", round, n, f.State())
		}
	}
}

// A late answer of an old session does not spoil the new one.
func TestPrivateAPIKeepsSessionsApart(t *testing.T) {
	p, err := newPrivateAPI("https://192.0.2.1", true, "")
	if err != nil {
		t.Fatal(err)
	}
	old := p.session
	p.forget()
	p.cookies["TOKEN"] = "new"
	p.keepSession(&http.Response{Header: http.Header{"Set-Cookie": {"TOKEN=old"}, "X-Csrf-Token": {"old"}}}, old)
	if p.cookies["TOKEN"] != "new" || p.csrf != "" {
		t.Errorf("%v %q", p.cookies, p.csrf)
	}
	p.keepSession(&http.Response{Header: http.Header{"Set-Cookie": {"TOKEN=newer"}}}, p.session)
	if p.cookies["TOKEN"] != "newer" {
		t.Errorf("%v", p.cookies)
	}
}

// A session refused although the sign-in was good: no storm of sign-ins,
// and another try soon.
func TestFootageSessionRefused(t *testing.T) {
	nvr, f := footageNVR(t, cameratest.Recording{}, func(f *cameratest.Footage) { f.Status = map[string]int{"cameras": 401} })
	for range 4 {
		if _, err := f.Cameras(t.Context()); !errors.Is(err, ErrFootageRefused) {
			t.Fatalf("got %v", err)
		}
	}
	if signIns(nvr) != 1 || f.State() != "refused" {
		t.Errorf("%d sign-ins, %s", signIns(nvr), f.State())
	}
	nvr.SetFootage(cameratest.Footage{Username: "viewer", Password: "synthetic-word", Recording: &cameratest.Recording{}})
	f.now = func() time.Time { return time.Now().Add(rejectedFirst + time.Second) }
	if _, err := f.Cameras(t.Context()); err != nil || f.State() != "ok" {
		t.Errorf("later: %v, %s", err, f.State())
	}
}

func TestFootageInANewShape(t *testing.T) {
	nvr, f := footageNVR(t, cameratest.Recording{}, func(f *cameratest.Footage) { f.Status = map[string]int{"cameras": 500} })
	if _, err := f.Cameras(t.Context()); err == nil {
		t.Error("no error")
	}
	nvr.SetFootage(cameratest.Footage{Username: "viewer", Password: "synthetic-word", Status: map[string]int{"cameras": 403}})
	if _, err := f.Cameras(t.Context()); !errors.Is(err, ErrFootageNoRight) || f.State() != "no_right" {
		t.Errorf("%v, %s", err, f.State())
	}
}

func TestStillsOfThePast(t *testing.T) {
	nvr, f := footageNVR(t, cameratest.Recording{Missing: []cameratest.Period{{From: time.Now().Add(-3 * time.Hour), To: time.Now().Add(-2 * time.Hour)}}}, nil)
	at := time.Now().Add(-time.Hour)
	for range 3 {
		data, taken, err := f.Still(t.Context(), recCam, at, 640, "me")
		if err != nil || len(data) == 0 || !taken.Equal(at.Truncate(time.Second)) {
			t.Fatalf("%d bytes of %v, %v", len(data), taken, err)
		}
	}
	if n := strings.Count(strings.Join(nvr.Asked(), "\n"), "recording-snapshot"); n != 1 {
		t.Errorf("asked %d times", n)
	}
	if _, _, err := f.Still(t.Context(), recCam, time.Now().Add(-150*time.Minute), 640, ""); !errors.Is(err, ErrNoFootage) {
		t.Errorf("missing: %v", err)
	}
}

// Only the newest wish of a client that scrubs is worth a request.
func TestStillsWhileScrubbing(t *testing.T) {
	nvr, f := footageNVR(t, cameratest.Recording{}, nil)
	if _, err := f.Cameras(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.keep.mu.Lock()
	f.keep.pace.rate, f.keep.pace.next = 5, time.Now().Add(400*time.Millisecond)
	f.keep.mu.Unlock()
	at := time.Now().Add(-time.Hour)
	got := make(chan error, 20)
	for i := range 20 {
		go func() {
			_, _, err := f.Still(t.Context(), recCam, at.Add(time.Duration(i)*time.Minute), 640, "me")
			got <- err
		}()
		time.Sleep(5 * time.Millisecond)
	}
	good := 0
	for range 20 {
		switch err := <-got; {
		case err == nil:
			good++
		case !errors.Is(err, ErrSuperseded):
			t.Errorf("got %v", err)
		}
	}
	if n := strings.Count(strings.Join(nvr.Asked(), "\n"), "recording-snapshot"); good != 1 || n != 1 {
		t.Errorf("%d pictures, %d requests", good, n)
	}
}

func TestClip(t *testing.T) {
	_, f := footageNVR(t, cameratest.Recording{}, nil)
	from := time.Now().Add(-time.Hour)
	c, err := f.Clip(t.Context(), recCam, "high", from, from.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Clip(t.Context(), recCam, "high", from, from.Add(time.Minute)); !errors.Is(err, ErrBusy) {
		t.Errorf("two at once: %v", err)
	}
	var out bytes.Buffer
	if err := c.Write(&out); err != nil {
		t.Fatal(err)
	}
	c.Close()
	info, err := readClip(out.Bytes())
	if err != nil || !info.IndexFirst || info.Length < 59*time.Second || info.Length > 64*time.Second || info.Audio == "" {
		t.Errorf("%+v, %v", info, err)
	}
	var p pmp4.Presentation
	if err := p.Unmarshal(bytes.NewReader(out.Bytes())); err != nil {
		t.Fatal(err)
	}
	first, _ := p.Tracks[0].Samples[0].GetPayload()
	if shows, ok := cameratest.FrameTime(first); !ok || shows.Sub(c.Start).Abs() > 110*time.Millisecond {
		t.Errorf("begins at %v, says %v", shows, c.Start)
	}
	if _, err := f.Clip(t.Context(), recCam, "high", from, from.Add(MaxClip+time.Second)); err == nil {
		t.Error("too long a clip")
	}
}

func pastRecorder(t *testing.T) *detections.Recorder {
	t.Helper()
	db, err := sql.Open("sqlite", database.BuildDSN(filepath.Join(t.TempDir(), "g.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := database.RunMigrations(db); err != nil {
		t.Fatal(err)
	}
	rec, err := detections.Start(context.Background(), detections.Options{DB: db, Dir: t.TempDir(),
		Fetch: func(context.Context, string) ([]byte, error) { return cameratest.SampleJPEG(), nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rec.Close)
	return rec
}

func TestBackfill(t *testing.T) {
	cams := []cameratest.Camera{{ID: recCam}}
	events := cameratest.PastEvents(cams, 700, 10*time.Minute)
	nvr, f := footageNVR(t, cameratest.Recording{}, func(f *cameratest.Footage) {
		f.Events, f.SlowFirst, f.Oldest = events, 200*time.Millisecond, time.Now().Add(-100*time.Hour)
	})
	f.fillPause = time.Millisecond
	rec := pastRecorder(t)
	ctx := t.Context()
	n, err := f.fill(ctx, rec)
	// Every second event is only motion; 100 hours hold 600 of them.
	if err != nil || n < 298 || n > 302 {
		t.Fatalf("%d new, %v", n, err)
	}
	pages := strings.Count(strings.Join(nvr.Asked(), "\n"), "/events?")
	if n, err := f.fill(ctx, rec); n != 0 || err != nil {
		t.Errorf("again: %d new, %v", n, err)
	}
	if again := strings.Count(strings.Join(nvr.Asked(), "\n"), "/events?") - pages; again != 0 {
		t.Errorf("%d pages read again", again)
	}
	now := time.Now().UnixMilli()
	spans, err := rec.Watched(ctx, now-(99*time.Hour).Milliseconds(), now-(2*time.Minute).Milliseconds())
	if err != nil || len(spans) != 1 {
		t.Errorf("known: %v, %v", spans, err)
	}
	page, err := rec.List(ctx, detections.Query{Limit: 1})
	if err != nil || len(page.Detections) != 1 || !page.Detections[0].Still || page.Detections[0].End == 0 {
		t.Fatalf("%+v, %v", page, err)
	}
	id := page.Detections[0].ID
	if data, err := rec.Still(ctx, id); err != nil || len(data) == 0 {
		t.Errorf("the console's picture: %v", err)
	}
	if tot, err := rec.Totals(ctx); err != nil || tot.Stills != 1 {
		t.Errorf("%+v, %v", tot, err)
	}
}

func TestReadMovieRefusesNonsense(t *testing.T) {
	nvr, f := footageNVR(t, cameratest.Recording{}, nil)
	_ = nvr
	from := time.Now().Add(-time.Hour)
	a, err := f.ask(t.Context(), "video/export", map[string][]string{"camera": {recCam}, "channel": {"0"},
		"start": {queryTime(from)}, "end": {queryTime(from.Add(2 * time.Second))}}, clipLimit, true)
	if err != nil {
		t.Fatal(err)
	}
	body := a.Body
	if _, err := readMovie(bytes.NewReader(body), int64(len(body))); err != nil {
		t.Fatal(err)
	}
	moov := bytes.LastIndex(body, []byte("moov"))
	for i := moov; i < len(body); i++ {
		bad := slices.Clone(body)
		bad[i] ^= 0xff
		if m, err := readMovie(bytes.NewReader(bad), int64(len(bad))); err == nil {
			for _, s := range m.video.samples {
				_, _ = m.read(s)
			}
			_ = m.video.length()
		}
	}
	for n := range 40 {
		_, _ = readMovie(io.NewSectionReader(bytes.NewReader(body), 0, int64(len(body)*n/40)), int64(len(body)*n/40))
	}
}

// The small pictures of a day come from disk the second time, and go with
// the recordings.
func TestFootageStrip(t *testing.T) {
	nvr, f := footageNVR(t, cameratest.Recording{}, nil)
	f.StripRoot = filepath.Join(t.TempDir(), "camera-stills")
	at := time.Now().Add(-5 * time.Hour)
	stills := func() int { return strings.Count(strings.Join(nvr.Asked(), "\n"), "recording-snapshot") }
	for range 3 {
		data, taken, err := f.StripStill(t.Context(), recCam, at)
		if err != nil || len(data) == 0 || !taken.Equal(at.Truncate(StripStep)) {
			t.Fatalf("%v, taken %v", err, taken)
		}
	}
	if stills() != 1 {
		t.Errorf("%d requests", stills())
	}
	if _, _, err := f.StripStill(t.Context(), recCam, at.Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := f.StripStill(t.Context(), recCam, time.Now().Add(StripStep)); !errors.Is(err, ErrTooRecent) {
		t.Errorf("the future: %v", err)
	}
	if _, _, err := f.StripStill(t.Context(), "../x", at); !errors.Is(err, ErrNotFound) {
		t.Errorf("a path: %v", err)
	}
	entries, err := os.ReadDir(f.stripDir())
	if err != nil || len(entries) != 2 {
		t.Fatalf("%v %v", entries, err)
	}
	for _, path := range []string{f.StripRoot, f.stripDir(), filepath.Join(f.stripDir(), entries[0].Name())} {
		if info, err := os.Stat(path); err != nil || info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s: %v %v", path, info.Mode(), err)
		}
	}
	if err := os.WriteFile(filepath.Join(f.stripDir(), "mine.txt"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cutoff := time.Now().Add(-10 * time.Hour)
	for _, want := range []struct {
		dry  bool
		gone int
	}{{true, 1}, {false, 1}, {false, 0}} {
		if n, err := f.PruneStrip(cutoff, want.dry); n != want.gone || err != nil {
			t.Errorf("dry %v: %d gone, %v", want.dry, n, err)
		}
	}
	// The console has deleted the rest.
	f.mu.Lock()
	f.cams = []RecordedCamera{{ID: recCam, From: time.Now().UnixMilli()}}
	f.mu.Unlock()
	if n, err := f.PruneStrip(cutoff, false); n != 1 || err != nil {
		t.Errorf("%d gone, %v", n, err)
	}
	if entries, _ := os.ReadDir(f.stripDir()); len(entries) != 1 {
		t.Errorf("left: %v", entries)
	}
}

// A small picture waits while others ask, but not for ever.
func TestStripGivesWay(t *testing.T) {
	_, f := footageNVR(t, cameratest.Recording{}, nil)
	if _, err := f.Cameras(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		for f.keep.turn(ctx, true) == nil {
		}
	}()
	time.Sleep(300 * time.Millisecond)
	short, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if err := f.keep.idle(short); err == nil {
		t.Error("it did not wait for a person")
	}
	cancel()
	if err := f.keep.idle(t.Context()); err != nil {
		t.Error(err)
	}
}
