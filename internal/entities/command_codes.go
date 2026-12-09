package entities

import (
	"sync"
	"time"
)

// Wrong alarm codes: after codeFailLimit wrong codes for one entity within
// codeFailWindow, every command with a code to that entity is refused for
// codeLockout.
const (
	codeFailLimit  = 5
	codeFailWindow = 10 * time.Minute
	codeLockout    = 5 * time.Minute
	maxCodeGuards  = 1024
)

// Why codeGuard.begin refused.
const (
	codeLocked = "lockout" // too many wrong codes
	codeBusy   = "busy"    // another command with a code to this entity is running
)

// codeGuard counts wrong codes per entity and lets at most one command
// with a code per entity run at a time. Each coded execution reserves one
// attempt in the count before it runs (begin) and gives it back unless the
// code was wrong (end), so the limit holds however slow the device is and
// however many connections try at once. Entries exist only for entities
// that saw a coded command; the maps are bounded and stale entries are
// dropped.
type codeGuard struct {
	mu    sync.Mutex
	fails map[string][]time.Time
	until map[string]time.Time
	busy  map[string]bool
}

func (g *codeGuard) init() {
	if g.fails == nil {
		g.fails, g.until, g.busy = map[string][]time.Time{}, map[string]time.Time{}, map[string]bool{}
	}
}

// locked reports whether id is locked out at now.
func (g *codeGuard) locked(id string, now time.Time) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.lockedLocked(id, now)
}

func (g *codeGuard) lockedLocked(id string, now time.Time) bool {
	u, ok := g.until[id]
	if ok && !now.Before(u) {
		delete(g.until, id)
		return false
	}
	return ok
}

// running reports whether a coded command to id is in flight.
func (g *codeGuard) running(id string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.busy[id]
}

// begin starts a coded execution: refused with codeLocked or codeBusy, or
// marked in flight with one attempt reserved at the returned time. Every
// successful begin must be followed by end.
func (g *codeGuard) begin(id string, now time.Time) (time.Time, string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.init()
	if g.lockedLocked(id, now) {
		return time.Time{}, codeLocked
	}
	if g.busy[id] {
		return time.Time{}, codeBusy
	}
	if _, ok := g.fails[id]; !ok && len(g.fails) >= maxCodeGuards {
		g.prune(now)
	}
	g.busy[id] = true
	g.fails[id] = append(g.recent(id, now), now)
	return now, ""
}

// end finishes the execution begun at at. A wrong code keeps the reserved
// attempt and starts a lockout at the limit; anything else (success, a
// device that did not answer) gives it back.
func (g *codeGuard) end(id string, at time.Time, wrong bool, now time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.busy, id)
	ts := g.fails[id]
	if !wrong {
		for i := len(ts) - 1; i >= 0; i-- {
			if ts[i].Equal(at) {
				ts = append(ts[:i], ts[i+1:]...)
				break
			}
		}
		if len(ts) == 0 {
			delete(g.fails, id)
		} else {
			g.fails[id] = ts
		}
		return
	}
	recent := g.recent(id, now)
	if len(recent) >= codeFailLimit {
		g.until[id] = now.Add(codeLockout)
		recent = recent[:0]
	}
	g.fails[id] = recent
}

// recent is id's attempts inside the window at now. Caller holds mu.
func (g *codeGuard) recent(id string, now time.Time) []time.Time {
	recent := g.fails[id][:0]
	for _, t := range g.fails[id] {
		if now.Sub(t) < codeFailWindow {
			recent = append(recent, t)
		}
	}
	return recent
}

// reset clears the count after a successful disarm (only a disarm proves
// the code: a panel may accept any code on arm).
func (g *codeGuard) reset(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.fails, id)
}

// prune drops entries with no attempt inside the window and nothing in
// flight. Caller holds mu.
func (g *codeGuard) prune(now time.Time) {
	for id, ts := range g.fails {
		if !g.busy[id] && (len(ts) == 0 || now.Sub(ts[len(ts)-1]) >= codeFailWindow) {
			delete(g.fails, id)
		}
	}
	for id, u := range g.until {
		if !now.Before(u) {
			delete(g.until, id)
		}
	}
}
