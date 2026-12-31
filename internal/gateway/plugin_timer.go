package gateway

import (
	"context"
	"maps"
	"sort"
	"sync"
	"time"

	"conduit/internal/plugins"
	"conduit/internal/principal"
)

// Plugin timers (docs/plugins.md, "A timer"): an entry with `tick` has the
// gateway call one of the plugin's tools every so often, for work that
// comes due with nobody asking (a schedule, a hold that ends). The call
// has origin "timer" and principal "system". A round is skipped, not
// queued, while another call of the plugin runs and while the gateway is
// draining, so a timer never piles up behind a slow plugin. The views a
// call reports changed are redrawn like any other call's. A failure is
// logged and warns in the `plugins` status check until a round succeeds.
//
// The rhythm is the entry's every_seconds unless the plugin asks for less:
// a successful call of the plugin, whatever started it, may carry
// `next_tick_seconds` in its result, and the timer then fires that long
// after the call returned, kept between pluginTickFloor and every_seconds
// (a player wants a round just after the track ends, not a minute later).
// A round whose result asks for nothing goes back to every_seconds. A
// round skipped while such a request was the last word is tried again
// after pluginTickFloor rather than a whole interval later.

// pluginTickFloor is the soonest a plugin may ask for its next round, and
// how long a skipped round waits when the plugin had asked for less than
// its interval.
const pluginTickFloor = 5 * time.Second

// pluginTimerSet keeps the timers' goroutines and how each last went.
type pluginTimerSet struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
	failed map[string]string // plugin -> why its last round failed
	// every overrides each entry's interval (tests).
	every time.Duration
	// floor overrides pluginTickFloor (tests).
	floor time.Duration
	// resched carries a plugin's request for its next round to its loop:
	// one slot each, the latest request wins.
	resched map[string]chan time.Duration
}

// startPluginTimers starts one loop per loaded plugin with a tick.
func (g *Gateway) startPluginTimers(ctx context.Context) {
	ts := &g.pluginTimers
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.cancel != nil {
		return
	}
	ts.failed = map[string]string{}
	ts.resched = map[string]chan time.Duration{}
	floor := ts.floor
	if floor <= 0 {
		floor = pluginTickFloor
	}
	wctx, cancel := context.WithCancel(ctx)
	ts.cancel = cancel
	for _, p := range g.pluginList() {
		tick := p.Entry.Tick
		if p.Entry.Disabled || tick == nil {
			continue
		}
		if !p.Loaded() {
			continue // the plugins check already says it did not load
		}
		if _, ok := p.EnabledTool(tick.Tool); !ok {
			ts.failed[p.Name()] = "tick names a tool the plugin does not offer"
			g.logger.Warn("plugin timer: the tick tool is not one of the plugin's enabled tools",
				"component", "plugins", "plugin", p.Name(), "tool", tick.Tool)
			continue
		}
		every := time.Duration(tick.EverySeconds) * time.Second
		if ts.every > 0 {
			every = ts.every
		}
		resched := make(chan time.Duration, 1)
		ts.resched[p.Name()] = resched
		p.OnNextTick(func(_ string, seconds float64) {
			offerNextTick(resched, clampNextTick(seconds, floor, every))
		})
		ts.wg.Add(1)
		go func(p *plugins.Plugin, tool string, every time.Duration) {
			defer ts.wg.Done()
			g.runSafe("plugin_timer", nil, func() { g.pluginTimerLoop(wctx, p, tool, every, floor, resched) })
		}(p, tick.Tool, every)
	}
}

// clampNextTick is how long the timer waits when a call's result asks for
// seconds: no sooner than floor, no later than the entry's interval.
func clampNextTick(seconds float64, floor, every time.Duration) time.Duration {
	// Compared in seconds first: a huge number must not overflow.
	if seconds >= every.Seconds() {
		return every
	}
	d := time.Duration(seconds * float64(time.Second))
	if d < floor {
		d = floor
	}
	if d > every {
		d = every
	}
	return d
}

// offerNextTick leaves d for the loop, replacing a request it has not
// taken yet. It never blocks: the caller is inside a plugin call.
func offerNextTick(resched chan time.Duration, d time.Duration) {
	for {
		select {
		case resched <- d:
			return
		default:
		}
		select {
		case <-resched:
		default:
		}
	}
}

// stopPluginTimers stops the loops and waits for a call in flight.
func (g *Gateway) stopPluginTimers(ctx context.Context) {
	ts := &g.pluginTimers
	ts.mu.Lock()
	cancel := ts.cancel
	ts.cancel = nil
	ts.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	done := make(chan struct{})
	go func() { ts.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		g.logger.Warn("plugin timers did not stop in time", "component", "plugins")
	}
}

func (g *Gateway) pluginTimerLoop(ctx context.Context, p *plugins.Plugin, tool string, every, floor time.Duration, resched <-chan time.Duration) {
	timer := time.NewTimer(every)
	defer timer.Stop()
	// asked is what the plugin last asked for; every when it asked for
	// nothing.
	asked := every
	for {
		select {
		case <-ctx.Done():
			return
		case d := <-resched:
			// Counted from now: the call that asked has just returned.
			asked = d
			timer.Reset(d)
		case <-timer.C:
			switch {
			case g.pluginTimerRound(ctx, p, tool):
				// Back to the interval; what this round's own result asked
				// for is waiting in resched and is taken next.
				asked = every
				timer.Reset(every)
			case asked < every:
				timer.Reset(floor)
			default:
				timer.Reset(every)
			}
		}
	}
}

// pluginTimerRound makes one timer call, unless the gateway is draining
// or the plugin is busy. It reports whether the call was made.
func (g *Gateway) pluginTimerRound(ctx context.Context, p *plugins.Plugin, tool string) bool {
	if ctx.Err() != nil || g.draining() || p.Busy() {
		return false
	}
	res, err := p.Call(ctx, tool, nil, plugins.CallContext{
		Origin: plugins.OriginTimer, Principal: principal.System.String()})
	if ctx.Err() != nil {
		return true // stopped mid-call: not the plugin's failure
	}
	why := ""
	switch {
	case err != nil:
		why = err.Error()
	case !res.OK:
		why = res.Error
	}
	ts := &g.pluginTimers
	ts.mu.Lock()
	prev, had := ts.failed[p.Name()]
	if why == "" {
		delete(ts.failed, p.Name())
	} else {
		ts.failed[p.Name()] = why
	}
	ts.mu.Unlock()
	switch {
	case why != "" && why != prev:
		g.logger.Warn("plugin timer: the call failed", "component", "plugins", "plugin", p.Name(), "tool", tool, "error", why)
	case why == "" && had:
		g.logger.Info("plugin timer: working again", "component", "plugins", "plugin", p.Name(), "tool", tool)
	}
	return true
}

// pluginTimerProblems names the plugins whose last timer round failed.
func (g *Gateway) pluginTimerProblems() []string {
	ts := &g.pluginTimers
	ts.mu.Lock()
	defer ts.mu.Unlock()
	var out []string
	for name := range ts.failed {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// pluginTimerFailures says for each of them what went wrong.
func (g *Gateway) pluginTimerFailures() map[string]string {
	ts := &g.pluginTimers
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return maps.Clone(ts.failed)
}
