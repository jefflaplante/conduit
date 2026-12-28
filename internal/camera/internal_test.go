package camera

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"testing"
	"time"
)

func testJPEG(tb testing.TB, w, h int) []byte {
	tb.Helper()
	m := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			c := color.RGBA{uint8(x * 255 / w), uint8(y * 255 / h), uint8((x ^ y) & 0x3f), 255}
			if x < w/2 {
				c.R = 0
			}
			m.SetRGBA(x, y, c)
		}
	}
	var b bytes.Buffer
	if err := jpeg.Encode(&b, m, &jpeg.Options{Quality: 85}); err != nil {
		tb.Fatal(err)
	}
	return b.Bytes()
}

func TestScaleJPEGKeepsShapeAndColour(t *testing.T) {
	src := testJPEG(t, 1921, 1081)
	for _, w := range Widths {
		out, ok := scaleJPEG(src, w)
		if !ok {
			t.Fatalf("width %d refused", w)
		}
		m, err := jpeg.Decode(bytes.NewReader(out))
		if err != nil {
			t.Fatal(err)
		}
		if b := m.Bounds(); b.Dx() != w || b.Dy() != (1081*w+960)/1921 {
			t.Errorf("width %d gave %v", w, b)
		}
		left, _, _, _ := m.At(w/8, 20).RGBA()
		right, _, _, _ := m.At(w-w/8, 20).RGBA()
		if left>>8 > 60 || right>>8 < 180 {
			t.Errorf("width %d: red left %d right %d", w, left>>8, right>>8)
		}
	}
	if _, ok := scaleJPEG(testJPEG(t, 300, 200), 320); ok {
		t.Error("a small picture was scaled up")
	}
	if _, ok := scaleJPEG([]byte{0xFF, 0xD8, 0xFF, 0}, 320); ok {
		t.Error("a broken picture was scaled")
	}
}

func BenchmarkScaleJPEG(b *testing.B) {
	for _, size := range [][2]int{{640, 360}, {1920, 1080}, {3840, 2160}} {
		src := testJPEG(b, size[0], size[1])
		for _, w := range []int{320, 640} {
			if w >= size[0] {
				continue
			}
			b.Run(fmt.Sprintf("%dto%d", size[0], w), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					scaleJPEG(src, w)
				}
			})
		}
	}
}

func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for v, want := range map[string]time.Duration{
		"": 0, "x": 0, "-3": 0, "0": 0, "7": 7 * time.Second, "999999": time.Hour,
		now.Add(9 * time.Second).Format(http.TimeFormat): 9 * time.Second,
		now.Add(-time.Second).Format(http.TimeFormat):    0,
	} {
		if got := retryAfter(v, now); got != want {
			t.Errorf("retryAfter(%q) = %v, want %v", v, got, want)
		}
	}
}

// The feed's updates are sparse: an event is known by its id.
func TestDetectionsFromTheFeed(t *testing.T) {
	now := time.UnixMilli(1_800_000_000_000)
	const start = 1_799_999_990_000
	e := newEvents()
	add := func(s string) { e.add([]byte(s), now) }
	add(fmt.Sprintf(`{"type":"add","item":{"id":"e1","modelKey":"event","type":"smartDetectZone","start":%d,"end":null,"device":"camA","smartDetectTypes":[]}}`, start))
	if e.last("camA") != nil {
		t.Fatal("an event without a kind is a detection")
	}
	add(`{"type":"update","item":{"id":"e1","device":null,"smartDetectTypes":["vehicle","person"]}}`)
	d, ok := e.byCam["camA"]
	if !ok || d.Kind != "person" || d.At != start || !d.Active {
		t.Fatalf("detection = %+v", d)
	}
	add(fmt.Sprintf(`{"type":"update","item":{"id":"e1","end":%d}}`, start+5000))
	if d = e.byCam["camA"]; d.Active || d.At != start {
		t.Fatalf("ended detection = %+v", d)
	}
	// An older event, motion, a ring and nonsense change nothing.
	add(fmt.Sprintf(`{"type":"update","item":{"id":"e0","type":"smartDetectZone","start":%d,"end":%d,"device":"camA","smartDetectTypes":["animal"]}}`, start-9000, start-8000))
	add(`{"type":"add","item":{"id":"m1","type":"motion","start":1799999999000,"device":"camB"}}`)
	add(`{"type":"add","item":{"id":"r1","type":"ring","start":1799999999000,"device":"camA"}}`)
	add(`{"type":"add","item":{"id":"x1","type":"smartDetectZone","device":"../x","smartDetectTypes":["person"]}}`)
	add(`nonsense`)
	if e.byCam["camA"].Kind != "person" || len(e.byCam) != 1 {
		t.Fatalf("detections = %+v", e.byCam)
	}
	for i := range maxOpenEvents + 50 {
		add(fmt.Sprintf(`{"type":"add","item":{"id":"b%d","type":"smartDetectZone","device":"camC","smartDetectTypes":["package"]}}`, i))
	}
	if len(e.open) != maxOpenEvents || len(e.order) != maxOpenEvents {
		t.Fatalf("%d open events remembered, want %d", len(e.open), maxOpenEvents)
	}
	e.byCam["camC"] = Detection{Kind: "package", At: now.UnixMilli(), Active: true}
	e.setUp(false)
	if e.byCam["camC"].Active {
		t.Error("a detection is under way without a feed")
	}
}

func TestPace(t *testing.T) {
	var p pace
	now := time.Unix(1_800_000_000, 0)
	p.take(now)
	if p.rate != paceStart || !p.gate().Equal(now.Add(250*time.Millisecond)) {
		t.Fatalf("first request: rate %v, next %v", p.rate, p.gate().Sub(now))
	}
	if w := p.refuse(now, errPaused); w != pauseFirst || p.rate != 2 {
		t.Fatalf("a 429: pause %v rate %v", w, p.rate)
	}
	// The answers of requests already on their way are the same news.
	p.refuse(now.Add(300*time.Millisecond), errPaused)
	if p.rate != 2 || p.pauses != 1 {
		t.Fatalf("a second 429 of the same moment: rate %v", p.rate)
	}
	if w := p.refuse(now.Add(3*time.Second), &fault{cause: CauseRateLimited, retryAfter: 7 * time.Second}); w != 7*time.Second || p.rate != 1 {
		t.Fatalf("Retry-After: pause %v rate %v", w, p.rate)
	}
	for i := range 20 {
		p.refuse(now.Add(time.Duration(i+10)*time.Second), errPaused)
	}
	if p.rate != paceMin {
		t.Fatalf("floor: rate %v", p.rate)
	}
	if w := p.refuse(now.Add(time.Minute), &fault{cause: CauseRateLimited, retryAfter: time.Hour}); w != pauseMax {
		t.Fatalf("Retry-After is not bounded: %v", w)
	}
	at := now.Add(time.Hour)
	for range 3 {
		at = at.Add(paceEvery)
		p.take(at)
	}
	if p.rate < 0.69 || p.rate > 1.11 {
		t.Fatalf("grows slowly: rate %v", p.rate)
	}
	for range 2000 {
		at = at.Add(paceProbe)
		p.take(at)
	}
	if p.rate != paceMax {
		t.Fatalf("ceiling: rate %v", p.rate)
	}
}

func TestLimitHeadersNameOnlyTheLimit(t *testing.T) {
	h := http.Header{"X-Ratelimit-Limit": {"10"}, "Ratelimit-Reset": {"3"}, "Set-Cookie": {"secret"}, "X-Request-Id": {"abc"}}
	if got := limitHeaders(h); got != "ratelimit-reset=3 x-ratelimit-limit=10" {
		t.Errorf("headers = %q", got)
	}
}
