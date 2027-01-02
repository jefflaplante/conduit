package gateway

import (
	"context"
	"sort"
	"sync"
	"time"

	"conduit/internal/config"
	"conduit/internal/plugins"
)

// Replaced plugin programs (docs/plugins.md, "Reloading plugins"). A
// plugin's program runs afresh for every call and every draw, but what the
// gateway knows of it, its manifest, is from when it was loaded. An
// upgraded program then draws tiles that call tools the gateway has not
// heard of. So the gateway looks at every program's file now and then,
// reads the manifest of one that was replaced and swaps the plugin in like
// a reload does (swapPlugins).
//
// This lets nothing in that was not in: the config is not read, and the
// program at an approved path is the one that runs anyway.
//
// A manifest that does not load changes nothing, so a broken upgrade, or a
// file looked at while it is being written, leaves the plugin's tools
// registered.

const (
	// pluginWatchEvery is how often the files are looked at: one stat each.
	pluginWatchEvery = 2 * time.Second
	// pluginWatchRetry is how long until a manifest that did not load is
	// read again when the file stays the same.
	pluginWatchRetry = time.Minute
)

// pluginWatchState is the watch and what it could not load.
type pluginWatchState struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
	failed map[string]pluginWatchFailure
	// every overrides pluginWatchEvery (tests).
	every time.Duration
}

type pluginWatchFailure struct {
	program plugins.Program
	retryAt time.Time
}

func (g *Gateway) startPluginWatch(ctx context.Context) {
	w := &g.pluginWatch
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cancel != nil {
		return
	}
	every := w.every
	if every <= 0 {
		every = pluginWatchEvery
	}
	wctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	w.cancel, w.done = cancel, done
	go func() {
		defer close(done)
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-wctx.Done():
				return
			case <-t.C:
				g.runSafe("plugin_watch", nil, func() { g.renewReplacedPlugins(wctx, time.Now()) })
			}
		}
	}()
}

// stopPluginWatch stops the watch and waits for a swap in progress.
func (g *Gateway) stopPluginWatch(ctx context.Context) {
	w := &g.pluginWatch
	w.mu.Lock()
	cancel, done := w.cancel, w.done
	w.cancel = nil
	w.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	select {
	case <-done:
	case <-ctx.Done():
		g.logger.Warn("plugin watch did not stop in time", "component", "plugins")
	}
}

// renewReplacedPlugins takes up the programs replaced since their
// manifests were read.
func (g *Gateway) renewReplacedPlugins(ctx context.Context, now time.Time) {
	if len(g.replacedPlugins(now)) == 0 || g.draining() || !g.pluginReload.mu.TryLock() {
		return
	}
	g.pluginReload.own.Store(true)
	defer func() {
		g.pluginReload.own.Store(false)
		g.pluginReload.mu.Unlock()
	}()

	// Again, now that no reload can change the set.
	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		renewed = map[string]*plugins.Plugin{}
	)
	for _, p := range g.replacedPlugins(now) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := p.Renew(ctx)
			if ctx.Err() != nil {
				return
			}
			g.notePluginRenewed(p.Name(), n.Program(), err, now)
			if err == nil {
				mu.Lock()
				renewed[p.Name()] = n
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(renewed) == 0 || ctx.Err() != nil {
		return
	}
	cur := g.currentConfig()
	if cur == nil {
		cur = &config.Config{}
	}
	g.swapPlugins(cur, cur, plugins.WithRenewed(g.pluginList(), renewed, g.logger))
}

// replacedPlugins are the enabled plugins whose program is another file
// than the one their manifest came from, without those that did not load a
// moment ago. A file that is missing may be on its way: it is waited for.
func (g *Gateway) replacedPlugins(now time.Time) []*plugins.Plugin {
	w := &g.pluginWatch
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []*plugins.Plugin
	for _, p := range g.pluginList() {
		if p.Entry.Disabled {
			continue
		}
		at := p.ProgramNow()
		if at.Same(p.Program()) {
			// Loaded from it since, or the old file was put back.
			delete(w.failed, p.Name())
			continue
		}
		if f, ok := w.failed[p.Name()]; ok && f.program.Same(at) && now.Before(f.retryAt) {
			continue
		}
		if at.Exists() {
			out = append(out, p)
		}
	}
	return out
}

// notePluginRenewed records how reading a replaced program's manifest
// went. One file is warned about once.
func (g *Gateway) notePluginRenewed(name string, program plugins.Program, err error, now time.Time) {
	w := &g.pluginWatch
	w.mu.Lock()
	defer w.mu.Unlock()
	if err == nil {
		delete(w.failed, name)
		return
	}
	if f, ok := w.failed[name]; !ok || !f.program.Same(program) {
		g.logger.Warn("plugin program was replaced and its manifest does not load; its tools stay as they were",
			"component", "plugins", "plugin", name, "error", err)
	}
	if w.failed == nil {
		w.failed = map[string]pluginWatchFailure{}
	}
	w.failed[name] = pluginWatchFailure{program: program, retryAt: now.Add(pluginWatchRetry)}
}

// pluginWatchProblems names the configured plugins whose replaced program
// does not load.
func (g *Gateway) pluginWatchProblems() []string {
	w := &g.pluginWatch
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, p := range g.pluginList() {
		if _, ok := w.failed[p.Name()]; ok && !p.Entry.Disabled {
			out = append(out, p.Name())
		}
	}
	sort.Strings(out)
	return out
}
