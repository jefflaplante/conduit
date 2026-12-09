package ratelimit

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newClockedBuckets(burst int, rate float64, maxKeys int) (*TokenBuckets, *fakeClock) {
	clk := &fakeClock{t: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
	b := NewTokenBuckets(burst, rate, maxKeys)
	b.SetClock(clk.now)
	return b, clk
}

func allowed(b *TokenBuckets, key string, n int) int {
	got := 0
	for i := 0; i < n; i++ {
		if b.Allow(key) {
			got++
		}
	}
	return got
}

func TestTokenBucketsBurstAndRefill(t *testing.T) {
	b, clk := newClockedBuckets(5, 1, 100)
	if got := allowed(b, "lamp", 10); got != 5 {
		t.Fatalf("burst: %d allowed, want 5", got)
	}
	// Another key has its own bucket.
	if got := allowed(b, "fan", 10); got != 5 {
		t.Fatalf("second key: %d allowed, want 5", got)
	}
	clk.advance(500 * time.Millisecond)
	if b.Allow("lamp") {
		t.Fatal("allowed after half a token")
	}
	clk.advance(500 * time.Millisecond)
	if !b.Allow("lamp") {
		t.Fatal("refused after one second")
	}
	if b.Allow("lamp") {
		t.Fatal("allowed a second event in the same second")
	}
	// Sustained: one per second.
	for i := 0; i < 5; i++ {
		clk.advance(time.Second)
		if !b.Allow("lamp") || b.Allow("lamp") {
			t.Fatalf("second %d: want exactly one event", i)
		}
	}
	// A long pause refills to the burst, never beyond.
	clk.advance(time.Hour)
	if got := allowed(b, "lamp", 10); got != 5 {
		t.Fatalf("after an hour: %d allowed, want 5", got)
	}
}

func TestTokenBucketsFractionalRate(t *testing.T) {
	b, clk := newClockedBuckets(20, 5, 1)
	if got := allowed(b, "", 30); got != 20 {
		t.Fatalf("burst: %d, want 20", got)
	}
	clk.advance(time.Second)
	if got := allowed(b, "", 30); got != 5 {
		t.Fatalf("after one second: %d, want 5", got)
	}
}

func TestTokenBucketsPrunesIdleKeys(t *testing.T) {
	b, clk := newClockedBuckets(5, 1, 3)
	for _, k := range []string{"a", "b", "c"} {
		if !b.Allow(k) {
			t.Fatalf("%s refused", k)
		}
	}
	// Full: a new key is refused while the others are not refilled.
	if b.Allow("d") {
		t.Fatal("a fourth key was admitted while three buckets are in use")
	}
	if b.Len() != 3 {
		t.Fatalf("len = %d, want 3", b.Len())
	}
	// One second later each has refilled its one token: they are full and
	// dropped to make room.
	clk.advance(time.Second)
	if !b.Allow("d") {
		t.Fatal("d refused after the others refilled")
	}
	if b.Len() != 1 {
		t.Fatalf("len after pruning = %d, want 1", b.Len())
	}
	// The periodic prune drops idle keys even below the cap.
	if !b.Allow("e") {
		t.Fatal("e refused")
	}
	clk.advance(5 * time.Second)
	if !b.Allow("f") {
		t.Fatal("f refused")
	}
	if b.Len() != 1 {
		t.Fatalf("len after the refill period = %d, want 1 (only f)", b.Len())
	}
	// A pruned key comes back with a full burst, as if it were new.
	if got := allowed(b, "d", 10); got != 5 {
		t.Fatalf("d after pruning: %d, want 5", got)
	}
}

func TestTokenBucketsClockBackwards(t *testing.T) {
	b, clk := newClockedBuckets(1, 1, 10)
	if !b.Allow("k") {
		t.Fatal("first refused")
	}
	clk.advance(-time.Minute)
	if b.Allow("k") {
		t.Fatal("a clock step back refilled the bucket")
	}
	clk.advance(time.Second)
	if !b.Allow("k") {
		t.Fatal("refused one second after the step back")
	}
}

func TestTokenBucketsDefaultsAndConcurrency(t *testing.T) {
	b := NewTokenBuckets(0, 0, 0) // burst 1, 1/s, 1 key
	if !b.Allow("x") || b.Allow("x") {
		t.Fatal("defaults: want exactly one event")
	}
	c := NewTokenBuckets(50, 1, 1000)
	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			n := 0
			for i := 0; i < 100; i++ {
				if c.Allow("shared") {
					n++
				}
				c.Allow(fmt.Sprintf("own-%d", g))
			}
			mu.Lock()
			total += n
			mu.Unlock()
		}(g)
	}
	wg.Wait()
	// The real clock may add a token or two while the goroutines run.
	if total < 50 || total > 53 {
		t.Fatalf("shared key allowed %d, want about 50", total)
	}
}

func TestTokenBucketsRefund(t *testing.T) {
	b, clk := newClockedBuckets(2, 1, 10)
	if got := allowed(b, "k", 5); got != 2 {
		t.Fatalf("burst: %d", got)
	}
	b.Refund("k")
	if !b.Allow("k") || b.Allow("k") {
		t.Fatal("a refund gives back exactly one token")
	}
	// Never beyond the burst.
	clk.advance(time.Hour)
	b.Refund("k")
	b.Refund("k")
	if got := allowed(b, "k", 5); got != 2 {
		t.Fatalf("after refunds on a full bucket: %d, want 2", got)
	}
	// Refunding an unknown key creates nothing.
	b.Refund("nobody")
	if b.Len() != 1 {
		t.Fatalf("len = %d, want 1", b.Len())
	}
}
