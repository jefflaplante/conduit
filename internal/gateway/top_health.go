package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"conduit/internal/top"
)

// What went on with the services and plugins that `conduit top` lists, and
// the fixes it offers for them (docs/top.md, "Services" and "Plugins").
// top_services.go and top_plugins.go say what each has.

const (
	// topHealthEvery is how often the states are noted while nobody looks.
	topHealthEvery = time.Minute
	// topHealthKept is how many states before the present one are kept.
	topHealthKept = 8
	// topFixWait is how long an answer waits for a fix to end. One that
	// takes longer goes on; the row says how it went.
	topFixWait = 6 * time.Second
	// topFixTimeout ends a fix that does not name its own limit.
	topFixTimeout = 2 * time.Minute
)

// topFix is a fix with how it is done. run returns what came of it, for a
// person to read.
type topFix struct {
	top.Fix
	limit time.Duration
	run   func(ctx context.Context) (string, error)
}

// topPart is a service or a plugin with its fixes.
type topPart[T any] struct {
	v     T
	fixes []topFix
}

func offered(fs []topFix) []top.Fix {
	var out []top.Fix
	for _, f := range fs {
		out = append(out, f.Fix)
	}
	return out
}

// healthTrack is the past of one service or plugin.
type healthTrack struct {
	now     top.Change
	changes []top.Change
	last    *top.FixResult
}

func healthKey(kind, name string) string { return kind + " " + name }

// noteHealth keeps the state and fills in h what was before.
func (g *Gateway) noteHealth(kind, name, state, detail string, h *top.Health) {
	s := &g.topSvc
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.trackLocked(healthKey(kind, name))
	switch {
	case t.now.State == "":
		t.now = top.Change{At: time.Now(), State: state, Detail: detail}
	case t.now.State != state:
		t.changes = append([]top.Change{t.now}, t.changes...)
		t.changes = t.changes[:min(len(t.changes), topHealthKept)]
		t.now = top.Change{At: time.Now(), State: state, Detail: detail}
	}
	at := t.now.At
	h.Since, h.Changes = &at, append([]top.Change(nil), t.changes...)
	if t.last != nil {
		l := *t.last
		h.Last = &l
	}
}

func (s *topService) trackLocked(key string) *healthTrack {
	if s.health == nil {
		s.health = map[string]*healthTrack{}
	}
	t := s.health[key]
	if t == nil {
		t = &healthTrack{}
		s.health[key] = t
	}
	return t
}

// watchTopHealth notes the states once a minute, so that "since when" is
// true whether or not anybody was looking.
func (g *Gateway) watchTopHealth(ctx context.Context) {
	t := time.NewTicker(topHealthEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			g.topServices()
			g.topPlugins()
		}
	}
}

var (
	errTopFixUnknown = errors.New("that is not offered any more: its state has changed")
	errTopFixBusy    = errors.New("something is being done about it already")
)

// TopFix does one of the fixes a snapshot offered. by says who asked. The
// answer comes when it has ended, or after topFixWait while it goes on.
func (g *Gateway) TopFix(req top.FixRequest, by string) (top.FixResult, error) {
	if g.draining() {
		return top.FixResult{}, errors.New("the gateway is shutting down")
	}
	var fixes []topFix
	switch req.Kind {
	case top.KindService:
		for _, p := range g.readTopServices() {
			if p.v.Name == req.Name {
				fixes = p.fixes
			}
		}
	case top.KindPlugin:
		for _, p := range g.readTopPlugins() {
			if p.v.Name == req.Name {
				fixes = p.fixes
			}
		}
	}
	var fix *topFix
	for i := range fixes {
		if fixes[i].ID == req.Fix {
			fix = &fixes[i]
		}
	}
	if fix == nil {
		return top.FixResult{}, errTopFixUnknown
	}
	s, key := &g.topSvc, healthKey(req.Kind, req.Name)
	s.mu.Lock()
	t := s.trackLocked(key)
	if t.last != nil && t.last.State == top.FixRunning {
		s.mu.Unlock()
		return top.FixResult{}, errTopFixBusy
	}
	res := top.FixResult{Label: fix.Label, State: top.FixRunning, At: time.Now()}
	t.last = &res
	s.mu.Unlock()

	done := make(chan top.FixResult, 1)
	go func() {
		text, err := runTopFix(g.lifecycleCtx(), fix)
		end := top.FixResult{Label: fix.Label, State: top.FixDone, Text: text, At: time.Now()}
		if err != nil {
			end.State, end.Text = top.FixFailed, err.Error()
		}
		g.logger.Info("fix from conduit top", "component", "top", "kind", req.Kind, "name", req.Name, "fix", req.Fix,
			"by", by, "outcome", end.State, "result", end.Text)
		s.mu.Lock()
		t.last = &end
		s.servicesAt = time.Unix(0, 0) // read again at the next look
		s.mu.Unlock()
		done <- end
	}()
	wait := time.NewTimer(topFixWait)
	defer wait.Stop()
	select {
	case end := <-done:
		return end, nil
	case <-wait.C:
		return res, nil
	}
}

func runTopFix(ctx context.Context, f *topFix) (text string, err error) {
	limit := f.limit
	if limit == 0 {
		limit = topFixTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			text, err = "", fmt.Errorf("it ended with a fault of the gateway's: %v", r)
		}
	}()
	text, err = f.run(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("no result within %s", limit)
	}
	return text, err
}

func (g *Gateway) answerTopFix(req top.FixRequest, by string) (int, any) {
	res, err := g.TopFix(req, by)
	switch {
	case errors.Is(err, errTopFixUnknown):
		return http.StatusConflict, topRefusal{err.Error(), "not_offered"}
	case errors.Is(err, errTopFixBusy):
		return http.StatusConflict, topRefusal{err.Error(), "busy"}
	case err != nil:
		return http.StatusBadRequest, topRefusal{err.Error(), "refused"}
	}
	return http.StatusOK, res
}
