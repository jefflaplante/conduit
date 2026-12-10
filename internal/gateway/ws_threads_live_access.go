package gateway

import "time"

// Access and busy state of a live turn (threads.live.v1): a member's
// mirrors are re-checked against the members registry while the turn runs,
// and clients are told a session is not busy once its stream_end went out.

// liveMemberRecheck is how often a member's mirror connection is checked
// against the members registry while it receives a turn (a disabled member
// stops receiving at the first frame after the check).
var liveMemberRecheck = time.Second

// sessionBusy is whether a session has a turn running or queued, as
// clients are told it (session_info, thread.busy, the thread snapshot): a
// turn whose stream_end went out is over, though the runner still holds
// the session for a moment.
func (g *Gateway) sessionBusy(key string) bool {
	if g.liveTurnEnding(key) {
		return g.turns().HasQueued(key)
	}
	return g.turns().Busy(key)
}

// preCheck asks the members registry, at most every liveMemberRecheck,
// whether a member's turn may still reach the member's other connections.
// It runs before lt.mu is taken (the registry may read its file); the
// answer is used under the lock, and the mirrors it refuses are closed
// after the lock is released (closeRefused).
func (lt *wsLiveTurn) preCheck() {
	if !lt.principal.IsMember() {
		return
	}
	lt.mu.Lock()
	due := time.Since(lt.memberAt) >= liveMemberRecheck
	if due {
		lt.memberAt = time.Now()
	}
	lt.mu.Unlock()
	if !due {
		return
	}
	refused := lt.g.memberRefusal(lt.principal) != nil
	lt.mu.Lock()
	lt.memberRefused = lt.memberRefused || refused
	lt.mu.Unlock()
}

// closeRefused closes (with the audit line) the member's mirror
// connections the registry refused. Called without lt.mu.
func (lt *wsLiveTurn) closeRefused(cs []*Client) {
	for _, c := range cs {
		lt.g.wsMemberGone(c)
	}
}
