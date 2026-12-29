package camera

import (
	"context"
	"crypto/tls"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// relay is one running live stream: it serves the HLS files of a camera
// until its source ends or it is closed.
type relay interface {
	http.Handler
	// Wait blocks until the source has ended and returns why.
	Wait() error
	// Close stops the relay. Safe to call more than once.
	Close()
}

// relayOptions is what a relay needs besides the stream address.
type relayOptions struct {
	TLS    *tls.Config
	Logger *slog.Logger
	Camera string
	// NoAudio relays the picture only (config cameras.no_audio).
	NoAudio bool
	// For the log line that says what a start waited for.
	Quality          string
	Began, Addressed time.Time
}

type reserveKey struct{}

// WithReserve marks a request that must leave n live streams free: it may
// start a stream only while more than n of the cap are unused (but always
// one, whatever n). The gateway sets it for household members, so they
// cannot take the owner's last stream.
func WithReserve(ctx context.Context, n int) context.Context {
	return context.WithValue(ctx, reserveKey{}, n)
}

func reserveOf(ctx context.Context) int {
	n, _ := ctx.Value(reserveKey{}).(int)
	if n < 0 {
		return 0
	}
	return n
}

// relayStarter opens the stream at url and returns once the relay can
// answer playlist requests.
type relayStarter func(ctx context.Context, url string, opt relayOptions) (relay, error)

// streamKey is what a relay carries: one camera in one quality.
type streamKey struct{ camera, quality string }

// leftAfter is how long a relay goes without a request before it counts as
// left: a player asks for the playlist again every segment, and a segment is
// as long as the camera's keyframe interval (five seconds at most). At the
// cap such a relay makes room for a new viewer; otherwise it runs on for the
// idle timeout.
const leftAfter = 8 * time.Second

// streams owns the live relays: one per camera and quality, started by its
// first viewer, stopped when idle, capped in number.
type streams struct {
	ctx   context.Context
	max   int
	idle  time.Duration
	log   *slog.Logger
	start func(ctx context.Context, key streamKey) (relay, error)
	left  time.Duration // leftAfter

	mu     sync.Mutex
	m      map[streamKey]*stream
	closed bool
	wg     sync.WaitGroup
}

type stream struct {
	key   streamKey
	ready chan struct{} // closed once rl or err is set
	rl    relay
	err   error
	last  atomic.Int64 // unix nanos of the last request
	// active counts requests being answered: a playlist request that waits
	// for the first segment is a viewer, not idleness.
	active atomic.Int32
	// failedAt is set with err: the entry stays that long so retries are
	// answered from memory.
	failedAt time.Time
}

func newStreams(ctx context.Context, max int, idle time.Duration, log *slog.Logger,
	start func(ctx context.Context, key streamKey) (relay, error)) *streams {
	s := &streams{ctx: ctx, max: max, idle: idle, left: leftAfter, log: log, start: start, m: map[streamKey]*stream{}}
	s.wg.Add(1)
	go s.janitor()
	return s
}

// serve answers one request from the key's relay, starting it when
// there is none. The request counts as activity until it is answered.
func (s *streams) serve(w http.ResponseWriter, r *http.Request, key streamKey) error {
	st, err := s.acquire(r.Context(), key)
	if err != nil {
		return err
	}
	defer func() {
		st.last.Store(time.Now().UnixNano())
		st.active.Add(-1)
	}()
	st.rl.ServeHTTP(w, r)
	return nil
}

// acquire returns the key's stream with its relay running and one
// request counted as active on it; the caller ends that request.
func (s *streams) acquire(ctx context.Context, key streamKey) (*stream, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	st := s.m[key]
	if st != nil && st.err != nil && time.Since(st.failedAt) >= failureHold {
		delete(s.m, key)
		st = nil
	}
	if st == nil {
		// A request that leaves streams free for others (WithReserve)
		// starts none of the last ones; it can always join a running one.
		limit := s.max - reserveOf(ctx)
		if limit < 1 {
			limit = 1
		}
		var left []relay
		busy := false
		for s.running() >= limit && !busy {
			if rl := s.evict(); rl != nil {
				left = append(left, rl)
			} else {
				busy = true
			}
		}
		if len(left) > 0 {
			go func() {
				for _, rl := range left {
					rl.Close() // its run goroutine logs the end
				}
			}()
		}
		if busy {
			s.mu.Unlock()
			return nil, ErrBusy
		}
		st = &stream{key: key, ready: make(chan struct{})}
		st.last.Store(time.Now().UnixNano())
		s.m[key] = st
		s.wg.Add(1)
		go s.run(st)
	}
	st.active.Add(1)
	s.mu.Unlock()
	st.last.Store(time.Now().UnixNano())

	select {
	case <-st.ready:
	case <-ctx.Done():
		st.active.Add(-1)
		return nil, ctx.Err()
	}
	if st.err != nil {
		st.active.Add(-1)
		return nil, st.err
	}
	return st, nil
}

// evict takes out the relay that was left longest ago and returns it for
// the caller to close, or nil when somebody watches every one of them.
// Caller holds mu.
func (s *streams) evict() relay {
	var oldest *stream
	for _, st := range s.m {
		select {
		case <-st.ready:
		default:
			continue
		}
		if st.err != nil || st.active.Load() > 0 || time.Since(time.Unix(0, st.last.Load())) < s.left {
			continue
		}
		if oldest == nil || st.last.Load() < oldest.last.Load() {
			oldest = st
		}
	}
	if oldest == nil {
		return nil
	}
	delete(s.m, oldest.key)
	return oldest.rl
}

// running counts entries that are starting or live. Caller holds mu.
func (s *streams) running() int {
	n := 0
	for _, st := range s.m {
		select {
		case <-st.ready:
			if st.err == nil {
				n++
			}
		default:
			n++
		}
	}
	return n
}

func (s *streams) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running()
}

// run starts one relay and stays with it until it ends.
func (s *streams) run(st *stream) {
	defer s.wg.Done()
	ctx, cancel := context.WithTimeout(s.ctx, startTimeout)
	rl, err := s.start(ctx, st.key)
	cancel()

	s.mu.Lock()
	if err == nil && s.closed {
		err = ErrClosed
		rl.Close()
	}
	if err != nil {
		st.err, st.failedAt = err, time.Now()
		close(st.ready)
		s.mu.Unlock()
		s.log.Warn("camera: live stream did not start", "camera", st.key.camera, "quality", st.key.quality, "error", publicError(err))
		return
	}
	st.rl = rl
	st.last.Store(time.Now().UnixNano())
	close(st.ready)
	s.mu.Unlock()
	s.log.Info("camera: live stream started", "camera", st.key.camera, "quality", st.key.quality)

	werr := rl.Wait()
	rl.Close()
	s.mu.Lock()
	if s.m[st.key] == st {
		delete(s.m, st.key)
	}
	s.mu.Unlock()
	if werr != nil {
		s.log.Info("camera: live stream ended", "camera", st.key.camera, "quality", st.key.quality, "reason", "source closed")
	} else {
		s.log.Info("camera: live stream ended", "camera", st.key.camera, "quality", st.key.quality)
	}
}

// janitor stops relays nobody has asked for within the idle timeout and
// forgets old failures.
func (s *streams) janitor() {
	defer s.wg.Done()
	every := s.idle / 4
	if every < 250*time.Millisecond {
		every = 250 * time.Millisecond
	}
	if every > 5*time.Second {
		every = 5 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case now := <-t.C:
			var stop []relay
			s.mu.Lock()
			for key, st := range s.m {
				select {
				case <-st.ready:
				default:
					continue
				}
				if st.err != nil {
					if now.Sub(st.failedAt) >= failureHold {
						delete(s.m, key)
					}
					continue
				}
				if st.active.Load() == 0 && now.Sub(time.Unix(0, st.last.Load())) >= s.idle {
					delete(s.m, key)
					stop = append(stop, st.rl)
				}
			}
			s.mu.Unlock()
			for _, rl := range stop {
				rl.Close() // its run goroutine logs the end
			}
		}
	}
}

// closeAll stops every relay and waits for their goroutines. The context
// the streams were made with must already be cancelled.
func (s *streams) closeAll() {
	s.mu.Lock()
	s.closed = true
	var stop []relay
	for key, st := range s.m {
		select {
		case <-st.ready:
			if st.rl != nil {
				stop = append(stop, st.rl)
			}
			delete(s.m, key)
		default: // still starting: run sees closed and stops it
		}
	}
	s.mu.Unlock()
	for _, rl := range stop {
		rl.Close()
	}
	s.wg.Wait()
}
