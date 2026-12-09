package entities

import (
	"sync"
	"time"
)

// maxBuckets bounds the per-entity bucket map. Requests only reach the
// limiter for entities the registry knows, so this is a second line of
// defence; when it is hit, buckets that have refilled completely are
// dropped first (forgetting them changes nothing), then arbitrary ones (the
// global bucket still applies).
const maxBuckets = 1024

type bucket struct {
	tokens float64
	last   time.Time
}

// refill brings b up to date at now and reports its token count.
func (b *bucket) refill(now time.Time, burst, perMinute int) float64 {
	if b.last.IsZero() {
		b.tokens, b.last = float64(burst), now
		return b.tokens
	}
	if dt := now.Sub(b.last); dt > 0 {
		b.tokens += dt.Seconds() * float64(perMinute) / 60
		if b.tokens > float64(burst) {
			b.tokens = float64(burst)
		}
		b.last = now
	}
	return b.tokens
}

// limiter is a token-bucket limiter with one bucket per key and an
// optional global bucket (used when GlobalBurst > 0). A request takes one
// token from both or from neither.
type limiter struct {
	mu        sync.Mutex
	global    bucket
	perEntity map[string]*bucket
}

func newLimiter() *limiter {
	return &limiter{perEntity: map[string]*bucket{}}
}

func (l *limiter) allow(id string, rc RateConfig, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	b := l.perEntity[id]
	if b == nil {
		l.makeRoom(rc, now)
		b = &bucket{}
		l.perEntity[id] = b
	}
	global := rc.GlobalBurst > 0
	if b.refill(now, rc.PerEntityBurst, rc.PerEntityPerMinute) < 1 ||
		global && l.global.refill(now, rc.GlobalBurst, rc.GlobalPerMinute) < 1 {
		return false
	}
	b.tokens--
	if global {
		l.global.tokens--
	}
	return true
}

func (l *limiter) makeRoom(rc RateConfig, now time.Time) {
	if len(l.perEntity) < maxBuckets {
		return
	}
	for id, b := range l.perEntity {
		if b.refill(now, rc.PerEntityBurst, rc.PerEntityPerMinute) >= float64(rc.PerEntityBurst) {
			delete(l.perEntity, id)
		}
	}
	for id := range l.perEntity {
		if len(l.perEntity) < maxBuckets {
			break
		}
		delete(l.perEntity, id)
	}
}
