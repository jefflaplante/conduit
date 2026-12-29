package camera

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A Playback is one viewer's stream of a recording: HLS with fMP4 segments,
// made from short exports one after the other while the viewer keeps up. A
// segment's EXT-X-PROGRAM-DATE-TIME is the clock time of its first picture,
// so a player always knows which moment it shows.

const (
	// firstChunk is short, for a picture soon; the others are chunkLength.
	firstChunk  = 4 * time.Second
	chunkLength = 10 * time.Second
	chunkLimit  = 96 << 20
	// segmentLength is the longest segment. Segments also end before a
	// keyframe, but need not start with one.
	segmentLength = 2 * time.Second
	segmentTarget = 2 // seconds, how often a player asks for more

	// playAhead is how much is made ahead of the viewer, playBehind how
	// much is kept behind, for a step back without a new stream.
	playAhead  = 30 * time.Second
	playBehind = 15 * time.Second
	playBytes  = 160 << 20

	// recordLag is how far behind the clock the console is asked: what it
	// just recorded is not in its files yet.
	recordLag = 12 * time.Second
	// playIdle ends a stream nobody asks for any more.
	playIdle = 45 * time.Second
	// maxPlaybacks bounds the streams of all clients together.
	maxPlaybacks = 4
	playStart    = 25 * time.Second
	playTries    = 4

	// Looking for the next recording after a missing one.
	searchFirst    = 20 * time.Second
	searchFull     = 60 * time.Second // in full size
	searchSmall    = 10 * time.Minute // in a smaller one
	searchRequests = 24
)

// frame is a picture or a sound frame of a stream, in stream time.
type frame struct {
	at   int64
	last int64
	show int32
	key  bool
	data []byte
}

type segment struct {
	n     int
	init  int
	body  []byte
	last  time.Duration
	wall  time.Time
	from  time.Duration // stream time
	key   bool
	fresh bool // after a discontinuity
}

// PlayOptions is what a client asks to see.
type PlayOptions struct {
	At      time.Time
	Quality string
	// Client names one viewer: a new stream of its replaces its last one.
	Client string
	// Reserve is how many streams must stay free.
	Reserve int
}

// Playback is a stream of recorded video.
type Playback struct {
	ID     string
	Camera string

	f       *Footage
	quality string
	client  string
	ctx     context.Context
	cancel  context.CancelFunc

	mu       sync.Mutex
	change   chan struct{}
	used     time.Time
	segments []segment
	inits    map[int][]byte
	size     int
	wanted   time.Duration // stream time the viewer has asked up to
	made     time.Duration // stream time made
	breaks   int           // discontinuities that left the list
	ended    bool
	err      error
	info     PlayInfo
}

// PlayInfo describes a stream. Times are Unix milliseconds.
type PlayInfo struct {
	Session string `json:"session"`
	// Asked is the moment asked for and Start the one the stream shows
	// first: later when nothing was recorded at Asked.
	Asked int64 `json:"asked"`
	Start int64 `json:"start"`
	// Skip is where Start lies in the stream, in seconds from its begin.
	Skip float64 `json:"skip"`
	// Accuracy is how far the clock times may be off, in milliseconds.
	Accuracy int64  `json:"accuracy_ms"`
	Width    int    `json:"width"`
	Height   int    `json:"height"`
	Codec    string `json:"codec"`
	Audio    bool   `json:"audio"`
}

// Play starts a stream and returns once its first pictures are there.
func (f *Footage) Play(ctx context.Context, id string, opt PlayOptions) (PlayInfo, error) {
	if !ValidID(id) {
		return PlayInfo{}, ErrNotFound
	}
	if f.ctx.Err() != nil {
		return PlayInfo{}, ErrClosed
	}
	if opt.At.After(f.now().Add(-recordLag)) {
		return PlayInfo{}, ErrTooRecent
	}
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return PlayInfo{}, err
	}
	p := &Playback{ID: hex.EncodeToString(raw[:]), Camera: id, f: f, quality: opt.Quality, client: opt.Client,
		change: make(chan struct{}), used: time.Now(), inits: map[int][]byte{}}
	p.ctx, p.cancel = context.WithCancel(f.ctx)
	f.mu.Lock()
	for _, o := range f.sessions {
		if opt.Client != "" && o.client == opt.Client {
			o.cancel()
			delete(f.sessions, o.ID)
		}
	}
	if len(f.sessions) >= max(1, maxPlaybacks-opt.Reserve) {
		f.mu.Unlock()
		p.cancel()
		return PlayInfo{}, ErrBusy
	}
	f.sessions[p.ID] = p
	f.mu.Unlock()
	f.wg.Add(2)
	go p.run(opt.At)
	go p.watch()

	wait, cancel := context.WithTimeout(ctx, playStart)
	defer cancel()
	for {
		p.mu.Lock()
		info, ready, err, change := p.info, len(p.segments) > 0, p.err, p.change
		p.mu.Unlock()
		if ready {
			return info, nil
		}
		if err != nil {
			return PlayInfo{}, err
		}
		select {
		case <-change:
		case <-p.ctx.Done():
			return PlayInfo{}, ErrSuperseded
		case <-wait.Done():
			p.cancel()
			if ctx.Err() != nil {
				return PlayInfo{}, ctx.Err()
			}
			return PlayInfo{}, ErrUpstream
		}
	}
}

// Stop ends a stream.
func (f *Footage) Stop(camera, session string) {
	if p := f.session(camera, session); p != nil {
		p.cancel()
	}
}

func (f *Footage) session(camera, id string) *Playback {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p := f.sessions[id]; p != nil && p.Camera == camera && p.ctx.Err() == nil {
		return p
	}
	return nil
}

// Playing counts the streams.
func (f *Footage) Playing() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sessions)
}

// watch ends the stream when nobody asks for it, and forgets it.
func (p *Playback) watch() {
	defer p.f.wg.Done()
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for p.ctx.Err() == nil {
		select {
		case <-t.C:
			p.mu.Lock()
			idle := time.Since(p.used)
			p.mu.Unlock()
			if idle > playIdle {
				p.cancel()
			}
		case <-p.ctx.Done():
		}
	}
	p.f.mu.Lock()
	if p.f.sessions[p.ID] == p {
		delete(p.f.sessions, p.ID)
	}
	p.f.mu.Unlock()
	p.mu.Lock()
	p.segments, p.inits, p.size = nil, nil, 0
	p.signalLocked()
	p.mu.Unlock()
}

func (p *Playback) signalLocked() {
	close(p.change)
	p.change = make(chan struct{})
}

// finish says that nothing more comes; err is why, nil at a proper end.
func (p *Playback) finish(err error) {
	p.mu.Lock()
	p.ended, p.err = true, err
	p.signalLocked()
	p.mu.Unlock()
}

// run makes the stream, chunk after chunk.
func (p *Playback) run(at time.Time) {
	defer p.f.wg.Done()
	var t track
	var sound int64 // where the sound ends, in its own units
	next, length := at, firstChunk
	fails := 0
	for p.ctx.Err() == nil {
		if !p.room() {
			return
		}
		to := next.Add(length)
		if wait := to.Add(recordLag).Sub(p.f.now()); wait > 0 {
			if !p.sleep(wait) {
				return
			}
		}
		m, err := p.f.export(p.ctx, p.Camera, p.quality, next, to, chunkLimit)
		from := next
		switch {
		case p.ctx.Err() != nil:
			return
		case errors.Is(err, ErrNoFootage):
			m, from, to, err = p.search(to)
			if p.ctx.Err() != nil {
				return
			}
			if err != nil {
				p.finish(err)
				return
			}
		case errors.Is(err, ErrFootageRefused), errors.Is(err, ErrFootageNoRight), errors.Is(err, ErrFootageDenied), errors.Is(err, errUnreadable):
			p.finish(err)
			return
		case err != nil:
			if fails++; fails >= playTries {
				p.finish(err)
				return
			}
			if !p.sleep(time.Duration(fails) * 700 * time.Millisecond) {
				return
			}
			continue
		}
		fails = 0
		from, to = p.f.anchor(p.ctx, p.Camera, p.quality, m, from, to)
		before := t.last
		had := t.have
		pl, ok, err := p.f.place(&t, m, from, to)
		if err != nil {
			p.finish(err)
			return
		}
		if ok {
			if pl.gap && had {
				p.f.noteGap(p.Camera, before, pl.wall.Add(pl.video.dur(pl.video.samples[pl.first].at)))
			}
			if !had {
				first := pl.wall.Add(pl.video.dur(pl.video.samples[0].at))
				if first.After(at.Add(joinSlack)) {
					p.f.noteGap(p.Camera, at, first)
				}
				p.begin(pl, at, first)
			}
			if err := p.add(pl, &sound); err != nil {
				p.finish(err)
				return
			}
		}
		// The next export begins where this one ended, by the clock that
		// the console was asked with: it repeats the last pictures.
		if to.After(next) {
			next = to
		} else {
			next = next.Add(length)
		}
		length = chunkLength
	}
}

func (p *Playback) sleep(d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-p.ctx.Done():
		return false
	}
}

// room waits until the viewer is close to the end of what is made.
func (p *Playback) room() bool {
	for {
		p.mu.Lock()
		ahead, change := p.made-p.wanted, p.change
		p.mu.Unlock()
		if ahead < playAhead {
			return p.ctx.Err() == nil
		}
		select {
		case <-change:
		case <-p.ctx.Done():
			return false
		}
	}
}

// search finds the next recording at from or later. A file that is shorter
// than the period asked for says where it begins (Footage.anchor).
func (p *Playback) search(from time.Time) (*movie, time.Time, time.Time, error) {
	step := searchFirst
	for range searchRequests {
		p.f.mu.Lock()
		most := searchSmall
		if channelOf(p.quality) == 0 || p.f.noSmall[p.Camera] {
			most = searchFull
		}
		p.f.mu.Unlock()
		to := from.Add(min(step, most))
		if last := p.f.now().Add(-recordLag); to.After(last) {
			to = last
		}
		if to.Sub(from) < time.Second {
			break
		}
		m, err := p.f.export(p.ctx, p.Camera, p.quality, from, to, clipLimit)
		if err == nil {
			return m, from, to, nil
		}
		if !errors.Is(err, ErrNoFootage) {
			return nil, from, to, err
		}
		from, step = to, step*2
		// A camera that records only what happens: go on at the next event.
		if p.f.Next != nil && step > searchFull {
			if at := p.f.Next(p.ctx, p.Camera, from); at.After(from.Add(searchFirst)) {
				from, step = at.Add(-10*time.Second), searchFirst
			}
		}
	}
	return nil, from, from, ErrNoFootage
}

func (p *Playback) begin(pl placed, asked, first time.Time) {
	start := asked
	if first.After(asked) {
		start = first
	}
	skip := start.Sub(first)
	p.f.mu.Lock()
	sure := p.f.early != 0
	p.f.mu.Unlock()
	accuracy := 250 * time.Millisecond
	if !sure {
		accuracy += (pl.video.length() - firstChunk).Abs()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.info = PlayInfo{Session: p.ID, Asked: asked.UnixMilli(), Start: start.UnixMilli(), Skip: skip.Seconds(),
		Accuracy: accuracy.Milliseconds(), Width: pl.video.width, Height: pl.video.height, Codec: recordedCodec(pl.video.entry), Audio: pl.audio != nil}
	p.wanted = max(0, pl.video.dur(pl.video.samples[0].at+pl.shift)+skip)
}

func recordedCodec(entry string) string {
	if entry == "hvc1" {
		return "h265"
	}
	return "h264"
}

// add cuts what is new of a file into segments.
func (p *Playback) add(pl placed, sound *int64) error {
	v, a := pl.video, pl.audio
	p.mu.Lock()
	first := len(p.inits) == 0
	kind := len(p.inits) - 1
	p.mu.Unlock()
	if first || pl.reset {
		body, err := muxInit(v, a)
		if err != nil {
			return err
		}
		kind++
		p.mu.Lock()
		if p.inits == nil {
			p.mu.Unlock()
			return context.Canceled
		}
		p.inits[kind] = body
		p.mu.Unlock()
		*sound = 0
	}
	fresh := pl.reset || pl.gap
	ai := 0
	for i := pl.first; i < len(v.samples); {
		begin := v.samples[i].at
		j := i
		for j < len(v.samples) && (j == i || (!v.samples[j].key && v.dur(v.samples[j].at+v.samples[j].last-begin) <= segmentLength)) {
			j++
		}
		var pictures, sounds []frame
		size := 0
		for _, s := range v.samples[i:j] {
			b, err := pl.read(s)
			if err != nil {
				return err
			}
			size += len(b)
			pictures = append(pictures, frame{at: s.at + pl.shift, last: s.last, show: s.show, key: s.key, data: b})
		}
		end := v.samples[j-1].at + v.samples[j-1].last
		if a != nil {
			shift := pl.shift * a.scale / v.scale
			from, to := begin*a.scale/v.scale, end*a.scale/v.scale
			for ; ai < len(a.samples) && (a.samples[ai].at < to || j == len(v.samples)); ai++ {
				s := a.samples[ai]
				at := s.at + shift
				// What the last file had already, or lies before its place.
				if at < *sound-s.last/2 || (i == pl.first && s.at < from-s.last/2) || at < 0 {
					continue
				}
				if d := at - *sound; d < s.last/2 {
					at = *sound // the same clock, rounded
				}
				b, err := pl.read(s)
				if err != nil {
					return err
				}
				sounds = append(sounds, frame{at: at, last: s.last, key: true, data: b})
				*sound = at + s.last
			}
		}
		if err := p.put(kind, pictures, sounds, segment{init: kind, last: v.dur(end - begin), wall: pl.wall.Add(v.dur(begin)),
			from: v.dur(begin + pl.shift), key: v.samples[i].key, fresh: fresh}); err != nil {
			return err
		}
		fresh = false
		i = j
	}
	return nil
}

func (p *Playback) put(_ int, pictures, sounds []frame, s segment) error {
	p.mu.Lock()
	n := 0
	if len(p.segments) > 0 {
		n = p.segments[len(p.segments)-1].n + 1
	}
	p.mu.Unlock()
	body, err := muxPart(n, pictures, sounds)
	if err != nil {
		return err
	}
	s.n, s.body = n, body
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.inits == nil {
		return context.Canceled
	}
	p.segments = append(p.segments, s)
	p.size += len(body)
	p.made = s.from + s.last
	// What lies far behind the viewer goes, up to a keyframe.
	for {
		cut, bytes := 0, 0
		for i := 1; i < len(p.segments) && cut == 0; i++ {
			bytes += len(p.segments[i-1].body)
			if p.segments[i].key && (p.segments[i].from <= p.wanted-playBehind || (p.size > playBytes && p.segments[i].from < p.wanted-segmentLength)) {
				cut = i
			}
		}
		if cut == 0 {
			break
		}
		for i := range cut {
			if p.segments[i].fresh {
				p.breaks++
			}
			p.segments[i].body = nil
		}
		p.segments = append([]segment(nil), p.segments[cut:]...)
		p.size -= bytes
	}
	p.signalLocked()
	return nil
}

// ServePlayback answers one request of a stream: index.m3u8 or one of the
// files it names.
func (f *Footage) ServePlayback(w http.ResponseWriter, r *http.Request, camera, session, file string) {
	p := f.session(camera, session)
	if p == nil {
		http.Error(w, "this stream has ended", http.StatusGone)
		return
	}
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	if file == "index.m3u8" {
		body, err := p.playlist()
		if err != nil {
			http.Error(w, PublicFootageError(err), http.StatusBadGateway)
			return
		}
		h.Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = w.Write(body)
		return
	}
	body := p.file(file)
	if body == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	h.Set("Content-Type", "video/mp4")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	_, _ = w.Write(body)
}

// playlist lists what there is. Where to begin is not in it: AVPlayer waits for
// ever for a list that goes on and has EXT-X-START, and with a long HOLD-BACK
// (as in live_mux.go) it does not play faster than the clock. The client seeks
// to Skip seconds after the first segment.
func (p *Playback) playlist() ([]byte, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.used = time.Now()
	if len(p.segments) == 0 {
		return nil, p.err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:%d\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-DISCONTINUITY-SEQUENCE:%d\n",
		segmentTarget, p.segments[0].n, p.breaks)
	kind := -1
	for _, s := range p.segments {
		if s.fresh {
			b.WriteString("#EXT-X-DISCONTINUITY\n")
		}
		if s.init != kind {
			kind = s.init
			fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"init%d.mp4\"\n", kind)
		}
		fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:%.5f,\nseg%d.m4s\n",
			s.wall.UTC().Format("2006-01-02T15:04:05.000Z"), s.last.Seconds(), s.n)
	}
	if p.ended {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	return []byte(b.String()), nil
}

func (p *Playback) file(name string) []byte {
	kind, ext, _ := strings.Cut(name, ".")
	p.mu.Lock()
	defer p.mu.Unlock()
	p.used = time.Now()
	if v, ok := strings.CutPrefix(kind, "init"); ok && ext == "mp4" {
		if n, err := strconv.Atoi(v); err == nil {
			return p.inits[n]
		}
	}
	if v, ok := strings.CutPrefix(kind, "seg"); ok && ext == "m4s" {
		n, err := strconv.Atoi(v)
		if err != nil || len(p.segments) == 0 {
			return nil
		}
		i := n - p.segments[0].n
		if i < 0 || i >= len(p.segments) || i > math.MaxInt32 {
			return nil
		}
		if at := p.segments[i].from; at > p.wanted {
			p.wanted = at
			p.signalLocked()
		}
		return p.segments[i].body
	}
	return nil
}
