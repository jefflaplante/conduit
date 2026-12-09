package gateway

import (
	"sort"
	"time"
)

// Spark history (home contract v1.3/v1.4, docs/rich-client.md "Live
// values"). The pusher's entities.History records the numeric state of the
// entities a visible spark is bound to by state (no source.attribute), and
// a snapshot carries it as the entry's "history". Here the pusher tells the
// history which entities are referenced, at most once per
// sparkReferenceEvery:
//
//   - the visible home tiles' sparks, whether or not a client is connected,
//     so a kiosk that reconnects finds the trend kept (once the home
//     screen has been loaded since the start);
//   - the sparks on the active session of each entities client.
//
// This runs every second, so it reads only what the surface store already
// holds in memory (CachedSourceRefs): it never loads a session or the home
// screen from the database and never evicts a session to make room. A
// session not in memory contributes nothing here until the snapshot path
// (which does load) brings it in.
//
// Entities no longer referenced are kept for the history's grace period
// (entities.DefaultHistoryGrace) and then dropped; at most
// entities.DefaultHistoryEntities are tracked. Nothing is persisted: after
// a restart every series starts again from the current reading.

// sparkReferenceEvery is the least time between two reference updates
// when no client needs a snapshot.
const sparkReferenceEvery = time.Second

// referenceSparks updates the history's referenced set when due (or at
// once when a client is about to be checked or sent a snapshot, so a spark
// that just appeared starts with the current reading in that snapshot),
// and records the current reading of the entities it starts tracking.
// Pusher goroutine only.
func (p *entityPusher) referenceSparks(work []entityWork) {
	now := p.now()
	urgent := false
	for _, w := range work {
		urgent = urgent || w.forced || w.check
	}
	if !urgent && !p.refAt.IsZero() && now.Sub(p.refAt) < sparkReferenceEvery {
		return
	}
	p.refAt = now
	if p.g.surface == nil {
		return
	}
	set := map[string]struct{}{}
	for _, id := range p.g.surface.HomeCachedSourceRefs().SparkState {
		set[id] = struct{}{}
	}
	sessions := map[string]struct{}{}
	for _, w := range work {
		c := w.ec.client
		if c.Gone() || !c.EntitiesCapable() {
			continue
		}
		key := c.SessionKey()
		if key == "" {
			continue
		}
		if _, done := sessions[key]; done {
			continue
		}
		sessions[key] = struct{}{}
		for _, id := range p.g.surface.Store().CachedSourceRefs(key).SparkState {
			set[id] = struct{}{}
		}
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if added := p.hist.Reference(ids); len(added) > 0 {
		p.hist.Record(p.reg.Snapshot(added))
	}
}
