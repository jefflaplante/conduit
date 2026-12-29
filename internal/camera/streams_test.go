package camera

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type fakeRelay struct {
	once sync.Once
	done chan struct{}
}

func (f *fakeRelay) ServeHTTP(w http.ResponseWriter, _ *http.Request) {}
func (f *fakeRelay) Wait() error                                      { <-f.done; return nil }
func (f *fakeRelay) Close()                                           { f.once.Do(func() { close(f.done) }) }

// At the cap, a relay its viewer left makes room for a new one, and one
// that is watched does not.
func TestLeftRelayMakesRoomAtTheCap(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	var mu sync.Mutex
	relays := map[streamKey]*fakeRelay{}
	s := newStreams(ctx, 2, time.Hour, slog.New(slog.DiscardHandler), func(_ context.Context, key streamKey) (relay, error) {
		rl := &fakeRelay{done: make(chan struct{})}
		mu.Lock()
		relays[key] = rl
		mu.Unlock()
		return rl, nil
	})
	defer s.closeAll()
	defer cancel()
	s.left = 50 * time.Millisecond
	ask := func(ctx context.Context, key streamKey) error {
		return s.serve(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx), key)
	}
	a, a2, b, c := streamKey{"a", "medium"}, streamKey{"a", "high"}, streamKey{"b", "medium"}, streamKey{"c", "medium"}
	for _, key := range []streamKey{a, a2} {
		if err := ask(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	if err := ask(ctx, b); !errors.Is(err, ErrBusy) {
		t.Fatalf("over the cap with both just asked for = %v, want ErrBusy", err)
	}
	time.Sleep(60 * time.Millisecond)
	if err := ask(ctx, a2); err != nil { // still watched
		t.Fatal(err)
	}
	if err := ask(ctx, b); err != nil {
		t.Fatalf("with a relay nobody watches = %v", err)
	}
	mu.Lock()
	gone, kept := relays[a], relays[a2]
	mu.Unlock()
	select {
	case <-gone.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the relay that was left still runs")
	}
	select {
	case <-kept.done:
		t.Fatal("the watched relay was closed")
	default:
	}
	// A member leaves one free: room for them means room below their cap.
	member := WithReserve(ctx, 1)
	if err := ask(member, c); !errors.Is(err, ErrBusy) {
		t.Fatalf("member with both relays watched = %v, want ErrBusy", err)
	}
	time.Sleep(60 * time.Millisecond)
	if err := ask(member, c); err != nil {
		t.Fatalf("member with both relays left = %v", err)
	}
	if n := s.count(); n != 1 {
		t.Fatalf("running = %d, want the member's alone", n)
	}
}
