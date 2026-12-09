package entities

import (
	"sync"
	"time"
)

// Wrong alarm codes: after codeFailLimit wrong codes for one entity within
// codeFailWindow, disarm of that entity is refused for codeLockout.
const (
	codeFailLimit  = 5
	codeFailWindow = 10 * time.Minute
	codeLockout    = 5 * time.Minute
	maxCodeGuards  = 1024
)

// codeGuard counts wrong codes per entity. Entries exist only for entities
// that saw a wrong code; the map is bounded and stale entries are dropped.
type codeGuard struct {
	mu    sync.Mutex
	fails map[string][]time.Time
	until map[string]time.Time
}

func (g *codeGuard) locked(id string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	u, ok := g.until[id]
	if ok && !now.Before(u) {
		delete(g.until, id)
		return false
	}
	return ok
}

// fail records a wrong code and starts a lockout at the limit.
func (g *codeGuard) fail(id string, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.fails == nil {
		g.fails, g.until = map[string][]time.Time{}, map[string]time.Time{}
	}
	if _, ok := g.fails[id]; !ok && len(g.fails) >= maxCodeGuards {
		g.prune(now)
	}
	recent := g.fails[id][:0]
	for _, t := range g.fails[id] {
		if now.Sub(t) < codeFailWindow {
			recent = append(recent, t)
		}
	}
	recent = append(recent, now)
	if len(recent) >= codeFailLimit {
		g.until[id] = now.Add(codeLockout)
		recent = recent[:0]
	}
	g.fails[id] = recent
}

// reset clears the count after a successful disarm.
func (g *codeGuard) reset(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.fails, id)
}

// prune drops entries with no failure inside the window. Caller holds mu.
func (g *codeGuard) prune(now time.Time) {
	for id, ts := range g.fails {
		if len(ts) == 0 || now.Sub(ts[len(ts)-1]) >= codeFailWindow {
			delete(g.fails, id)
		}
	}
	for id, u := range g.until {
		if !now.Before(u) {
			delete(g.until, id)
		}
	}
}
