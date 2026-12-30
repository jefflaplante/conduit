package activity

import (
	"sync"
	"time"
)

// Series keeps a value over the last day at three resolutions: one second
// for five minutes, ten seconds for an hour, a minute for a day. A value is
// added over a span of time, which may lie in the past, so a call that
// reports only at its end is drawn where it ran.
type Series struct {
	// gauge averages what was added to a slot (memory, CPU); otherwise a
	// slot holds the sum, read back as a rate a second (tokens).
	gauge bool

	mu    sync.Mutex
	rings [3]ring
}

type ring struct {
	step int64 // seconds
	slot []slot
}

type slot struct {
	n      int64 // the slot's number since the epoch, 0 = empty
	sum, w float64
}

func newSeries(gauge bool) *Series {
	return &Series{gauge: gauge, rings: [3]ring{
		{1, make([]slot, 300)}, {10, make([]slot, 360)}, {60, make([]slot, 1440)},
	}}
}

// NewGauge returns a series of a measured level.
func NewGauge() *Series { return newSeries(true) }

// NewRate returns a series of amounts, read as a rate a second.
func NewRate() *Series { return newSeries(false) }

// Add records v over [from, to]: the level held (gauge) or the amount that
// came in (rate). A span longer than an hour is cut to its last hour.
func (s *Series) Add(from, to time.Time, v float64) {
	if s == nil {
		return
	}
	a, b := seconds(from), seconds(to)
	if b < a {
		a = b
	}
	if b-a > 3600 {
		if !s.gauge {
			v *= 3600 / (b - a)
		}
		a = b - 3600
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.rings {
		r := &s.rings[i]
		step := float64(r.step)
		if b-a < 1e-9 { // an instant
			n := int64(b / step)
			if c := r.at(n); c != nil {
				c.sum += v
				c.w++
			}
			continue
		}
		for n := int64(a / step); float64(n)*step < b; n++ {
			over := min(b, float64(n+1)*step) - max(a, float64(n)*step)
			if over <= 0 {
				continue
			}
			c := r.at(n)
			if c == nil {
				continue
			}
			if s.gauge {
				c.sum += v * over
			} else {
				c.sum += v * over / (b - a)
			}
			c.w += over
		}
	}
}

func seconds(t time.Time) float64 { return float64(t.UnixMicro()) / 1e6 }

// at returns slot n, emptied when it last held an older time, or nil when
// the ring has moved past n.
func (r *ring) at(n int64) *slot {
	c := &r.slot[int(n%int64(len(r.slot)))]
	if c.n > n {
		return nil
	}
	if c.n < n {
		*c = slot{n: n}
	}
	return c
}

// Points returns n values, each the average over step, the last one ending
// at now. A gauge that was not read in a slot repeats the value before it
// (0 before the first); a rate there is 0.
func (s *Series) Points(now time.Time, step time.Duration, n int) []float64 {
	if s == nil || n <= 0 {
		return nil
	}
	sec := max(int64(step/time.Second), 1)
	s.mu.Lock()
	defer s.mu.Unlock()
	r := &s.rings[2]
	for i := range s.rings {
		c := &s.rings[i]
		if sec%c.step == 0 && sec*int64(n) <= c.step*int64(len(c.slot)) {
			r = c
			break
		}
	}
	per := max(sec/r.step, 1)
	last := now.Unix() / r.step
	out := make([]float64, n)
	prev := 0.0
	for i := range out {
		end := last - int64(n-1-i)*per
		sum, w := 0.0, 0.0
		for k := end - per + 1; k <= end; k++ {
			if k <= 0 {
				continue
			}
			if c := r.slot[int(k%int64(len(r.slot)))]; c.n == k {
				sum += c.sum
				w += c.w
			}
		}
		switch {
		case !s.gauge:
			out[i] = sum / float64(per*r.step)
		case w > 0:
			prev = sum / w
			out[i] = prev
		default:
			out[i] = prev
		}
	}
	return out
}
