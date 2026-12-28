//go:build with_unifi

package camera

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bluenviron/gohlslib/v2/pkg/codecparams"
	hlscodecs "github.com/bluenviron/gohlslib/v2/pkg/codecs"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/fmp4/seekablebuffer"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mp4/codecs"
)

// The shape of a live stream. A camera sends a keyframe every five seconds
// or so. Segments that wait for one, as HLS usually has them, make a player
// wait for the first keyframe and then for the next one or two. These are cut
// every half second wherever that falls, and quicker at first, so there is
// something to play a second after the first keyframe. Each player has a list
// of its own that begins at a keyframe, which is what it can show at once: one
// that finds itself between two keyframes shows nothing.
const (
	liveSegment = 500 * time.Millisecond
	// liveQuick is how long the segments of the first second are.
	liveQuick = 250 * time.Millisecond
	// liveFirst is how much there is before the first playlist goes out,
	// and how much a player that joins finds after its first picture.
	liveFirst = time.Second
	// liveKeep is how much stays for a player that falls behind.
	liveKeep = 15 * time.Second
	// liveMaxBytes bounds the stream in memory, and liveMaxSegment what one
	// segment may grow to.
	liveMaxBytes   = 128 << 20
	liveMaxSegment = 32 << 20
	// liveBase keeps every timestamp above zero: a track may begin a little
	// before the first picture.
	liveBase = 10 * time.Second
)

var errLiveTimes = errors.New("the stream's clock went backwards")

// liveMux makes an fMP4 HLS stream of coded video and audio.
type liveMux struct {
	prefix string // segment names of another run are other names
	video  *liveTrack
	audio  *liveTrack // nil without sound
	first  func()     // called with the first picture; may be nil

	mu     sync.Mutex
	change chan struct{} // closed and replaced when there is something new
	closed bool
	inits  [][]byte
	codecs string
	segs   []liveSeg
	next   int           // number of the next segment
	total  time.Duration // how long all segments so far are
	cuts   int           // discontinuities no longer listed

	// The segment being filled.
	cur      time.Time
	curKey   bool
	curCut   bool
	curBytes int
}

type liveSeg struct {
	n    int
	init int
	key  bool // begins with a keyframe
	cut  bool // something else than the one before
	at   time.Time
	last time.Duration
	data []byte
}

// liveTrack is one track. A sample is held until the next one tells how
// long it lasts.
type liveTrack struct {
	id     int
	clock  int
	codec  codecs.Codec
	held   *liveSample
	ready  []*fmp4.Sample
	start  int64 // decode time of ready's first sample
	filled int64 // how long ready is
	dts264 *h264.DTSExtractor
	dts265 *h265.DTSExtractor
}

type liveSample struct {
	at   int64
	ntp  time.Time
	key  bool
	show int32
	data []byte
}

func newLiveMux(video codecs.Codec, videoClock int, audio codecs.Codec, audioClock int) *liveMux {
	var b [6]byte
	_, _ = rand.Read(b[:])
	m := &liveMux{prefix: hex.EncodeToString(b[:]), change: make(chan struct{}), video: &liveTrack{id: 1, clock: videoClock, codec: video}}
	if audio != nil {
		m.audio = &liveTrack{id: 2, clock: audioClock, codec: audio}
	}
	return m
}

func (t *liveTrack) units(d time.Duration) int64 {
	return int64(math.Round(d.Seconds() * float64(t.clock)))
}

func (t *liveTrack) dur(n int64) time.Duration {
	return time.Duration(float64(n) / float64(t.clock) * float64(time.Second))
}

// writeVideo adds one picture. The first one must be a keyframe.
func (m *liveMux) writeVideo(ntp time.Time, pts int64, au [][]byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	t := m.video
	key, changed, err := t.look(au)
	if err != nil {
		return err
	}
	dts, err := t.decodeTime(pts, au)
	if err != nil {
		return fmt.Errorf("unable to order the pictures: %w", err)
	}
	data, err := h264.AVCC(au).Marshal() // the same for H.265
	if err != nil {
		return err
	}
	if err := t.push(&liveSample{at: dts, ntp: ntp, key: key, show: int32(pts - dts), data: data}); err != nil { //nolint:gosec // a few frames
		return err
	}
	m.curBytes += len(data)
	switch {
	case m.cur.IsZero() && len(m.inits) == 0:
		if err := m.makeInit(); err != nil {
			return err
		}
		m.cur, m.curKey = ntp, key
		if m.first != nil {
			m.first()
		}
	case changed || key || t.dur(t.filled) >= m.lengthLocked()-10*time.Millisecond || m.curBytes > liveMaxSegment:
		if err := m.cutLocked(); err != nil {
			return err
		}
		if changed {
			if err := m.makeInit(); err != nil {
				return err
			}
		}
		m.cur, m.curKey, m.curCut = ntp, key, changed
	}
	return nil
}

// writeAudio adds one frame of sound.
func (m *liveMux) writeAudio(ntp time.Time, pts int64, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.audio == nil || len(m.inits) == 0 {
		return
	}
	// One that is out of order is left out: sound is not worth the stream.
	if m.audio.push(&liveSample{at: pts, ntp: ntp, key: true, data: data}) == nil {
		m.curBytes += len(data)
	}
}

// look finds out whether a picture is a keyframe, and takes over the
// parameters it carries. changed is true when they are other ones.
func (t *liveTrack) look(au [][]byte) (key, changed bool, err error) {
	take := func(to *[]byte, nalu []byte) {
		if !bytes.Equal(*to, nalu) {
			*to, changed = bytes.Clone(nalu), true
		}
	}
	switch c := t.codec.(type) {
	case *codecs.H264:
		for _, nalu := range au {
			switch h264.NALUType(nalu[0] & 0x1f) {
			case h264.NALUTypeSPS:
				take(&c.SPS, nalu)
			case h264.NALUTypePPS:
				take(&c.PPS, nalu)
			}
		}
		return h264.IsRandomAccess(au), changed, nil
	case *codecs.H265:
		for _, nalu := range au {
			switch h265.NALUType((nalu[0] >> 1) & 0x3f) {
			case h265.NALUType_VPS_NUT:
				take(&c.VPS, nalu)
			case h265.NALUType_SPS_NUT:
				take(&c.SPS, nalu)
			case h265.NALUType_PPS_NUT:
				take(&c.PPS, nalu)
			}
		}
		return h265.IsRandomAccess(au), changed, nil
	}
	return false, false, errors.New("unknown video")
}

func (t *liveTrack) decodeTime(pts int64, au [][]byte) (int64, error) {
	if _, ok := t.codec.(*codecs.H265); ok {
		if t.dts265 == nil {
			t.dts265 = &h265.DTSExtractor{}
			t.dts265.Initialize()
		}
		return t.dts265.Extract(au, pts)
	}
	if t.dts264 == nil {
		t.dts264 = &h264.DTSExtractor{}
		t.dts264.Initialize()
	}
	return t.dts264.Extract(au, pts)
}

func (t *liveTrack) push(s *liveSample) error {
	if h := t.held; h != nil {
		last := s.at - h.at
		if last <= 0 || last > math.MaxUint32 {
			return errLiveTimes
		}
		if len(t.ready) == 0 {
			t.start = h.at
		}
		t.ready = append(t.ready, &fmp4.Sample{Duration: uint32(last), PTSOffset: h.show, IsNonSyncSample: !h.key, Payload: h.data})
		t.filled += last
	}
	t.held = s
	return nil
}

// take returns what is ready as one track of a segment.
func (t *liveTrack) take() *fmp4.PartTrack {
	if t == nil || len(t.ready) == 0 {
		return nil
	}
	p := &fmp4.PartTrack{ID: t.id, BaseTime: uint64(max(0, t.start+t.units(liveBase))), Samples: t.ready}
	t.ready, t.filled = nil, 0
	return p
}

// makeInit writes the header for the parameters in use.
func (m *liveMux) makeInit() error {
	var init fmp4.Init
	names := []string{}
	for _, t := range []*liveTrack{m.video, m.audio} {
		if t == nil {
			continue
		}
		init.Tracks = append(init.Tracks, &fmp4.InitTrack{ID: t.id, TimeScale: uint32(t.clock), Codec: t.codec}) //nolint:gosec // 90000 or a sample rate
		names = append(names, codecName(t.codec))
	}
	var buf seekablebuffer.Buffer
	if err := init.Marshal(&buf); err != nil {
		return err
	}
	m.inits = append(m.inits, buf.Bytes())
	m.codecs = strings.Join(names, ",")
	return nil
}

func codecName(c codecs.Codec) string {
	switch c := c.(type) {
	case *codecs.H264:
		return codecparams.Marshal(&hlscodecs.H264{SPS: c.SPS, PPS: c.PPS})
	case *codecs.H265:
		return codecparams.Marshal(&hlscodecs.H265{VPS: c.VPS, SPS: c.SPS, PPS: c.PPS})
	case *codecs.MPEG4Audio:
		return codecparams.Marshal(&hlscodecs.MPEG4Audio{Config: c.Config})
	case *codecs.Opus:
		return codecparams.Marshal(&hlscodecs.Opus{ChannelCount: c.ChannelCount})
	}
	return ""
}

func (m *liveMux) lengthLocked() time.Duration {
	if m.total < liveFirst {
		return liveQuick
	}
	return liveSegment
}

// cutLocked ends the segment being filled.
func (m *liveMux) cutLocked() error {
	last := m.video.dur(m.video.filled)
	part := fmp4.Part{SequenceNumber: uint32(m.next)} //nolint:gosec // counts half seconds
	for _, t := range []*liveTrack{m.video, m.audio} {
		if pt := t.take(); pt != nil {
			part.Tracks = append(part.Tracks, pt)
		}
	}
	m.curBytes = 0
	if last <= 0 {
		return nil
	}
	var buf seekablebuffer.Buffer
	if err := part.Marshal(&buf); err != nil {
		return err
	}
	m.segs = append(m.segs, liveSeg{n: m.next, init: len(m.inits) - 1, key: m.curKey, cut: m.curCut, at: m.cur, last: last, data: buf.Bytes()})
	m.next++
	m.total += last
	m.trimLocked()
	close(m.change)
	m.change = make(chan struct{})
	return nil
}

// trimLocked drops the oldest segments, never the ones a new player starts
// with unless they are too large to keep.
func (m *liveMux) trimLocked() {
	var length time.Duration
	size := 0
	for _, s := range m.segs {
		length += s.last
		size += len(s.data)
	}
	for start := m.startLocked(); len(m.segs) > 1 && ((start > 0 && length-m.segs[0].last >= liveKeep) || size > liveMaxBytes); start-- {
		length -= m.segs[0].last
		size -= len(m.segs[0].data)
		if len(m.segs) > 1 && m.segs[1].cut {
			m.cuts++
		}
		m.segs[0] = liveSeg{}
		m.segs = m.segs[1:]
	}
}

// startLocked is the segment a new player starts with: the last one that
// begins with a keyframe and has enough after it, else the first such one.
func (m *liveMux) startLocked() int {
	var after time.Duration
	first := 0
	for i := len(m.segs) - 1; i >= 0; i-- {
		after += m.segs[i].last
		if m.segs[i].key {
			first = i
			if after >= liveFirst {
				return i
			}
		}
	}
	return first
}

func (m *liveMux) close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.closed {
		m.closed = true
		close(m.change)
		m.segs = nil
	}
}

// wait returns once ok holds, with the lock held. It is false when the
// stream or the request ended first.
func (m *liveMux) wait(ctx context.Context, ok func() bool) bool {
	for {
		m.mu.Lock()
		if m.closed {
			return false
		}
		if ok() {
			return true
		}
		change := m.change
		m.mu.Unlock()
		select {
		case <-change:
		case <-ctx.Done():
			m.mu.Lock()
			return false
		}
	}
}

// ServeHTTP answers the playlists, the header and the segments.
func (m *liveMux) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name := path.Base(r.URL.Path)
	query := ""
	if r.URL.RawQuery != "" {
		query = "?" + r.URL.RawQuery
	}
	var body []byte
	kind := "video/mp4"
	from, isList := listFrom(name)
	switch {
	case name == "index.m3u8":
		// The player asks for this once and then for the list of segments.
		if !m.wait(r.Context(), func() bool { return len(m.inits) > 0 }) {
			break
		}
		kind = "application/vnd.apple.mpegurl"
		// BANDWIDTH must be there; with one stream nothing is chosen by it.
		body = fmt.Appendf(nil, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-STREAM-INF:BANDWIDTH=8000000,CODECS=\"%s\"\nstream%d.m3u8%s\n", m.codecs, m.fromLocked(), query)
	case isList:
		if !m.wait(r.Context(), func() bool { return m.enoughLocked(from) }) {
			break
		}
		kind = "application/vnd.apple.mpegurl"
		body = m.playlistLocked(from, query)
	default:
		m.mu.Lock()
		body = m.fileLocked(name)
		if body == nil && !m.closed {
			m.mu.Unlock()
			if !strings.HasPrefix(name, m.prefix+"_") {
				http.NotFound(w, r)
				return
			}
			// It was there and is gone: a player this far behind starts over.
			http.Error(w, "no longer kept", http.StatusGone)
			return
		}
	}
	m.mu.Unlock()
	if body == nil {
		http.Error(w, "the live stream ended", http.StatusBadGateway)
		return
	}
	h := w.Header()
	h.Set("Content-Type", kind)
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// listFrom reads which segment a list begins with from its name.
func listFrom(name string) (int, bool) {
	s, ok := strings.CutPrefix(name, "stream")
	s, ok2 := strings.CutSuffix(s, ".m3u8")
	n, err := strconv.Atoi(s)
	return n, ok && ok2 && err == nil && n >= 0
}

// fromLocked is the number of the segment a new player starts with.
func (m *liveMux) fromLocked() int {
	if len(m.segs) == 0 {
		return m.next
	}
	return m.segs[m.startLocked()].n
}

// enoughLocked reports whether a player that starts with segment from has
// something to begin with.
func (m *liveMux) enoughLocked(from int) bool {
	var have time.Duration
	for _, s := range m.segs {
		if s.n >= from {
			have += s.last
		}
	}
	return have >= liveFirst-50*time.Millisecond
}

func (m *liveMux) fileLocked(name string) []byte {
	rest, ok := strings.CutPrefix(name, m.prefix+"_")
	if !ok {
		return nil
	}
	if s, ok := strings.CutPrefix(rest, "init"); ok {
		n, err := strconv.Atoi(strings.TrimSuffix(s, ".mp4"))
		if err != nil || n < 0 || n >= len(m.inits) {
			return nil
		}
		return m.inits[n]
	}
	n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rest, "seg"), ".mp4"))
	if err != nil || len(m.segs) == 0 || n < m.segs[0].n || n > m.segs[len(m.segs)-1].n {
		return nil
	}
	return m.segs[n-m.segs[0].n].data
}

func (m *liveMux) playlistLocked(from int, query string) []byte {
	segs, cuts := m.segs, m.cuts
	for len(segs) > 1 && segs[0].n < from {
		if segs[1].cut {
			cuts++
		}
		segs = segs[1:]
	}
	longest := liveSegment
	for _, s := range segs {
		longest = max(longest, s.last)
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n", max(1, int(math.Round(longest.Seconds()))), segs[0].n)
	if cuts > 0 {
		fmt.Fprintf(&b, "#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", cuts)
	}
	// A player begins this far from the end of a live list. Longer than any
	// list here, that is its first segment, the one with the keyframe.
	// Without it the player begins three segments from the end, or, told
	// where to by EXT-X-START, waits for a part it never asks for.
	b.WriteString("#EXT-X-SERVER-CONTROL:HOLD-BACK=60.0\n")
	init := -1
	for _, s := range segs {
		if s.cut && s.n != segs[0].n {
			b.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		if s.init != init {
			init = s.init
			fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"%s_init%d.mp4%s\"\n", m.prefix, init, query)
		}
		fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:%.5f,\n%s_seg%d.mp4%s\n", s.at.UTC().Format("2006-01-02T15:04:05.000Z"), s.last.Seconds(), m.prefix, s.n, query)
	}
	return b.Bytes()
}
