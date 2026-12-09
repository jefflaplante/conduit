package entities

import (
	"math"
	"sort"
	"strconv"
	"sync"
	"time"
)

// History keeps the recent numeric readings of the entities that a visible
// spark is bound to by state (home contract v1.3/v1.4), so a client that
// opens a scene sees a trend at once instead of a single point. It is
// in memory only and starts empty after a restart.
//
// Bounds, so no scene can make it grow without limit:
//   - at most MaxPoints readings per entity (the oldest is dropped);
//   - at most MaxEntities entities. Reference tracks the ids it is given;
//     beyond the cap it evicts the entities referenced least recently
//     that are not in the same call, and when every tracked entity is in
//     that call, the remaining new ids are not tracked (they still get
//     live values, just no history);
//   - an entity not referenced for Grace is dropped, so a tab switch or a
//     short reconnect keeps its series and a scene that is gone frees it.
//
// A reading is recorded only when it is numeric (the state parses as a
// finite number), the entity is available, it differs from the last
// recorded reading, and it is not older than that reading (by UpdatedAt):
// Record may see a snapshot read before a later change and that change in
// either order, and must not put the older value last.
//
// Safe for concurrent use: Record runs on the registry's dispatcher
// goroutine, Reference and Points on the gateway's pusher.
type History struct {
	maxPoints, maxEntities int
	grace                  time.Duration
	now                    func() time.Time

	mu     sync.Mutex
	series map[string]*series
}

type series struct {
	points []float64 // oldest first, at most maxPoints
	at     time.Time // UpdatedAt of the last recorded reading
	refAt  time.Time // when Reference last named the entity
}

// HistoryOptions configures a History; zero values take the defaults.
type HistoryOptions struct {
	MaxPoints   int           // default DefaultHistoryPoints
	MaxEntities int           // default DefaultHistoryEntities
	Grace       time.Duration // default DefaultHistoryGrace
	Now         func() time.Time
}

// Defaults for HistoryOptions.
const (
	DefaultHistoryPoints   = 120
	DefaultHistoryEntities = 256
	DefaultHistoryGrace    = 15 * time.Minute
)

// NewHistory returns an empty History.
func NewHistory(o HistoryOptions) *History {
	h := &History{maxPoints: o.MaxPoints, maxEntities: o.MaxEntities, grace: o.Grace, now: o.Now, series: map[string]*series{}}
	if h.maxPoints <= 0 {
		h.maxPoints = DefaultHistoryPoints
	}
	if h.maxEntities <= 0 {
		h.maxEntities = DefaultHistoryEntities
	}
	if h.grace <= 0 {
		h.grace = DefaultHistoryGrace
	}
	if h.now == nil {
		h.now = time.Now
	}
	return h
}

// Reference marks ids as referenced by a visible spark now (the full set,
// once per call: an id left out is only kept for the grace period), drops
// the series not referenced within the grace period, and starts tracking
// new ids within the cap. It returns the ids it started tracking, sorted;
// the caller records their current reading with Record.
func (h *History) Reference(ids []string) (added []string) {
	now := h.now()
	want := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		want[id] = struct{}{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, s := range h.series {
		if _, ok := want[id]; ok {
			s.refAt = now
		} else if now.Sub(s.refAt) > h.grace {
			delete(h.series, id)
		}
	}
	var fresh []string
	for id := range want {
		if _, ok := h.series[id]; !ok && ValidID(id) {
			fresh = append(fresh, id)
		}
	}
	sort.Strings(fresh) // which new ids get a slot must not depend on map order
	for _, id := range fresh {
		if len(h.series) >= h.maxEntities && !h.evictLocked(want) {
			break
		}
		h.series[id] = &series{refAt: now}
		added = append(added, id)
	}
	return added
}

// evictLocked drops the least recently referenced series that is not in
// keep and reports whether there was one. Caller holds mu.
func (h *History) evictLocked(keep map[string]struct{}) bool {
	victim := ""
	var oldest time.Time
	for id, s := range h.series {
		if _, kept := keep[id]; kept {
			continue
		}
		if victim == "" || s.refAt.Before(oldest) || s.refAt.Equal(oldest) && id < victim {
			victim, oldest = id, s.refAt
		}
	}
	if victim == "" {
		return false
	}
	delete(h.series, victim)
	return true
}

// Record appends the readings of the tracked entities among list (see
// the type comment for when a reading is recorded). Entities not tracked
// are ignored, so it is cheap to call with every change.
func (h *History) Record(list []Entity) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.series) == 0 {
		return
	}
	for _, e := range list {
		s := h.series[e.ID]
		if s == nil || !e.Available {
			continue
		}
		v, ok := numericState(e.State)
		if !ok {
			continue
		}
		if n := len(s.points); n > 0 && (s.points[n-1] == v || e.UpdatedAt.Before(s.at)) {
			continue
		}
		if len(s.points) == h.maxPoints {
			copy(s.points, s.points[1:])
			s.points = s.points[:len(s.points)-1]
		}
		s.points = append(s.points, v)
		s.at = e.UpdatedAt
	}
}

// OnChange is a registry subscriber that records every change.
func (h *History) OnChange(ch Change) { h.Record(ch.Entities) }

// Points returns a copy of id's readings, oldest first; nil when none.
func (h *History) Points(id string) []float64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.series[id]
	if s == nil || len(s.points) == 0 {
		return nil
	}
	return append([]float64(nil), s.points...)
}

// Tracked is the number of entities tracked.
func (h *History) Tracked() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.series)
}

// numericState parses a state as a finite number.
func numericState(s string) (float64, bool) {
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}
