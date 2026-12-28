package camera

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

const (
	// addressKeep is how long a stream address is used without asking for
	// it again. The console keeps its streams; an address that no longer
	// works is asked for once more anyway.
	addressKeep = time.Hour
	// aheadWait is how long the pictures of a page somebody just opened go
	// before the addresses asked for ahead.
	aheadWait = 3 * time.Second
	// maxAddresses bounds what is kept.
	maxAddresses = 256
)

// addresses keeps the cameras' stream addresses, so that a live view does
// not begin with a question to the console.
type addresses struct {
	s *Service

	mu    sync.Mutex
	known map[string]address
	want  []string // to be asked for ahead
	busy  bool
}

type address struct {
	urls map[string]string // by quality
	at   time.Time
}

func newAddresses(s *Service) *addresses { return &addresses{s: s, known: map[string]address{}} }

func (a *addresses) lookup(id string) (address, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.known[id]
	return e, ok && time.Since(e.at) < addressKeep
}

func (a *addresses) keep(id string, urls map[string]string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.known) >= maxAddresses {
		clear(a.known)
	}
	a.known[id] = address{urls: urls, at: time.Now()}
}

func (a *addresses) forget(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.known, id)
}

// get returns the address of a camera's stream in quality; known says that
// it was not asked for just now. Somebody waits for the video, so what has
// to be asked goes before every picture in the queue.
func (a *addresses) get(ctx context.Context, id, quality string) (url string, known bool, err error) {
	e, ok := a.lookup(id)
	if url = e.urls[quality]; ok && url != "" {
		return url, true, nil
	}
	ask := func(f func() (map[string]string, error)) (string, error) {
		if err := a.s.keep.turn(ctx, true); err != nil {
			return "", err
		}
		urls, err := f()
		a.s.keep.answered(err)
		if err != nil {
			return "", err
		}
		a.keep(id, urls)
		return urls[quality], nil
	}
	if !ok || e.urls == nil {
		if url, err = ask(func() (map[string]string, error) { return a.s.nvr.streamURLs(ctx, id) }); url != "" || err != nil {
			return url, false, err
		}
	}
	url, err = ask(func() (map[string]string, error) { return a.s.nvr.createStream(ctx, id, quality) })
	if err != nil {
		return "", false, err
	}
	if url == "" {
		return "", false, &fault{cause: CauseOther, detail: "no stream address for quality " + quality}
	}
	a.s.log.Info("camera: created an RTSPS stream on the NVR", "camera", id, "quality", quality)
	return url, false, nil
}

// ahead asks for the addresses of a camera somebody looks at, once in a
// while and after the pictures. It creates no stream.
func (a *addresses) ahead(id string) {
	if _, ok := a.lookup(id); ok || a.s.listedOffline(id) {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if slices.Contains(a.want, id) || len(a.want) >= maxAddresses {
		return
	}
	a.want = append(a.want, id)
	if !a.busy {
		a.busy = true
		a.s.background(a.fill)
	}
}

func (a *addresses) fill() {
	ctx := a.s.ctx
	select {
	case <-time.After(aheadWait):
	case <-ctx.Done():
	}
	for {
		a.mu.Lock()
		if len(a.want) == 0 || ctx.Err() != nil {
			a.want, a.busy = nil, false
			a.mu.Unlock()
			return
		}
		id := a.want[0]
		a.mu.Unlock()
		if _, ok := a.lookup(id); !ok && a.s.keep.turn(ctx, false) == nil {
			urls, err := a.s.nvr.streamURLs(ctx, id)
			a.s.keep.answered(err)
			if err != nil {
				// Whoever opens the camera asks again. Until then this is
				// remembered, so that it is not asked with every picture.
				urls = nil
			}
			if ctx.Err() == nil && causeOf(err) != CauseRateLimited {
				a.keep(id, urls)
			}
		}
		a.mu.Lock()
		if len(a.want) > 0 {
			a.want = a.want[1:]
		}
		a.mu.Unlock()
	}
}

const (
	// sharpKeep is how long a sharp picture is given again.
	sharpKeep = 5 * time.Second
	// sharpWait bounds the wait for one: the live picture is coming too.
	sharpWait = 4 * time.Second
	// sharpAgain is how long a camera that has none is not asked again.
	sharpAgain = time.Hour
	maxSharp   = 4
)

// sharpStills are the pictures shown while a live view starts.
type sharpStills struct {
	s *Service

	mu   sync.Mutex
	m    map[string]*sharpStill
	none map[string]time.Time
}

type sharpStill struct {
	ready chan struct{}
	at    time.Time
	data  []byte
	err   error
	sized map[int][]byte
}

func newSharpStills(s *Service) *sharpStills {
	return &sharpStills{s: s, m: map[string]*sharpStill{}, none: map[string]time.Time{}}
}

// get returns a picture of now in the camera's best quality. ok is false
// when there is none in time.
func (p *sharpStills) get(ctx context.Context, id string, width int) (Picture, bool) {
	p.mu.Lock()
	if time.Since(p.none[id]) < sharpAgain {
		p.mu.Unlock()
		return Picture{}, false
	}
	e := p.m[id]
	if e == nil || time.Since(e.at) > sharpKeep {
		e = &sharpStill{ready: make(chan struct{}), at: time.Now()}
		p.m[id] = e
		for old, o := range p.m {
			if len(p.m) > maxSharp && o != e && time.Since(o.at) > sharpWait {
				delete(p.m, old)
			}
		}
		if !p.s.background(func() { p.fetch(id, e) }) {
			delete(p.m, id)
			p.mu.Unlock()
			return Picture{}, false
		}
	}
	p.mu.Unlock()
	select {
	case <-e.ready:
	case <-ctx.Done():
		return Picture{}, false
	}
	if e.err != nil {
		return Picture{}, false
	}
	return Picture{Data: p.scaled(e, width), At: e.at}, true
}

func (p *sharpStills) fetch(id string, e *sharpStill) {
	defer close(e.ready)
	ctx, cancel := context.WithTimeout(p.s.ctx, sharpWait)
	defer cancel()
	if e.err = p.s.keep.turn(ctx, true); e.err != nil {
		return
	}
	at := time.Now()
	e.data, e.err = p.s.nvr.sharpSnapshot(ctx, id)
	p.s.keep.answered(e.err)
	p.mu.Lock()
	defer p.mu.Unlock()
	e.at = at
	if e.err == nil {
		return
	}
	delete(p.m, id)
	var f *fault
	if errors.As(e.err, &f) && f.cause == CauseOther && f.status >= 400 {
		p.none[id] = time.Now()
	}
}

func (p *sharpStills) scaled(e *sharpStill, width int) []byte {
	if !slices.Contains(SharpWidths, width) {
		return e.data
	}
	p.s.scaleMu.Lock()
	defer p.s.scaleMu.Unlock()
	if d := e.sized[width]; d != nil {
		return d
	}
	small, ok := scaleJPEG(e.data, width)
	if !ok {
		small = e.data
	}
	if e.sized == nil {
		e.sized = map[int][]byte{}
	}
	e.sized[width] = small
	return small
}

// background runs f until it ends; Close waits for it. False when the
// service is closed.
func (s *Service) background(f func()) bool {
	s.listMu.Lock()
	defer s.listMu.Unlock()
	if s.ctx.Err() != nil {
		return false
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		f()
	}()
	return true
}
