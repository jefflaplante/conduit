package camera

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sync"
	"time"
)

// Stills of the past, for scrubbing, and clips to keep.

const (
	pastWidth     = 640
	pastStills    = 96
	pastBytes     = 24 << 20
	pastStep      = time.Second // stills are asked for to this
	pastTimeout   = 8 * time.Second
	latestWaiting = 32 // clients whose wishes are remembered

	// MaxClip is the longest clip to keep.
	MaxClip      = 5 * time.Minute
	maxClipBytes = 2 << 30
)

type pastKey struct {
	camera string
	at     int64
	width  int
}

type pastPicture struct {
	pastKey
	data []byte
}

// pastStillCache holds the last stills and the requests under way.
type pastStillCache struct {
	mu     sync.Mutex
	have   []pastPicture // the least recently used first
	size   int
	flight map[pastKey]*pastFlight
	latest map[string]context.CancelCauseFunc // by client
}

type pastFlight struct {
	done chan struct{}
	data []byte
	err  error
}

// Still is what the camera saw at a moment, to the second, scaled down. Of
// one client only the newest wish counts: an older one still waiting ends
// with ErrSuperseded.
func (f *Footage) Still(ctx context.Context, id string, at time.Time, width int, client string) ([]byte, time.Time, error) {
	if !ValidID(id) {
		return nil, at, ErrNotFound
	}
	if at.After(f.now().Add(-2 * time.Second)) {
		return nil, at, ErrTooRecent
	}
	if !slices.Contains(Widths, width) {
		width = pastWidth
	}
	at = at.Truncate(pastStep)
	key := pastKey{id, at.UnixMilli(), width}
	c := &f.stills
	if client != "" {
		mine, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		c.mu.Lock()
		if c.latest == nil || len(c.latest) > latestWaiting {
			c.latest = map[string]context.CancelCauseFunc{}
		}
		if old := c.latest[client]; old != nil {
			old(ErrSuperseded)
		}
		c.latest[client] = cancel
		c.mu.Unlock()
		ctx = mine
	}
	for {
		c.mu.Lock()
		if i := slices.IndexFunc(c.have, func(p pastPicture) bool { return p.pastKey == key }); i >= 0 {
			p := c.have[i]
			c.have = append(slices.Delete(c.have, i, i+1), p)
			c.mu.Unlock()
			return p.data, at, nil
		}
		if fl := c.flight[key]; fl != nil {
			c.mu.Unlock()
			select {
			case <-fl.done:
				if fl.err != nil && ctx.Err() == nil && (errors.Is(fl.err, context.Canceled) || errors.Is(fl.err, ErrSuperseded)) {
					continue // the one who asked went away
				}
				return fl.data, at, fl.err
			case <-ctx.Done():
				return nil, at, context.Cause(ctx)
			}
		}
		if c.flight == nil {
			c.flight = map[pastKey]*pastFlight{}
		}
		fl := &pastFlight{done: make(chan struct{})}
		c.flight[key] = fl
		c.mu.Unlock()

		fl.data, fl.err = f.fetchStill(ctx, key, true)
		if ctx.Err() != nil {
			fl.err = context.Cause(ctx)
		}
		c.mu.Lock()
		delete(c.flight, key)
		if fl.err == nil {
			c.have = append(c.have, pastPicture{key, fl.data})
			c.size += len(fl.data)
			for len(c.have) > 1 && (len(c.have) > pastStills || c.size > pastBytes) {
				c.size -= len(c.have[0].data)
				c.have = slices.Delete(c.have, 0, 1)
			}
		}
		c.mu.Unlock()
		close(fl.done)
		return fl.data, at, fl.err
	}
}

func (f *Footage) fetchStill(ctx context.Context, key pastKey, urgent bool) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, pastTimeout)
	defer cancel()
	a, err := f.ask(ctx, "cameras/"+key.camera+"/recording-snapshot", url.Values{"ts": {queryTime(time.UnixMilli(key.at))}}, pictureLimit, urgent)
	if err != nil {
		return nil, err
	}
	return f.picture(a.Body, key.width)
}

// picture checks a JPEG and scales it down.
func (f *Footage) picture(data []byte, width int) ([]byte, error) {
	if http.DetectContentType(data) != "image/jpeg" {
		return nil, ErrNoFootage
	}
	if small, ok := f.scale(data, width); ok {
		return small, nil
	}
	return data, nil
}

// Thumbnail is the console's own picture of an event that has ended.
func (f *Footage) Thumbnail(ctx context.Context, event string) ([]byte, error) {
	if !ValidID(event) {
		return nil, ErrNoFootage
	}
	ctx, cancel := context.WithTimeout(ctx, pastTimeout)
	defer cancel()
	a, err := f.ask(ctx, "events/"+event+"/thumbnail", nil, pictureLimit, true)
	if err != nil {
		return nil, err
	}
	return f.picture(a.Body, stillWidth)
}

// Clip is a part of a recording in one file, its index first.
type Clip struct {
	m    *movie
	file *os.File
	free func()
	// Start is the clock time of its first picture.
	Start time.Time
}

// Write writes the file. The samples are read from disk as it goes.
func (c *Clip) Write(w io.Writer) error { return muxClip(w, c.m) }

// Close gives the space back.
func (c *Clip) Close() {
	_ = c.file.Close()
	c.free()
}

// Clip fetches [from, to). It waits on disk, in a file without a name,
// until Close. One is made at a time.
func (f *Footage) Clip(ctx context.Context, id, quality string, from, to time.Time) (*Clip, error) {
	switch {
	case !ValidID(id):
		return nil, ErrNotFound
	case to.After(f.now().Add(-recordLag)):
		return nil, ErrTooRecent
	case !to.After(from) || to.Sub(from) > MaxClip:
		return nil, errors.New("a clip is between nothing and five minutes long")
	}
	select {
	case f.clips <- struct{}{}:
	default:
		return nil, ErrBusy
	}
	free := func() { <-f.clips }
	file, err := os.CreateTemp("", "conduit-clip-*")
	if err != nil {
		free()
		return nil, err
	}
	_ = os.Remove(file.Name())
	c := &Clip{file: file, free: free}
	f.mu.Lock()
	channel := channelOf(quality)
	if f.noSmall[id] {
		channel = 0
	}
	f.mu.Unlock()
	size, err := f.exportFile(ctx, id, channel, from, to, file)
	if err != nil && channel != 0 && ctx.Err() == nil && !errors.Is(err, ErrFootageRefused) && causeOf(err) != CauseRateLimited {
		size, err = f.exportFile(ctx, id, 0, from, to, file)
	}
	if err == nil {
		c.m, err = readMovie(file, size)
	}
	if err != nil {
		c.Close()
		if errors.Is(err, errBadMovie) && size < 4<<10 {
			err = ErrNoFootage
		}
		return nil, err
	}
	c.Start = f.began(c.m, from, to).Add(c.m.video.dur(c.m.video.samples[0].at))
	return c, nil
}
