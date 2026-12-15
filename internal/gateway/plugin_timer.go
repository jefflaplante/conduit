package gateway

import (
	"context"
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

// pluginTimerSet keeps the timers' goroutines and how each last went.
type pluginTimerSet struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
	failed map[string]string // plugin -> why its last round failed
	// every overrides each entry's interval (tests).
	every time.Duration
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
	wctx, cancel := context.WithCancel(ctx)
	ts.cancel = cancel
	for _, p := range g.plugins {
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
		ts.wg.Add(1)
		go func(p *plugins.Plugin, tool string, every time.Duration) {
			defer ts.wg.Done()
			g.runSafe("plugin_timer", nil, func() { g.pluginTimerLoop(wctx, p, tool, every) })
		}(p, tick.Tool, every)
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

func (g *Gateway) pluginTimerLoop(ctx context.Context, p *plugins.Plugin, tool string, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			g.pluginTimerRound(ctx, p, tool)
		}
	}
}

// pluginTimerRound makes one timer call, unless the gateway is draining
// or the plugin is busy.
func (g *Gateway) pluginTimerRound(ctx context.Context, p *plugins.Plugin, tool string) {
	if ctx.Err() != nil || g.draining() || p.Busy() {
		return
	}
	res, err := p.Call(ctx, tool, nil, plugins.CallContext{
		Origin: plugins.OriginTimer, Principal: principal.System.String()})
	if ctx.Err() != nil {
		return // stopped mid-call: not the plugin's failure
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
