package gateway

import (
	"errors"
	"sort"
	"time"

	"conduit/internal/activity"
	"conduit/internal/principal"
)

// What `conduit top` asks of the turn runner (docs/top.md): the turns in
// flight with their live figures, the ones that ended a short while ago,
// and a stop that names the turn it means.

// finishedTurnsMax is how many ended turns are remembered.
const finishedTurnsMax = 50

// liveTurnView is a turn in flight.
type liveTurnView struct {
	TurnSnapshot
	ID string
	// RanAt is when it left the queue, zero while queued.
	RanAt     time.Time
	Principal principal.Principal
	Stats     activity.TurnStats
	Steps     []activity.Step
}

// finishedTurn is a turn that ran and ended.
type finishedTurn struct {
	liveTurnView
	EndedAt time.Time
	Failed  bool
}

// noteTurnPrincipal records who the turn acts for once that is known.
func (r *TurnRunner) noteTurnPrincipal(ts *turnState, p principal.Principal) {
	r.mu.Lock()
	ts.principal = p
	r.mu.Unlock()
}

// recordFinishedLocked closes the turn's live record and keeps the turn
// among the finished ones. Caller holds r.mu.
func (r *TurnRunner) recordFinishedLocked(ts *turnState, outcome TurnOutcome, res *TurnResult) {
	f := finishedTurn{
		liveTurnView: liveTurnView{TurnSnapshot: ts.snap, ID: ts.id, RanAt: ts.ranAt, Principal: ts.principal, Stats: ts.live.End()},
		EndedAt:      time.Now(),
		Failed:       res == nil || (res.Err != nil && !res.Cancelled),
	}
	f.Outcome = outcome
	if len(r.finished) >= finishedTurnsMax {
		r.finished = append(r.finished[:0], r.finished[len(r.finished)-finishedTurnsMax+1:]...)
	}
	r.finished = append(r.finished, f)
}

// LiveTurns returns the turns in flight, oldest first, and the ones that
// ended, newest first.
func (r *TurnRunner) LiveTurns() ([]liveTurnView, []finishedTurn) {
	r.mu.Lock()
	defer r.mu.Unlock()
	live := make([]liveTurnView, 0, len(r.inflight))
	for t := range r.inflight {
		live = append(live, liveTurnView{TurnSnapshot: t.snap, ID: t.id, RanAt: t.ranAt, Principal: t.principal, Stats: t.live.Stats(), Steps: t.live.Steps()})
	}
	sortTurns(live)
	done := make([]finishedTurn, len(r.finished))
	for i, f := range r.finished {
		done[len(done)-1-i] = f
	}
	return live, done
}

func sortTurns(l []liveTurnView) {
	sort.SliceStable(l, func(i, j int) bool { return l[i].StartedAt.Before(l[j].StartedAt) })
}

// errTurnGone: the turn a stop named is not running any more.
var errTurnGone = errors.New("that turn is not running any more")

// StopTurn is StopTreeAs for one turn: it stops sessionKey's running turn
// only while that is still turnID, so a stop decided on a screen that is a
// second old cannot hit the turn that came after. Messages queued behind
// the turn are dropped with it, as with /stop.
func (r *TurnRunner) StopTurn(sessionKey, turnID, stopper string) (StopResult, error) {
	var res StopResult
	info, sub := r.SubAgent(sessionKey)
	r.mu.Lock()
	if turnID == "" || r.running[sessionKey] != turnID {
		r.mu.Unlock()
		return res, errTurnGone
	}
	if sub && info.Status == SubAgentRunning {
		// A sub-agent's parent waits for it and is told, as when a tool
		// cancels one.
		r.mu.Unlock()
		n := r.CancelSubAgent(sessionKey, "owner ("+stopper+")", false)
		return StopResult{StoppedRunning: n > 0, SubAgents: max(n-1, 0)}, nil
	}
	if stopper != "" {
		r.stoppers[turnID] = stopper
	}
	var finish func()
	res.StoppedRunning, res.DroppedQueued, finish = r.stopLocked(sessionKey)
	r.mu.Unlock()
	finish()
	// The sub-agents below it stop with it, quietly.
	keys, cancels := r.subagents.markTree(sessionKey, false, "/stop", true)
	r.cancelTree(keys, cancels)
	res.SubAgents = len(keys)
	return res, nil
}
