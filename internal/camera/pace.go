package camera

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"
)

// The pace of every request to the console: pictures, the camera list, the
// event feed and the start of a live view share one budget. The console's
// own limit is not documented and may be shared with other programs, so the
// rate is found: it starts careful, is cut when the console answers 429 and
// grows back slowly. Requests are evenly spaced, never sent in bursts.
const (
	paceStart = 4.0 // requests a second
	paceMax   = 5.0
	paceMin   = 0.5
	// paceCut is what a 429 leaves of the rate. The answers to requests
	// that were already on their way (paceSettle) are the same news.
	paceCut    = 0.5
	paceSettle = time.Second
	// The rate grows by paceStep every paceEvery without a 429, and every
	// paceProbe once it is close to where the last one came.
	paceStep  = 0.2
	paceEvery = 15 * time.Second
	paceProbe = 2 * time.Minute
	paceNear  = 0.8
	paceIdle  = 4 * time.Second // the longest that idle waits

	// pauseFirst is the pause after a 429 that names none, doubled each
	// time up to pauseMax, which also bounds a Retry-After.
	pauseFirst = 2 * time.Second
	pauseMax   = 60 * time.Second
)

// pace is the budget. Its owner's lock guards it.
type pace struct {
	rate    float64
	refused float64   // the rate at the last 429, 0 before one
	changed time.Time // when the rate last changed
	cut     time.Time // when it was last cut
	next    time.Time // no request starts before this
	paused  time.Time // the console asked for a pause until then
	pauses  int       // 429 answers in a row
	urgent  int       // requests of a person waiting for a live view
}

// gate is when the next request may start.
func (p *pace) gate() time.Time { return later(p.next, p.paused) }

// take uses the budget for a request that starts now.
func (p *pace) take(now time.Time) {
	if p.rate == 0 {
		p.rate, p.changed = paceStart, now
	}
	step := paceEvery
	if p.refused > 0 && p.rate >= p.refused*paceNear {
		step = paceProbe
	}
	if p.rate < paceMax && now.Sub(p.changed) >= step {
		p.rate, p.changed = min(p.rate+paceStep, paceMax), now
	}
	p.next = now.Add(time.Duration(float64(time.Second) / p.rate))
}

// refuse takes a 429 into account and returns the pause it makes.
func (p *pace) refuse(now time.Time, err error) time.Duration {
	if p.rate == 0 {
		p.rate = paceStart
	}
	if now.Sub(p.cut) >= paceSettle {
		p.refused = p.rate
		p.rate = max(p.rate*paceCut, paceMin)
		p.changed, p.cut = now, now
		p.pauses++
	}
	wait := min(pauseFirst<<min(max(p.pauses-1, 0), 10), pauseMax)
	var f *fault
	if errors.As(err, &f) && f.retryAfter > 0 {
		wait = min(f.retryAfter, pauseMax)
	}
	p.paused = later(p.paused, now.Add(wait))
	return wait
}

// turn waits until one request other than a picture may start. An urgent
// one goes before every picture.
func (k *keeper) turn(ctx context.Context, urgent bool) error {
	if urgent {
		k.mu.Lock()
		k.pace.urgent++
		k.mu.Unlock()
		defer func() {
			k.mu.Lock()
			k.pace.urgent--
			k.mu.Unlock()
			k.poke()
		}()
	}
	for {
		k.mu.Lock()
		now := time.Now()
		at := k.pace.gate()
		if !urgent && k.pace.urgent > 0 {
			at = later(at, now.Add(50*time.Millisecond))
		}
		if !at.After(now) {
			k.pace.take(now)
			k.mu.Unlock()
			return nil
		}
		k.mu.Unlock()
		if dl, ok := ctx.Deadline(); ok && at.After(dl) {
			return errPaused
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

// idle waits until nobody else wants a request: until one could have started
// and none did for as long as one takes its turn. After paceIdle it goes
// ahead anyway, so that something busy all the time does not keep it out.
func (k *keeper) idle(ctx context.Context) error {
	latest := time.Now().Add(paceIdle)
	for {
		k.mu.Lock()
		now := time.Now()
		rate := k.pace.rate
		if rate == 0 {
			rate = paceStart
		}
		at := k.pace.gate().Add(time.Duration(float64(time.Second) / rate))
		urgent := k.pace.urgent > 0
		k.mu.Unlock()
		if !urgent && (!at.After(now) || now.After(latest)) {
			return nil
		}
		if !pause(ctx, 50*time.Millisecond) {
			return ctx.Err()
		}
	}
}

// errPaused: no request was made, the console asked for a pause.
var errPaused = &fault{cause: CauseRateLimited, detail: "waiting out a pause the console asked for"}

// answered records how a request made with turn ended.
func (k *keeper) answered(err error) {
	if err == errPaused {
		return
	}
	switch {
	case err == nil:
		k.mu.Lock()
		k.pace.pauses = 0
		k.mu.Unlock()
	case causeOf(err) == CauseRateLimited:
		k.mu.Lock()
		wait := k.pace.refuse(time.Now(), err)
		before, now := k.pace.refused, k.pace.rate
		k.mu.Unlock()
		k.refused(err, wait, before, now)
	}
}

// limitHeaders are the headers of a 429 that say what the limit is, as
// "name=value" pairs: rate-limit headers only, bounded.
func limitHeaders(h http.Header) string {
	var out []string
	for name, values := range h {
		n := strings.ToLower(name)
		if len(values) == 0 || !(strings.HasPrefix(n, "ratelimit") || strings.HasPrefix(n, "x-ratelimit") || strings.HasPrefix(n, "x-rate-limit")) {
			continue
		}
		v := strings.Map(func(r rune) rune {
			if r < 0x20 || r > 0x7e {
				return -1
			}
			return r
		}, values[0])
		out = append(out, n+"="+v[:min(len(v), 80)])
	}
	sort.Strings(out)
	return strings.Join(out[:min(len(out), 8)], " ")
}
