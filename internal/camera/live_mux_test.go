//go:build with_unifi

package camera

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
)

var (
	testSPS = []byte{0x67, 0x42, 0xc0, 0x28, 0xd9, 0x00, 0x78, 0x02, 0x27, 0xe5, 0x84, 0x00, 0x00, 0x03, 0x00, 0x04, 0x00, 0x00, 0x03, 0x00, 0xf0, 0x3c, 0x60, 0xc9, 0x20}
	testPPS = []byte{0x68, 0xcb, 0x83, 0xcb, 0x20}
)

// feed writes pictures n to m (a tenth of a second each) with a keyframe
// every 5 s. The last byte of a picture is its number.
func feed(t *testing.T, m *liveMux, from, to int) {
	t.Helper()
	for i := from; i < to; i++ {
		au := [][]byte{{0x41, 0x9a, 1, byte(i)}}
		if i%50 == 0 {
			au = [][]byte{testSPS, testPPS, {0x65, 0x88, 1, byte(i)}}
		}
		if err := m.writeVideo(time.UnixMilli(int64(i)*100), int64(i)*9000, au); err != nil {
			t.Fatal(err)
		}
	}
}

func ask(m *liveMux, name string) (int, string) {
	w := httptest.NewRecorder()
	m.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/"+name, nil))
	return w.Code, w.Body.String()
}

var listName = regexp.MustCompile(`stream\d+\.m3u8`)

// numbers returns the picture numbers of the segments a list names.
func numbers(t *testing.T, m *liveMux, list string) (out []int, key bool) {
	t.Helper()
	for _, line := range strings.Split(list, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		code, body := ask(m, line)
		var parts fmp4.Parts
		if code != http.StatusOK || parts.Unmarshal([]byte(body)) != nil {
			t.Fatalf("%s = %d", line, code)
		}
		for _, s := range parts[0].Tracks[0].Samples {
			if len(out) == 0 {
				key = !s.IsNonSyncSample
			}
			out = append(out, int(s.Payload[len(s.Payload)-1]))
		}
	}
	return out, key
}

func TestLiveStartsASecondAfterTheKeyframe(t *testing.T) {
	m := newLiveMux(&codecs.H264{SPS: testSPS, PPS: testPPS}, 90000, nil, 0)
	feed(t, m, 0, 5)
	_, index := ask(m, "index.m3u8")
	if !strings.Contains(index, `CODECS="avc1.42c028"`) {
		t.Fatalf("index:\n%s", index)
	}
	name := listName.FindString(index)
	got := make(chan string, 1)
	go func() {
		_, body := ask(m, name)
		got <- body
	}()
	feed(t, m, 5, 8)
	select {
	case body := <-got:
		t.Fatalf("a list with less than a second:\n%s", body)
	case <-time.After(50 * time.Millisecond):
	}
	feed(t, m, 8, 13)
	select {
	case body := <-got:
		seen, key := numbers(t, m, body)
		if !key || seen[0] != 0 || len(seen) < 9 {
			t.Fatalf("pictures %v, keyframe %v", seen, key)
		}
	case <-time.After(time.Second):
		t.Fatal("no list after a second of video")
	}
}

func TestLivePlayersStartAtAKeyframeAndMissNothing(t *testing.T) {
	m := newLiveMux(&codecs.H264{SPS: testSPS, PPS: testPPS}, 90000, nil, 0)
	feed(t, m, 0, 20)
	next := 20
	for _, join := range []int{45, 55, 63, 99, 108, 170, 240} {
		feed(t, m, next, join)
		_, index := ask(m, "index.m3u8")
		name := listName.FindString(index)
		_, list := ask(m, name)
		seen, key := numbers(t, m, list)
		if !key || seen[0]%50 != 0 {
			t.Fatalf("joining at %d: first picture %d, keyframe %v", join, seen[0], key)
		}
		if behind := join - seen[0]; behind < 10 || behind > 66 {
			t.Errorf("joining at %d begins %d pictures back", join, behind)
		}
		if !strings.Contains(list, "HOLD-BACK=60") || !strings.Contains(list, "TARGETDURATION:1\n") {
			t.Errorf("list:\n%s", list)
		}
		// The same list goes on where it was.
		next = join + 7
		feed(t, m, join, next)
		_, more := ask(m, name)
		again, _ := numbers(t, m, more)
		for i, n := range again {
			if n != seen[0]+i {
				t.Fatalf("joining at %d: picture %d follows %d", join, n, seen[0]+i-1)
			}
		}
		if len(again) <= len(seen) {
			t.Errorf("joining at %d: the list does not grow", join)
		}
	}
	if n := len(m.segs); n > 50 {
		t.Errorf("%d segments kept", n)
	}
	if code, _ := ask(m, m.prefix+"_seg0.mp4"); code != http.StatusGone {
		t.Errorf("a segment that is no longer kept = %d", code)
	}
	if code, _ := ask(m, "other.mp4"); code != http.StatusNotFound {
		t.Errorf("another file = %d", code)
	}
	m.close()
	if code, _ := ask(m, "stream0.m3u8"); code != http.StatusBadGateway {
		t.Errorf("after the end = %d", code)
	}
}

func TestLiveNewParametersAreANewHeader(t *testing.T) {
	m := newLiveMux(&codecs.H264{SPS: testSPS, PPS: testPPS}, 90000, nil, 0)
	feed(t, m, 0, 20)
	other := append([]byte(nil), testPPS...)
	other[len(other)-1] = 0x30
	if err := m.writeVideo(time.UnixMilli(2000), 20*9000, [][]byte{testSPS, other, {0x65, 0x88, 1, 20}}); err != nil {
		t.Fatal(err)
	}
	feed(t, m, 21, 45)
	_, list := ask(m, "stream0.m3u8")
	if strings.Count(list, "#EXT-X-MAP") != 2 || strings.Count(list, "#EXT-X-DISCONTINUITY\n") != 1 {
		t.Fatalf("list:\n%s", list)
	}
	if err := m.writeVideo(time.UnixMilli(0), 0, [][]byte{{0x41, 0x9a, 1, 1}}); err == nil {
		t.Error("a clock that goes backwards was taken")
	}
}
