package detections

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"sync"
	"time"
)

const (
	// DefaultDays is how long detections and their stills are kept, and
	// DefaultStillBytes how much room the stills may take together.
	DefaultDays       = 30
	DefaultStillBytes = 1 << 30

	queueLen     = 2048 // feed messages waiting to be written
	writeTries   = 4
	writeTimeout = 10 * time.Second
	// tick extends the period of listening and looks for events that
	// were never ended.
	tick = 30 * time.Second
	// silentFor is how long an event counts as under way without news.
	silentFor = 10 * time.Minute
	// joinSpans: a connection back within this missed nothing worth
	// showing.
	joinSpans = int64(15 * time.Second / time.Millisecond)

	stillQueue = 8
	// stillWithin: a still that cannot be taken this soon after the
	// detection was heard of would not show it.
	stillWithin = 8 * time.Second
	// toldLate allows for a console whose clock is behind.
	toldLate   = time.Minute
	pruneBatch = 500
)

// Options configures a Recorder.
type Options struct {
	DB *sql.DB
	// Dir is where the stills go; "" keeps none.
	Dir        string
	Days       int
	StillBytes int64
	// Take returns the camera's picture taken at after or later, or an
	// error when none can be had now. It is never called twice at once.
	Take func(ctx context.Context, camera string, after time.Time) ([]byte, error)
	// Fetch returns the console's own picture of an event, ErrNotFound when
	// it has none. nil: there is no way to ask.
	Fetch func(ctx context.Context, event string) ([]byte, error)
	// Changed is told each detection that is new or changed. It must not
	// block.
	Changed func(Detection)
	// Listening is told when the feed connects or breaks.
	Listening func(bool)
	Logger    *slog.Logger
	Now       func() time.Time
}

// Recorder writes the feed to the store, one message after the other, and
// takes the stills.
type Recorder struct {
	*Store
	opt    Options
	stills stills
	log    *slog.Logger
	now    func() time.Time
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	in     chan message
	take   chan fresh

	mu        sync.Mutex
	listening bool
	lost      int
}

// message is one thing the feed said: an event, or that it is up or down.
type message struct {
	event *Event
	up    bool
	at    int64
}

// fresh is a new detection that wants a still, and when it was heard of.
type fresh struct {
	Detection
	heard time.Time
}

// Start closes what the last run left open and starts recording.
func Start(ctx context.Context, opt Options) (*Recorder, error) {
	if opt.Days <= 0 {
		opt.Days = DefaultDays
	}
	if opt.StillBytes <= 0 {
		opt.StillBytes = DefaultStillBytes
	}
	if opt.Logger == nil {
		opt.Logger = slog.Default()
	}
	if opt.Now == nil {
		opt.Now = time.Now
	}
	r := &Recorder{Store: NewStore(opt.DB), opt: opt, stills: stills{dir: opt.Dir}, log: opt.Logger, now: opt.Now,
		in: make(chan message, queueLen), take: make(chan fresh, stillQueue)}
	heard, err := r.lastHeard(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := r.CloseOpen(ctx, ms(r.now())+1, heard); err != nil {
		return nil, err
	}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	r.wg.Add(1)
	go r.write()
	if opt.Dir != "" && opt.Take != nil {
		r.wg.Add(1)
		go r.takeStills()
	}
	return r, nil
}

// Close stops recording. What the feed said before is written first.
func (r *Recorder) Close() {
	r.cancel()
	r.wg.Wait()
}

// Event takes one message of the feed. It never blocks.
func (r *Recorder) Event(e Event) { r.send(message{event: &e, at: ms(r.now())}) }

// Feed says that the feed connected or broke.
func (r *Recorder) Feed(up bool) { r.send(message{up: up, at: ms(r.now())}) }

func (r *Recorder) send(m message) {
	select {
	case r.in <- m:
	case <-r.ctx.Done():
	default:
		r.mu.Lock()
		r.lost++
		n := r.lost
		r.mu.Unlock()
		if n == 1 || n%100 == 0 {
			r.log.Warn("camera: detections come faster than they can be stored", "lost", n)
		}
	}
}

// IsListening reports whether the feed is connected.
func (r *Recorder) IsListening() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.listening
}

func (r *Recorder) write() {
	defer r.wg.Done()
	t := time.NewTicker(tick)
	defer t.Stop()
	var watch int64
	extend := func(at int64) {
		if watch != 0 {
			r.try(func(ctx context.Context) error { return r.ExtendWatch(ctx, watch, at) })
		}
	}
	handle := func(m message) {
		switch {
		case m.event != nil:
			r.record(*m.event, m.at)
		case m.up:
			if watch == 0 {
				r.try(func(ctx context.Context) (err error) { watch, err = r.OpenWatch(ctx, m.at); return err })
			}
			r.setListening(true)
		default:
			extend(m.at)
			watch = 0
			r.close(m.at+1, m.at)
			r.setListening(false)
		}
	}
	for {
		select {
		case m := <-r.in:
			handle(m)
		case <-t.C:
			now := ms(r.now())
			extend(now)
			r.close(now-int64(silentFor/time.Millisecond), 0)
		case <-r.ctx.Done():
			for {
				select {
				case m := <-r.in:
					handle(m)
					continue
				default:
				}
				break
			}
			now := ms(r.now())
			extend(now)
			r.close(now+1, now)
			return
		}
	}
}

func (r *Recorder) setListening(on bool) {
	r.mu.Lock()
	was := r.listening
	r.listening = on
	r.mu.Unlock()
	if was != on && r.opt.Listening != nil {
		r.opt.Listening(on)
	}
}

func (r *Recorder) record(e Event, at int64) {
	var d Detection
	var added, changed bool
	if !r.try(func(ctx context.Context) (err error) { d, added, changed, err = r.Put(ctx, e, at); return err }) || !changed {
		return
	}
	r.tell(d)
	if added && r.opt.Dir != "" && r.opt.Take != nil && r.ctx.Err() == nil {
		select {
		case r.take <- fresh{d, time.UnixMilli(at)}:
		default: // several at once: these go without
		}
	}
}

func (r *Recorder) close(heard, at int64) {
	var closed []Detection
	r.try(func(ctx context.Context) (err error) { closed, err = r.CloseOpen(ctx, heard, at); return err })
	for _, d := range closed {
		r.tell(d)
	}
}

func (r *Recorder) tell(d Detection) {
	if r.opt.Changed != nil {
		r.opt.Changed(d)
	}
}

// try runs one write, again after a moment while the database is busy.
// Writes finish even while the recorder closes.
func (r *Recorder) try(f func(context.Context) error) bool {
	var err error
	for i := 0; i < writeTries; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
		err = f(ctx)
		cancel()
		if err == nil {
			return true
		}
		if errors.Is(err, sql.ErrConnDone) || r.ctx.Err() != nil {
			break
		}
		time.Sleep(time.Duration(i+1) * 200 * time.Millisecond)
	}
	r.log.Warn("camera: a detection was not stored", "error", err)
	return false
}

func (r *Recorder) takeStills() {
	defer r.wg.Done()
	for {
		var d fresh
		select {
		case d = <-r.take:
		case <-r.ctx.Done():
			return
		}
		waited := r.now().Sub(d.heard)
		if waited > stillWithin || d.heard.Sub(time.UnixMilli(d.Start)) > toldLate {
			// It waited behind others, or the console told of it late: a
			// picture of now is not one of the event.
			continue
		}
		ctx, cancel := context.WithTimeout(r.ctx, stillWithin-waited)
		data, err := r.opt.Take(ctx, d.Camera, d.heard)
		cancel()
		if err != nil || len(data) == 0 {
			continue // the detection stands without one
		}
		if err := r.stills.write(d.ID, data); err != nil {
			r.log.Warn("camera: a still was not stored", "error", err)
			continue
		}
		var now Detection
		if !r.try(func(ctx context.Context) (err error) { now, err = r.SetStill(ctx, d.ID, int64(len(data))); return err }) {
			_ = r.stills.remove(d.ID)
			continue
		}
		r.tell(now)
		r.makeRoom()
	}
}

// makeRoom gives up the oldest stills once they hold too much.
func (r *Recorder) makeRoom() int {
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	over, err := r.stillsOver(ctx, r.opt.StillBytes)
	if err != nil {
		return 0
	}
	n := 0
	for _, id := range over {
		if r.stills.remove(id) != nil {
			continue
		}
		if _, err := r.SetStill(ctx, id, 0); err == nil {
			n++
		}
	}
	return n
}

// Still returns a detection's picture.
func (r *Recorder) Still(ctx context.Context, id int64) ([]byte, error) {
	d, err := r.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if !d.Still || r.opt.Dir == "" {
		return nil, ErrNotFound
	}
	if r.opt.Fetch == nil {
		return r.stills.read(id)
	}
	event, err := r.consoleEvent(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return r.stills.read(id)
	}
	if err != nil {
		return nil, err
	}
	data, err := r.opt.Fetch(ctx, event)
	if errors.Is(err, ErrNotFound) {
		_, _ = r.SetStill(ctx, id, 0)
	}
	if err != nil {
		return nil, err
	}
	if r.stills.write(id, data) == nil {
		_, _ = r.SetStill(ctx, id, int64(len(data)))
		r.makeRoom()
	}
	return data, nil
}

// Watched returns the periods of listening in [from, to), the one under way
// up to now.
func (r *Recorder) Watched(ctx context.Context, from, to int64) ([]Span, error) {
	spans, err := r.Store.Watched(ctx, from, to, joinSpans)
	if n := len(spans); err == nil && n > 0 && r.IsListening() {
		if now := ms(r.now()); now-spans[n-1].To <= 2*int64(tick/time.Millisecond) {
			spans[n-1].To = now
		}
	}
	return spans, err
}

// Prune deletes the detections older than the retention with their stills,
// and the oldest stills over the size limit. It returns the ids of the
// detections and the number of stills that went.
func (r *Recorder) Prune(ctx context.Context) (gone []int64, stills int, err error) {
	cutoff := r.cutoff()
	for ctx.Err() == nil {
		ids, err := r.expired(ctx, cutoff, pruneBatch)
		if err != nil || len(ids) == 0 {
			if err != nil {
				return gone, 0, err
			}
			break
		}
		if r.opt.Dir != "" {
			for _, id := range ids {
				if err := r.stills.remove(id); err != nil {
					return gone, 0, err
				}
			}
		}
		if err := r.remove(ctx, ids); err != nil {
			return gone, 0, err
		}
		gone = append(gone, ids...)
	}
	if err := ctx.Err(); err != nil {
		return gone, 0, err
	}
	if err := r.removeWatchBefore(ctx, cutoff); err != nil {
		return gone, 0, err
	}
	if r.opt.Dir == "" {
		return gone, 0, nil
	}
	stills = r.makeRoom()
	return gone, stills, r.stills.strays(func(id int64) bool {
		_, err := r.Get(ctx, id)
		return !errors.Is(err, ErrNotFound)
	})
}

func (r *Recorder) cutoff() int64 { return ms(r.now().AddDate(0, 0, -r.opt.Days)) }

// PrunePlan is what Prune would delete now.
func (r *Recorder) PrunePlan(ctx context.Context) (gone, stills int, err error) {
	if gone, err = r.countBefore(ctx, r.cutoff()); err != nil {
		return 0, 0, err
	}
	over, err := r.stillsOver(ctx, r.opt.StillBytes)
	return gone, len(over), err
}

// Dir is where the stills are.
func (r *Recorder) Dir() string { return r.opt.Dir }

// Days is the retention in effect.
func (r *Recorder) Days() int { return r.opt.Days }
