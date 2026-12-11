package gateway

import (
	"context"
	"sync"
	"testing"
)

// InFlight: a turn registered but neither queued nor running (admitted,
// waiting for its lock) still counts, as do queued and running turns.
func TestTurnRunner_InFlight(t *testing.T) {
	var mu sync.RWMutex
	running := map[string]context.CancelFunc{}
	r := &TurnRunner{
		queued:   map[string][]*queuedTurn{},
		inflight: map[*turnState]struct{}{},
		active:   activeTurnRegistry{mu: &mu, get: func() map[string]context.CancelFunc { return running }},
	}
	if r.InFlight("tui_a") {
		t.Fatal("idle session in flight")
	}
	ts := &turnState{snap: TurnSnapshot{SessionKey: "tui_a"}}
	r.inflight[ts] = struct{}{}
	if !r.InFlight("tui_a") || r.InFlight("tui_b") {
		t.Fatal("registered turn not seen")
	}
	delete(r.inflight, ts)
	r.queued["tui_a"] = []*queuedTurn{{}}
	if !r.InFlight("tui_a") {
		t.Fatal("queued turn not seen")
	}
	delete(r.queued, "tui_a")
	running["tui_a"] = func() {}
	if !r.InFlight("tui_a") {
		t.Fatal("running turn not seen")
	}
}
