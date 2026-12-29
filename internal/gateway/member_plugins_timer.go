package gateway

import (
	"context"
	"os"
	"time"

	"conduit/internal/config"
	"conduit/internal/plugins"
	"conduit/internal/principal"
)

// Timers of members' own instances. One loop looks every second at who has
// a plugin with a `tick`; the rules are the owner's timer's
// (plugin_timer.go): a round is skipped while the instance is busy or the
// gateway drains, and a result's next_tick_seconds moves the next one. A
// member's instance has rounds only once it has a directory, that is once
// they have used it. Shared plugins have the owner's timer.

type memberPluginTimer struct {
	next    time.Time
	asked   bool // the plugin asked for its next round
	running bool
	failed  bool
}

// watchNextTick lets the instance move its next round.
func (mp *memberPlugins) watchNextTick(p *plugins.Plugin) {
	if p.Entry.Tick == nil {
		return
	}
	k, every := runKey(p.Member(), p.Name()), mp.interval(p.Entry)
	p.OnNextTick(func(_ string, seconds float64) {
		mp.mu.Lock()
		defer mp.mu.Unlock()
		if t := mp.timers[k]; t != nil {
			t.next, t.asked = mp.now().Add(clampNextTick(seconds, mp.floor, every)), true
		}
	})
}

func (mp *memberPlugins) interval(e config.PluginEntry) time.Duration {
	if mp.every > 0 {
		return mp.every
	}
	return time.Duration(e.Tick.EverySeconds) * time.Second
}

// startTimers starts the loop.
func (mp *memberPlugins) startTimers(ctx context.Context) {
	mp.loop.Lock()
	defer mp.loop.Unlock()
	if mp.loop.cancel != nil {
		return
	}
	wctx, cancel := context.WithCancel(ctx)
	mp.loop.cancel = cancel
	mp.loop.wg.Add(1)
	go func() {
		defer mp.loop.wg.Done()
		t := time.NewTicker(mp.tickEvery)
		defer t.Stop()
		for {
			select {
			case <-wctx.Done():
				return
			case <-t.C:
				mp.g.runSafe("member_plugins", nil, func() {
					mp.sweep()
					mp.timerRound(wctx)
				})
			}
		}
	}()
}

func (mp *memberPlugins) stopTimers(ctx context.Context) {
	mp.loop.Lock()
	cancel := mp.loop.cancel
	mp.loop.cancel = nil
	mp.loop.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	done := make(chan struct{})
	go func() { mp.loop.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// timerRound starts the rounds that are due.
func (mp *memberPlugins) timerRound(ctx context.Context) {
	ps := mp.g.pluginList()
	ticking := false
	for _, p := range ps {
		ticking = ticking || p.Entry.MemberMode() == config.PluginMembersOwn && p.Entry.Tick != nil && !p.Entry.Disabled
	}
	if !ticking {
		return
	}
	root := mp.g.members.DataRoot()
	for _, m := range mp.g.members.Active() {
		if len(m.PluginsOn()) == 0 {
			continue
		}
		a, err := mp.allowed(m.ID, ps)
		if err != nil {
			continue
		}
		for _, p := range a.own {
			if p.Entry.Tick == nil {
				continue
			}
			if _, err := os.Lstat(plugins.MemberDirs(root, m.ID, p.Name())[0]); err != nil {
				continue
			}
			k, every := runKey(m.ID, p.Name()), mp.interval(p.Entry)
			now := mp.now()
			mp.mu.Lock()
			t := mp.timers[k]
			if t == nil {
				t = &memberPluginTimer{next: now.Add(every)}
				mp.timers[k] = t
			}
			due := !t.running && !now.Before(t.next) && !mp.g.draining()
			if due {
				t.running = true
			}
			mp.mu.Unlock()
			if !due {
				continue
			}
			id, name, tool := m.ID, p.Name(), p.Entry.Tick.Tool
			mp.loop.wg.Add(1)
			go func() {
				defer mp.loop.wg.Done()
				mp.g.runSafe("member_plugin_timer", nil, func() { mp.timerCall(ctx, t, id, name, tool, every) })
			}()
		}
	}
}

// timerCall makes one round for one member's instance.
func (mp *memberPlugins) timerCall(ctx context.Context, t *memberPluginTimer, id, name, tool string, every time.Duration) {
	why, made := "", false
	defer func() {
		mp.mu.Lock()
		defer mp.mu.Unlock()
		t.running = false
		if !made {
			// Skipped: soon again when the plugin had asked for a round.
			wait := every
			if t.asked {
				wait = mp.floor
			}
			t.next = mp.now().Add(wait)
			return
		}
		if (why != "") != t.failed {
			t.failed = why != ""
			if t.failed {
				mp.g.logger.Warn("member's plugin timer: the call failed", "component", "plugins", "principal", id, "plugin", name, "tool", tool, "error", why)
			}
		}
	}()
	s, err := mp.load(ctx, id)
	if err != nil {
		return
	}
	p := plugins.Find(s.set.Plugins, name)
	if p == nil || p.Member() != id || p.Busy() {
		return
	}
	made = true
	if _, ok := p.EnabledTool(tool); !ok {
		why = "tick names a tool the plugin does not offer"
		mp.mu.Lock()
		t.next = mp.now().Add(every)
		mp.mu.Unlock()
		return
	}
	rctx, release, err := mp.slot(ctx, id, name)
	if err != nil {
		made = false
		return
	}
	defer release()
	mp.mu.Lock()
	t.next, t.asked = mp.now().Add(every), false // unless the result asks for less
	mp.mu.Unlock()
	res, err := p.Call(rctx, tool, nil, plugins.CallContext{Origin: plugins.OriginTimer, Principal: principal.System.String()})
	switch {
	case rctx.Err() != nil:
	case err != nil:
		why = plugins.LogReason(err)
	case !res.OK:
		why = "the plugin reported a failure" // its words may quote the member's records
	}
}
