package camera

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"time"
)

// Limits of the snapshot keeper. They hold for all cameras and all
// clients together: a console refuses or stalls when it is asked for many
// pictures at once.
const (
	// keepGap is the least time between two requests: five a second.
	keepGap = 200 * time.Millisecond
	// keepSlots is how many requests run at once, and keepFailingSlots how
	// many of them cameras that keep failing may hold, so a few dead
	// cameras do not stall the healthy ones.
	keepSlots        = 3
	keepFailingSlots = 2
	// attemptTimeout bounds one request for a picture.
	attemptTimeout = 4 * time.Second
	// keepWanted is how long after its last request a camera is still
	// refreshed, and keepEvery how old its picture gets meanwhile.
	keepWanted = 30 * time.Second
	keepEvery  = 10 * time.Second

	// freshWait is how long a caller waits for a newer picture before it
	// is given the last one, and firstWait how long for a first picture.
	freshWait = 2500 * time.Millisecond
	firstWait = 8 * time.Second
	// recentPicture is the oldest picture given to a caller that did not
	// say it can show one with its age.
	recentPicture = 60 * time.Second

	// Waits after a failure: retryFirst, doubled each time up to retryMax,
	// each with jitter. A refused key and a camera the console calls
	// disconnected wait retrySlow.
	retryFirst = 400 * time.Millisecond
	retryMax   = 8 * time.Second
	retrySlow  = 15 * time.Second
	// giveUpAfter is how many failures in a row end the wait of a caller
	// that has no picture yet.
	giveUpAfter = 3

	// pauseFirst is the pause after a 429 that names none, doubled each
	// time up to pauseMax, which also bounds a Retry-After.
	pauseFirst = 2 * time.Second
	pauseMax   = 60 * time.Second

	// maxShots and maxShotBytes bound the pictures in memory. The one
	// asked for longest ago goes first.
	maxShots     = 128
	maxShotBytes = 64 << 20
)

// Picture is a camera's last good snapshot, and how the camera is doing.
type Picture struct {
	Data []byte
	// At is when it was taken.
	At time.Time
	// State is CauseOK while the pictures keep coming, CauseOffline when
	// the console calls the camera disconnected, and otherwise why the
	// last request for a newer picture brought none.
	State Cause
}

// shot is what the keeper knows of one camera.
type shot struct {
	id     string
	data   []byte
	at     time.Time      // when data was taken
	sized  map[int][]byte // data scaled down, by width
	asked  time.Time      // the last request for it
	due    bool           // a caller waits for a newer picture
	busy   bool           // a request is under way
	after  time.Time      // no request before this
	fails  int            // failures in a row
	err    error          // of the last request, nil when it brought a picture
	change chan struct{}  // closed when a request ends
}

// keeper refreshes the pictures of the cameras somebody is looking at:
// one queue, the camera with the oldest picture first.
type keeper struct {
	ctx     context.Context
	fetch   func(ctx context.Context, id string) ([]byte, error)
	offline func(id string) bool
	// ended is told how each request ended and how many failed in a row.
	ended func(id string, err error, fails int)
	wake  chan struct{}
	wg    sync.WaitGroup

	mu      sync.Mutex
	running bool
	closed  bool
	shots   map[string]*shot
	busy    int
	next    time.Time // no request starts before this
	paused  time.Time // the console asked for a pause until then
	pauses  int       // 429 answers in a row
}

func newKeeper(ctx context.Context) *keeper {
	return &keeper{ctx: ctx, wake: make(chan struct{}, 1), shots: map[string]*shot{}}
}

func (k *keeper) poke() {
	select {
	case k.wake <- struct{}{}:
	default:
	}
}

// get returns the camera's picture. One younger than ttl is returned at
// once; otherwise a newer one is asked for and the caller waits a bounded
// time for it. anyAge says the caller shows a picture's age, so the last
// one is better than an error however old it is. The error is the last
// request's.
func (k *keeper) get(ctx context.Context, id string, ttl time.Duration, anyAge bool) (Picture, error) {
	now := time.Now()
	fresh, first := now.Add(freshWait), now.Add(firstWait)
	timer := time.NewTimer(freshWait)
	defer timer.Stop()
	asked := false
	var was *shot
	for {
		k.mu.Lock()
		if k.closed {
			k.mu.Unlock()
			return Picture{}, ErrClosed
		}
		if was != nil && errors.Is(was.err, ErrNotFound) {
			k.mu.Unlock()
			return Picture{}, ErrNotFound // its entry is gone already
		}
		s := k.shotLocked(id)
		was = s
		now = time.Now()
		s.asked = now
		if s.data != nil && now.Sub(s.at) < ttl {
			p := k.pictureLocked(s)
			k.mu.Unlock()
			return p, nil
		}
		if !asked {
			asked = true
			s.due = true
			k.startLocked()
		}
		offline := s.err != nil && k.offline(id)
		usable := s.data != nil && (anyAge || (now.Sub(s.at) < recentPicture && !offline))
		// No newer picture will come in time: the camera is waiting out a
		// failure or the console asked for a pause.
		hold := later(s.after, k.paused)
		switch {
		case usable && (!now.Before(fresh) || (!s.busy && hold.After(fresh))):
			p := k.pictureLocked(s)
			k.mu.Unlock()
			return p, nil
		case !usable && s.err != nil && (offline || terminal(s.err) || s.fails >= giveUpAfter ||
			!now.Before(first) || (!s.busy && hold.After(first))):
			err := s.err
			if offline {
				err = &fault{cause: CauseOffline, detail: "the console calls the camera disconnected", base: ErrOffline}
			}
			k.mu.Unlock()
			return Picture{}, err
		case !usable && !now.Before(first):
			paused := now.Before(k.paused)
			k.mu.Unlock()
			if paused {
				return Picture{}, &fault{cause: CauseRateLimited, detail: "waiting out a pause the console asked for"}
			}
			return Picture{}, &fault{cause: CauseTimeout, detail: "no picture in time"}
		}
		until := first
		if usable {
			until = fresh
		}
		change := s.change
		k.mu.Unlock()

		timer.Reset(time.Until(until))
		select {
		case <-change:
		case <-timer.C:
		case <-ctx.Done():
			return Picture{}, ctx.Err() // the request goes on for the next caller
		case <-k.ctx.Done():
			return Picture{}, ErrClosed
		}
	}
}

// terminal reports whether asking again soon cannot help.
func terminal(err error) bool {
	return errors.Is(err, ErrNotFound) || causeOf(err) == CauseAuth
}

func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func (k *keeper) pictureLocked(s *shot) Picture {
	p := Picture{Data: s.data, At: s.at, State: causeOf(s.err)}
	if s.err != nil && k.offline(s.id) {
		p.State = CauseOffline
	}
	return p
}

// shotLocked is the camera's entry, made when there is none.
func (k *keeper) shotLocked(id string) *shot {
	s := k.shots[id]
	if s == nil {
		s = &shot{id: id, change: make(chan struct{})}
		k.shots[id] = s
		k.trimLocked(s)
	}
	return s
}

// trimLocked forgets the cameras asked for longest ago until the rest fit
// the bounds. keep and any camera with a request under way stay.
func (k *keeper) trimLocked(keep *shot) {
	for {
		size := 0
		var oldest *shot
		for _, s := range k.shots {
			size += len(s.data)
			for _, d := range s.sized {
				size += len(d)
			}
			if s != keep && !s.busy && (oldest == nil || s.asked.Before(oldest.asked)) {
				oldest = s
			}
		}
		if oldest == nil || (len(k.shots) <= maxShots && size <= maxShotBytes) {
			return
		}
		close(oldest.change) // a caller still waiting looks again
		delete(k.shots, oldest.id)
	}
}

func (k *keeper) startLocked() {
	if !k.running {
		k.running = true
		k.wg.Add(1)
		go k.run()
	}
	k.poke()
}

// run starts the requests, one at a time and spaced, until the service
// closes.
func (k *keeper) run() {
	defer k.wg.Done()
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()
	for k.ctx.Err() == nil {
		k.mu.Lock()
		now := time.Now()
		s, at := k.pickLocked(now)
		if s != nil {
			s.busy, s.due = true, false
			k.busy++
			k.next = now.Add(keepGap)
			k.wg.Add(1)
			go k.ask(s)
			k.mu.Unlock()
			continue
		}
		k.mu.Unlock()
		wait := time.Hour
		if !at.IsZero() {
			wait = max(time.Until(at), time.Millisecond)
		}
		timer.Reset(wait)
		select {
		case <-k.wake:
		case <-timer.C:
		case <-k.ctx.Done():
		}
	}
}

// pickLocked is the camera to ask for now, or when to look again (zero:
// when something changes).
func (k *keeper) pickLocked(now time.Time) (*shot, time.Time) {
	if k.busy >= keepSlots {
		return nil, time.Time{}
	}
	failing := 0
	for _, s := range k.shots {
		if s.busy && s.fails > 1 {
			failing++
		}
	}
	gate := later(k.next, k.paused)
	var best *shot
	var soonest time.Time
	for _, s := range k.shots {
		if s.busy || now.Sub(s.asked) > keepWanted || (s.fails > 1 && failing >= keepFailingSlots) {
			continue
		}
		at := s.after
		if !s.due && s.err == nil {
			at = later(at, s.at.Add(keepEvery))
		}
		at = later(at, gate)
		if at.After(now) {
			if soonest.IsZero() || at.Before(soonest) {
				soonest = at
			}
			continue
		}
		if best == nil || s.at.Before(best.at) || (s.at.Equal(best.at) && s.asked.Before(best.asked)) {
			best = s
		}
	}
	return best, soonest
}

// ask makes one request and records how it ended.
func (k *keeper) ask(s *shot) {
	defer k.wg.Done()
	ctx, cancel := context.WithTimeout(k.ctx, attemptTimeout)
	defer cancel()
	start := time.Now()
	data, err := k.fetch(ctx, s.id)

	k.mu.Lock()
	now := time.Now()
	s.busy = false
	k.busy--
	s.err = err
	switch cause := causeOf(err); {
	case err == nil:
		// The picture is as old as the request at most.
		s.data, s.at, s.sized = data, start, nil
		s.fails, s.after = 0, time.Time{}
		k.pauses = 0
		k.trimLocked(s)
	case errors.Is(err, ErrNotFound):
		s.fails++
		if k.shots[s.id] == s {
			delete(k.shots, s.id)
		}
	case cause == CauseRateLimited:
		k.pauseLocked(now, err)
	default:
		s.fails++
		wait := retrySlow
		if cause != CauseAuth && !k.offline(s.id) {
			wait = min(retryFirst<<min(s.fails-1, 10), retryMax)
		}
		s.after = now.Add(jitter(wait))
	}
	fails := s.fails
	k.signalLocked(s)
	k.mu.Unlock()
	k.poke()
	if k.ctx.Err() == nil {
		k.ended(s.id, err, fails)
	}
}

func (k *keeper) signalLocked(s *shot) {
	close(s.change)
	s.change = make(chan struct{})
}

// pauseLocked holds every request back after a 429.
func (k *keeper) pauseLocked(now time.Time, err error) {
	wait := min(pauseFirst<<min(k.pauses, 10), pauseMax)
	k.pauses++
	var f *fault
	if errors.As(err, &f) && f.retryAfter > 0 {
		wait = min(f.retryAfter, pauseMax)
	}
	k.paused = later(k.paused, now.Add(wait))
}

// jitter spreads d over 75 to 125 percent of itself.
func jitter(d time.Duration) time.Duration {
	return d*3/4 + rand.N(d/2)
}

// stateChanged tells the keeper a camera's connection state changed or was
// learned: who waits for it looks again, and one that came back is asked
// for without waiting out its last failure.
func (k *keeper) stateChanged(id string, online bool) {
	k.mu.Lock()
	if s := k.shots[id]; s != nil {
		if online && s.err != nil && causeOf(s.err) != CauseAuth {
			s.after, s.fails = time.Time{}, 0
		}
		k.signalLocked(s)
	}
	k.mu.Unlock()
	k.poke()
}

// turn waits until one request other than a picture may start, so the
// camera list keeps to the same pace and pauses.
func (k *keeper) turn(ctx context.Context) error {
	for {
		k.mu.Lock()
		now := time.Now()
		at := later(k.next, k.paused)
		if !at.After(now) {
			k.next = now.Add(keepGap)
			k.mu.Unlock()
			return nil
		}
		k.mu.Unlock()
		if dl, ok := ctx.Deadline(); ok && at.After(dl) {
			return &fault{cause: CauseRateLimited, detail: "waiting out a pause the console asked for"}
		}
		t := time.NewTimer(at.Sub(now))
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
	}
}

// limited records a 429 answered to a request made with turn.
func (k *keeper) limited(err error) {
	k.mu.Lock()
	k.pauseLocked(time.Now(), err)
	k.mu.Unlock()
}

// stats counts the cameras being refreshed for GET /api/status.
func (k *keeper) stats() (watched, late int, oldest time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := time.Now()
	for _, s := range k.shots {
		if now.Sub(s.asked) > keepWanted {
			continue
		}
		watched++
		if s.err != nil && s.fails > 0 {
			late++
		}
		if s.data != nil {
			oldest = max(oldest, now.Sub(s.at))
		}
	}
	return watched, late, oldest
}

// close ends the requests under way and waits for them.
func (k *keeper) close() {
	k.mu.Lock()
	k.closed = true
	k.mu.Unlock()
	k.poke()
	k.wg.Wait()
}
