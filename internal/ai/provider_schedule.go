package ai

import (
	"context"
	"log"
	"slices"
	"time"

	"conduit/internal/monitoring"
)

// The order in which calls get the slots of a pool with a limit.
//
//   - Live calls (a person is waiting) go before background calls.
//   - Between people: whoever has the fewest calls running, then whoever was
//     served longest ago. Within one person: first come, first served. So
//     one person's ten sub-agents share the pool with another's one chat.
//   - A background call starts only when no live call waits, and never takes
//     the last free slot; with a limit of 1 it starts only when the pool has
//     been idle for a moment (a turn between two tool rounds looks idle).
//   - A background call that has waited backgroundAge may take any slot, one
//     such call at a time, unless two or more live calls are waiting.
//
// Nothing is interrupted: a running call keeps its slot until it returns.
// A pool without a limit has no order; its calls are only counted.
var (
	backgroundAge  = 10 * time.Minute
	backgroundIdle = 3 * time.Second
	waiterRecheck  = 500 * time.Millisecond // the time-based rules above
)

// backgroundMaxTokens bounds one background answer on a pool with a limit,
// so a job hands its slot back; a longer answer continues in another call.
const backgroundMaxTokens = 8192

// slotWaiter is one call asking for a slot.
type slotWaiter struct {
	who        string
	background bool
	since      time.Time
	ready      chan struct{} // closed when granted
	granted    bool
	aged       bool // granted by age
}

// freeLocked is how many slots are free. Callers hold p.mu.
func (p *throttlePool) freeLocked() int { return p.limit - int(p.inFlight.Load()) }

// cappedLocked reports whether who has max_per_person calls running.
func (p *throttlePool) cappedLocked(who string, running map[string]int) bool {
	return p.perPerson > 0 && running[who] >= p.perPerson
}

// nextLiveLocked picks the live waiter to serve next given the calls
// running per person, or -1. Callers hold p.mu.
func (p *throttlePool) nextLiveLocked(waiting []*slotWaiter, running map[string]int, served map[string]uint64) int {
	best := -1
	for i, w := range waiting {
		if w.background || p.cappedLocked(w.who, running) {
			continue
		}
		if best < 0 {
			best = i
			continue
		}
		b := waiting[best]
		if w.who == b.who { // arrival order within a person
			continue
		}
		if r, br := running[w.who], running[b.who]; r < br || (r == br && served[w.who] < served[b.who]) {
			best = i
		}
	}
	return best
}

// nextBackgroundLocked picks a background waiter that may start now, or -1.
func (p *throttlePool) nextBackgroundLocked(now time.Time) (i int, aged bool) {
	live, first := 0, -1
	for i, w := range p.queue {
		switch {
		case !w.background:
			if !p.cappedLocked(w.who, p.running) { // waiting for a slot, not for themselves
				live++
			}
		case first < 0:
			first = i
		}
	}
	if first < 0 {
		return -1, false
	}
	if live <= 1 && p.agedRunning == 0 && now.Sub(p.queue[first].since) >= backgroundAge {
		return first, true
	}
	if live > 0 {
		return -1, false
	}
	if p.limit == 1 {
		if now.Sub(p.lastLive) < backgroundIdle {
			return -1, false
		}
		return first, false
	}
	if p.freeLocked() < 2 {
		return -1, false
	}
	return first, false
}

// dispatchLocked hands out free slots. Callers hold p.mu.
func (p *throttlePool) dispatchLocked() {
	now := time.Now()
	for p.freeLocked() > 0 && len(p.queue) > 0 {
		i, aged := p.nextBackgroundLocked(now)
		if !aged {
			if l := p.nextLiveLocked(p.queue, p.running, p.served); l >= 0 {
				i = l
			}
		}
		if i < 0 {
			return
		}
		w := p.queue[i]
		p.queue = slices.Delete(p.queue, i, i+1)
		w.granted, w.aged = true, aged
		p.inFlight.Add(1)
		if aged {
			p.agedRunning++
		}
		if !w.background {
			p.running[w.who]++
			p.turn++
			p.served[w.who] = p.turn
		}
		close(w.ready)
	}
}

// freeSlot gives w's slot back.
func (p *throttlePool) freeSlot(w *slotWaiter) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inFlight.Add(-1)
	if w.aged {
		p.agedRunning--
	}
	if !w.background {
		if p.running[w.who]--; p.running[w.who] <= 0 {
			delete(p.running, w.who)
		}
		p.lastLive = time.Now()
	}
	p.dispatchLocked()
}

// ahead is how many waiting calls go before w as things stand.
func (p *throttlePool) ahead(w *slotWaiter) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	rest := slices.Clone(p.queue)
	running, served := map[string]int{}, map[string]uint64{}
	for k, v := range p.running {
		running[k] = v
	}
	for k, v := range p.served {
		served[k] = v
	}
	turn := p.turn
	for n := 0; ; n++ {
		i := p.nextLiveLocked(rest, running, served)
		if i < 0 { // everyone left is at their own limit
			return n
		}
		x := rest[i]
		if x == w {
			return n
		}
		rest = slices.Delete(rest, i, i+1)
		running[x.who]++
		turn++
		served[x.who] = turn
	}
}

// waitSlot takes a slot of a pool with a limit for ctx's caller.
func (p *throttlePool) waitSlot(ctx context.Context) (*slotWaiter, error) {
	w := &slotWaiter{who: callerOf(ctx), background: IsBackground(ctx), since: time.Now(), ready: make(chan struct{})}
	p.mu.Lock()
	p.queue = append(p.queue, w)
	p.dispatchLocked()
	granted, waiting := w.granted, len(p.queue)
	p.mu.Unlock()
	class := monitoring.QueueLive
	if w.background {
		class = monitoring.QueueBackground
	}
	if granted {
		monitoring.Perf().QueueWait.At(class).Observe(0)
		return w, nil
	}

	p.queued.Add(1)
	count := &p.waiting
	if w.background {
		count = &p.waitingBackground
	}
	count.Add(1)
	defer count.Add(-1)
	log.Printf("[Throttle] provider %q model %q at limit %d (%d in flight): %s call queued (%d waiting) (conduit-38cz)",
		p.provider, p.model, p.limit, p.inFlight.Load(), monitoring.QueueClassLabel.Values[class], waiting)
	resume := pauseQueueClock(ctx)
	defer resume()
	if !w.background {
		defer waitTellerFrom(ctx).Waiting(WaitModel, func() int { return p.ahead(w) })()
	}
	tick := time.NewTicker(waiterRecheck)
	defer tick.Stop()
	for {
		select {
		case <-w.ready:
			waited := time.Since(w.since)
			p.noteWait(ctx, w, class, waited)
			if waited >= time.Second {
				log.Printf("[Throttle] provider %q model %q slot acquired after %s (conduit-38cz)", p.provider, p.model, waited.Round(time.Millisecond))
			}
			return w, nil
		case <-tick.C:
			p.mu.Lock()
			p.dispatchLocked()
			p.mu.Unlock()
		case <-ctx.Done():
			p.mu.Lock()
			got := w.granted
			if i := slices.Index(p.queue, w); i >= 0 {
				p.queue = slices.Delete(p.queue, i, i+1)
				p.dispatchLocked() // it may have been what held background back
			}
			p.mu.Unlock()
			if got { // granted in the same moment: hand it on
				p.freeSlot(w)
			}
			waited := time.Since(w.since)
			p.noteWait(ctx, w, class, waited)
			p.abandoned.Add(1)
			monitoring.Perf().QueueAbandoned.At(class).Inc()
			err := &ThrottleWaitError{Provider: p.provider, Model: p.model, Limit: p.limit, Waited: waited, Err: ctx.Err()}
			log.Printf("[Throttle] %v (conduit-38cz)", err)
			return nil, err
		}
	}
}

// noteWait records a finished wait.
func (p *throttlePool) noteWait(ctx context.Context, w *slotWaiter, class int, waited time.Duration) {
	addQueueTime(ctx, waited)
	monitoring.Perf().QueueWait.At(class).Observe(int64(waited))
	p.mu.Lock()
	defer p.mu.Unlock()
	if w.background {
		return
	}
	p.maxWait = max(p.maxWait, waited)
	if waited >= waitLongAfter {
		p.lastLong = time.Now()
	}
}

// boundBackground returns the output cap for a call on provider and model:
// tokens unchanged for a person's call and on a pool without a limit.
func (r *Router) boundBackground(ctx context.Context, provider, model string, tokens int) int {
	if r == nil || r.throttle == nil || !IsBackground(ctx) || r.throttle.pool(provider, r.modelOr(provider, model)).limit == 0 {
		return tokens
	}
	return min(tokens, backgroundMaxTokens) // 0 stays the provider's default
}
