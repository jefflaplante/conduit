package gateway

import (
	"context"
	"strconv"
	"sync/atomic"
)

// Turn ids (thread sync Phase 3): every turn the runner admits gets an id,
// unique in the process. A stop is recorded against the turn it stopped,
// not the session (a stop that lands as one turn ends and the next starts
// names the right one), and a stopped turn's pending approvals are revoked
// by id (approval.Manager.RevokeTurn).

var turnIDSeq atomic.Uint64

func newTurnID() string { return "t" + strconv.FormatUint(turnIDSeq.Add(1), 10) }

type turnIDKey struct{}

func withTurnID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, turnIDKey{}, id)
}

// turnIDFrom returns the running turn's id ("" outside a turn).
func turnIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(turnIDKey{}).(string)
	return id
}

// stopperOf returns who stopped turn id ("" when unknown). The record is
// dropped when the turn ends.
func (r *TurnRunner) stopperOf(id string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stoppers[id]
}
