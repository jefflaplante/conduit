package ratelimit

import (
	"sync"
	"time"
)

// TokenBuckets is a token-bucket limiter per key: each key may spend Burst
// tokens at once and gets Rate tokens back per second. It has no
// goroutine. Memory is bounded: a bucket that has refilled is the same as
// a new one, so full buckets are dropped at least once per refill period,
// and a new key beyond MaxKeys is refused (fail closed) when no full
// bucket can be dropped to make room.
//
// It was written for direct device commands from the rich client (one
// bucket per action, one for all of them) and is meant to be reused per
// device or entity.
type TokenBuckets struct {
	mu        sync.Mutex
	burst     float64
	rate      float64 // tokens per second
	maxKeys   int
	now       func() time.Time
	buckets   map[string]*tokenBucket
	lastPrune time.Time
}

type tokenBucket struct {
	tokens float64
	last   time.Time
}

// NewTokenBuckets returns a limiter that allows burst events at once and
// perSecond events per second after that, for at most maxKeys keys at a
// time. burst < 1 is 1, perSecond <= 0 is 1 and maxKeys < 1 is 1.
func NewTokenBuckets(burst int, perSecond float64, maxKeys int) *TokenBuckets {
	if burst < 1 {
		burst = 1
	}
	if perSecond <= 0 {
		perSecond = 1
	}
	if maxKeys < 1 {
		maxKeys = 1
	}
	return &TokenBuckets{
		burst:   float64(burst),
		rate:    perSecond,
		maxKeys: maxKeys,
		now:     time.Now,
		buckets: map[string]*tokenBucket{},
	}
}

// SetClock replaces the time source (tests).
func (b *TokenBuckets) SetClock(now func() time.Time) {
	b.mu.Lock()
	b.now = now
	b.lastPrune = now()
	b.mu.Unlock()
}

// Allow spends one token of key and reports whether there was one.
func (b *TokenBuckets) Allow(key string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if now.Sub(b.lastPrune) >= b.refillPeriod() {
		b.pruneLocked(now)
	}
	bk, ok := b.buckets[key]
	if !ok {
		if len(b.buckets) >= b.maxKeys {
			b.pruneLocked(now)
			if len(b.buckets) >= b.maxKeys {
				return false
			}
		}
		bk = &tokenBucket{tokens: b.burst, last: now}
		b.buckets[key] = bk
	}
	b.refill(bk, now)
	if bk.tokens < 1 {
		return false
	}
	bk.tokens--
	return true
}

// Refund gives back one token that Allow spent on key, never beyond the
// burst. It is for an event that two limiters must both allow: spend from
// the narrower one first and refund it if the wider one refuses, so a key
// refused by its own limit never drains a shared bucket and a refusal by
// the shared bucket costs the key nothing. A key that is no longer held
// (pruned because it refilled) needs no refund.
func (b *TokenBuckets) Refund(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	bk, ok := b.buckets[key]
	if !ok {
		return
	}
	b.refill(bk, b.now())
	bk.tokens++
	if bk.tokens > b.burst {
		bk.tokens = b.burst
	}
}

// Len is the number of keys held (tests and status).
func (b *TokenBuckets) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.buckets)
}

// refillPeriod is how long an empty bucket takes to fill.
func (b *TokenBuckets) refillPeriod() time.Duration {
	return time.Duration(b.burst / b.rate * float64(time.Second))
}

func (b *TokenBuckets) refill(bk *tokenBucket, now time.Time) {
	if el := now.Sub(bk.last).Seconds(); el > 0 {
		bk.tokens += el * b.rate
		if bk.tokens > b.burst {
			bk.tokens = b.burst
		}
	}
	// A clock that went backwards refills nothing and moves last back, so
	// the bucket is not starved until the clock catches up.
	bk.last = now
}

// pruneLocked drops every bucket that is full by now.
func (b *TokenBuckets) pruneLocked(now time.Time) {
	b.lastPrune = now
	for k, bk := range b.buckets {
		b.refill(bk, now)
		if bk.tokens >= b.burst {
			delete(b.buckets, k)
		}
	}
}
