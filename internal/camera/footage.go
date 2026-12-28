package camera

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Footage is what the console recorded: played from any moment
// (playback.go), stills of the past, clips to keep, and the events of the
// time before the gateway listened (backfill.go). It comes from the
// console's unofficial API (private.go) with a local user of its own; when
// that API changes, this fails and nothing else does.
type Footage struct {
	ctx  context.Context
	keep *keeper
	log  *slog.Logger
	api  *privateAPI
	user string
	pass string
	wg   sync.WaitGroup
	now  func() time.Time

	// scale makes a JPEG smaller, or says that it cannot.
	scale func(data []byte, width int) ([]byte, bool)

	// Next is the camera's first event at or after a time, zero for none;
	// nil when nobody knows.
	Next func(ctx context.Context, camera string, after time.Time) time.Time

	signMu sync.Mutex // one sign-in at a time

	mu                   sync.Mutex
	signed               time.Time // when the session began, zero without one
	refused              int       // sign-ins refused in a row
	missed               int       // sign-ins without an answer in a row
	blocked              time.Time // no sign-in before this
	fault                error     // why there is no session, or what last came unreadable
	noSmall              bool      // the console exports the full size only
	smallFails           int       // in a row
	cams                 []RecordedCamera
	camsAt               time.Time
	gaps                 map[string][]Gap
	fillFirst, fillPause time.Duration

	early int // exports seen to begin early (positive) or end late

	stills   pastStillCache
	sessions map[string]*Playback
	clips    chan struct{} // one clip is made at a time
}

// Errors of recorded video.
var (
	// ErrNoFootage: nothing was recorded there.
	ErrNoFootage = errors.New("nothing was recorded there")
	// ErrFootageRefused: the console does not let the user in, or see it.
	ErrFootageRefused = errors.New("the camera system refuses the gateway's user for recorded video")
	// ErrTooRecent: the console has not written it yet.
	ErrTooRecent = errors.New("this was only just recorded; try again in a moment")
	// ErrSuperseded: a newer request of the same client took its place.
	ErrSuperseded = errors.New("a newer request took its place")
)

const (
	// A sign-in the console refused is not tried again soon: it locks an
	// account after a few.
	refusedFirst = 15 * time.Minute
	refusedMax   = 6 * time.Hour
	missedFirst  = 5 * time.Second
	missedMax    = 5 * time.Minute
	// sessionYoung: a session refused this soon after its start is not one
	// that expired.
	sessionYoung = 30 * time.Second

	recordedCache = 5 * time.Minute
	footageJSON   = 30 * time.Second
	exportTimeout = 40 * time.Second
	clipTimeout   = 5 * time.Minute
)

// RecordedCamera is from when on the console has video of a camera.
type RecordedCamera struct {
	ID string `json:"id"`
	// From is the oldest recording in Unix milliseconds, 0 for none.
	From int64 `json:"from"`
	// Always: it records all the time, not only when something happens.
	Always bool `json:"always"`
	// Gaps are periods without video that playback came upon.
	Gaps []Gap `json:"gaps,omitempty"`
}

// Gap is a period without a recording.
type Gap struct {
	From int64 `json:"from"`
	To   int64 `json:"to"`
}

func newFootage(ctx context.Context, opt Options, keep *keeper, logger *slog.Logger) (*Footage, error) {
	api, err := newPrivateAPI(opt.URL, opt.InsecureTLS, opt.CAFile)
	if err != nil {
		return nil, err
	}
	api.http.Timeout = clipTimeout // each request has a shorter one of its own
	return &Footage{ctx: ctx, keep: keep, log: logger, api: api, user: opt.Username, pass: opt.Password, now: time.Now, fillFirst: backfillFirst, fillPause: backfillPause,
		gaps: map[string][]Gap{}, sessions: map[string]*Playback{}, clips: make(chan struct{}, 1)}, nil
}

// Footage is the console's recorded video, nil without a user for it.
func (s *Service) Footage() *Footage { return s.footage }

func (f *Footage) close() {
	f.mu.Lock()
	for _, p := range f.sessions {
		p.cancel()
	}
	f.mu.Unlock()
	f.wg.Wait()
	f.api.close()
}

// State is "ok" (also before the first request), or why there is no
// recorded video now: "refused", "no_answer" or "unreadable".
func (f *Footage) State() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.fault == nil:
		return "ok"
	case errors.Is(f.fault, ErrFootageRefused):
		return "refused"
	case errors.Is(f.fault, errUnreadable):
		return "unreadable"
	}
	return "no_answer"
}

// errUnreadable: the console answered in a way this gateway does not know.
var errUnreadable = errors.New("the camera system's answer is not one this gateway can read")

func (f *Footage) setFault(err error) {
	f.mu.Lock()
	was := f.fault
	f.fault = err
	f.mu.Unlock()
	switch {
	case err != nil && (was == nil || was.Error() != err.Error()):
		f.log.Warn("cameras: no recorded video", "error", err)
	case err == nil && was != nil:
		f.log.Info("cameras: recorded video is back")
	}
}

// signIn makes a session when there is none, or replaces the one that began
// at old and was refused.
func (f *Footage) signIn(ctx context.Context, urgent bool, old time.Time) (time.Time, error) {
	f.signMu.Lock()
	defer f.signMu.Unlock()
	f.mu.Lock()
	signed, blocked, fault := f.signed, f.blocked, f.fault
	f.mu.Unlock()
	now := f.now()
	if !signed.IsZero() && !signed.Equal(old) {
		return signed, nil
	}
	if now.Before(blocked) {
		if fault == nil {
			fault = ErrFootageRefused
		}
		return time.Time{}, fault
	}
	if !signed.IsZero() && now.Sub(signed) < sessionYoung {
		// The console took the password and refuses its session: asking
		// again and again would not change that.
		return time.Time{}, f.block(ErrFootageRefused, true)
	}
	if err := f.keep.turn(ctx, urgent); err != nil {
		return time.Time{}, err
	}
	f.api.forget()
	ask, cancel := context.WithTimeout(ctx, footageJSON)
	defer cancel()
	a, err := f.api.login(ask, f.user, f.pass)
	switch {
	case ctx.Err() != nil:
		return time.Time{}, ctx.Err()
	case a.Status == http.StatusTooManyRequests || a.Status >= 500 || (err != nil && a.Status == 0):
		if a.Status == http.StatusTooManyRequests {
			f.keep.answered(limited(a))
		}
		return time.Time{}, f.block(fmt.Errorf("%w: no sign-in for recorded video", ErrUpstream), false)
	case err != nil:
		f.log.Warn("cameras: the console refused the user for recorded video", "error", err)
		return time.Time{}, f.block(ErrFootageRefused, true)
	}
	f.keep.answered(nil)
	f.mu.Lock()
	f.signed, f.refused, f.missed, f.blocked = f.now(), 0, 0, time.Time{}
	signed = f.signed
	f.mu.Unlock()
	return signed, nil
}

// block keeps from signing in for a while.
func (f *Footage) block(err error, refused bool) error {
	f.mu.Lock()
	var wait time.Duration
	if refused {
		wait = min(refusedFirst<<min(f.refused, 10), refusedMax)
		f.refused++
	} else {
		wait = min(missedFirst<<min(f.missed, 10), missedMax)
		f.missed++
	}
	f.signed, f.blocked = time.Time{}, f.now().Add(wait)
	f.mu.Unlock()
	f.setFault(err)
	return err
}

func limited(a answer) error {
	return &fault{cause: CauseRateLimited, status: a.Status, detail: "too many requests",
		retryAfter: retryAfter(a.Header.Get("Retry-After"), time.Now()), limits: limitHeaders(a.Header)}
}

// ask makes one request in the session, at the pace of all the others. A
// session that ran out is replaced once. urgent is a person waiting.
func (f *Footage) ask(ctx context.Context, path string, query url.Values, limit int64, urgent bool) (answer, error) {
	return f.askInto(ctx, path, query, limit, urgent, nil)
}

// askInto is ask that writes a good answer's body to file.
func (f *Footage) askInto(ctx context.Context, path string, query url.Values, limit int64, urgent bool, file *os.File) (answer, error) {
	if file == nil {
		short, cancel := context.WithTimeout(ctx, exportTimeout)
		defer cancel()
		ctx = short
	}
	var old time.Time
	for try := 0; ; try++ {
		signed, err := f.signIn(ctx, urgent, old)
		if err != nil {
			return answer{}, err
		}
		if err := f.keep.turn(ctx, urgent); err != nil {
			return answer{}, err
		}
		a, err := f.api.getInto(ctx, path, query, limit, file)
		switch {
		case ctx.Err() != nil:
			return a, ctx.Err()
		case err != nil:
			err = &fault{cause: CauseOther, detail: "no answer for recorded video"}
			f.setFault(err)
			return a, err
		case a.Status == http.StatusUnauthorized && try == 0:
			old = signed
			continue
		case a.Status == http.StatusUnauthorized:
			return a, f.block(ErrFootageRefused, true)
		case a.Status == http.StatusTooManyRequests:
			err := limited(a)
			f.keep.answered(err)
			return a, err
		}
		f.keep.answered(nil)
		switch {
		case a.Status == http.StatusForbidden:
			f.setFault(ErrFootageRefused)
			return a, ErrFootageRefused
		case a.Status == http.StatusNotFound || a.Status == http.StatusNoContent:
			return a, ErrNoFootage
		case a.Status != http.StatusOK:
			return a, &fault{cause: CauseServerError, status: a.Status, detail: "no recorded video"}
		case a.Cut:
			return a, errUnreadable
		}
		return a, nil
	}
}

// Cameras lists from when on there is video of each camera.
func (f *Footage) Cameras(ctx context.Context) ([]RecordedCamera, error) {
	f.mu.Lock()
	if f.cams != nil && f.now().Sub(f.camsAt) < recordedCache {
		defer f.mu.Unlock()
		return f.camerasLocked(), nil
	}
	f.mu.Unlock()
	a, err := f.ask(ctx, "cameras", nil, jsonLimit, true)
	if err != nil {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.cams != nil {
			return f.camerasLocked(), nil
		}
		return nil, err
	}
	var raw []probeCamera
	if json.Unmarshal(a.Body, &raw) != nil || len(raw) == 0 {
		f.setFault(errUnreadable)
		return nil, errUnreadable
	}
	out := make([]RecordedCamera, 0, len(raw))
	for _, c := range raw {
		if !ValidID(c.ID) {
			continue
		}
		r := RecordedCamera{ID: c.ID, Always: c.Recording.Mode == "always"}
		if c.Stats.Video.Start != nil && *c.Stats.Video.Start > 0 {
			r.From = int64(*c.Stats.Video.Start)
		}
		out = append(out, r)
	}
	f.setFault(nil)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cams, f.camsAt = out, f.now()
	return f.camerasLocked(), nil
}

func (f *Footage) camerasLocked() []RecordedCamera {
	out := append([]RecordedCamera(nil), f.cams...)
	for i := range out {
		out[i].Gaps = append([]Gap(nil), f.gaps[out[i].ID]...)
	}
	return out
}

const maxGaps = 64 // remembered for one camera

// noteGap remembers a period without video.
func (f *Footage) noteGap(id string, from, to time.Time) {
	g := Gap{From: from.UnixMilli(), To: to.UnixMilli()}
	if g.To <= g.From {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	list := append(f.gaps[id], g)
	sort.Slice(list, func(i, j int) bool { return list[i].From < list[j].From })
	out := list[:0]
	for _, g := range list {
		if n := len(out); n > 0 && g.From <= out[n-1].To {
			out[n-1].To = max(out[n-1].To, g.To)
			continue
		}
		out = append(out, g)
	}
	f.gaps[id] = out[max(0, len(out)-maxGaps):]
}

// channelOf is the console's number of a quality. The full size is 0.
func channelOf(quality string) int {
	switch quality {
	case "medium":
		return 1
	case "low":
		return 2
	}
	return 0
}

// export asks for the video of [from, to). ErrNoFootage means that there is
// none.
func (f *Footage) export(ctx context.Context, id, quality string, from, to time.Time, limit int64) (*movie, error) {
	channel := channelOf(quality)
	f.mu.Lock()
	if f.noSmall {
		channel = 0
	}
	f.mu.Unlock()
	m, err := f.exportChannel(ctx, id, channel, from, to, limit)
	if channel != 0 && err == nil {
		f.mu.Lock()
		f.smallFails = 0
		f.mu.Unlock()
	}
	if channel == 0 || err == nil || ctx.Err() != nil || errors.Is(err, ErrFootageRefused) || causeOf(err) == CauseRateLimited {
		return m, err
	}
	// Is it the smaller size that the console does not have? One failure may
	// be chance; after two in a row it is not asked for again.
	full, err := f.exportChannel(ctx, id, 0, from, to, limit)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.smallFails++
	f.noSmall = f.smallFails > 1
	gone := f.noSmall
	f.mu.Unlock()
	if gone {
		f.log.Info("cameras: the console exports recorded video in full size only")
	}
	return full, nil
}

func (f *Footage) exportChannel(ctx context.Context, id string, channel int, from, to time.Time, limit int64) (*movie, error) {
	a, err := f.ask(ctx, "video/export", url.Values{"camera": {id}, "channel": {strconv.Itoa(channel)},
		"start": {queryTime(from)}, "end": {queryTime(to)}}, limit, true)
	if err != nil {
		return nil, err
	}
	if len(a.Body) == 0 {
		return nil, ErrNoFootage
	}
	m, err := readMovie(bytes.NewReader(a.Body), int64(len(a.Body)))
	if err != nil {
		if len(a.Body) < 4<<10 {
			return nil, ErrNoFootage // an index without samples
		}
		f.setFault(errUnreadable)
		return nil, errUnreadable
	}
	f.setFault(nil)
	return m, nil
}

// exportFile is exportChannel into a file; it returns the size.
func (f *Footage) exportFile(ctx context.Context, id string, channel int, from, to time.Time, file *os.File) (int64, error) {
	if _, err := file.Seek(0, 0); err != nil {
		return 0, err
	}
	if err := file.Truncate(0); err != nil {
		return 0, err
	}
	_, err := f.askInto(ctx, "video/export", url.Values{"camera": {id}, "channel": {strconv.Itoa(channel)},
		"start": {queryTime(from)}, "end": {queryTime(to)}}, maxClipBytes, true, file)
	if err != nil {
		return 0, err
	}
	info, err := file.Stat()
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

// PublicFootageError is what a client may be told.
func PublicFootageError(err error) string {
	for _, e := range []error{ErrNoFootage, ErrFootageRefused, ErrTooRecent, ErrSuperseded, errUnreadable, ErrBusy, ErrNotFound, ErrClosed, ErrNotBuilt} {
		if errors.Is(err, e) {
			return e.Error()
		}
	}
	return ErrUpstream.Error()
}
