package gateway

import (
	"time"

	"conduit/internal/entities"
	"conduit/internal/members"
)

// The home device index for the member CLI (members/home_index.go): ids,
// domains, tiers and area ids and names, written by the pusher goroutine
// at most every indexEvery while the registry changes, only once the
// install has members (an install without members gets no new file).

const indexEvery = 5 * time.Second

// writeIndexIfDue writes the index when the registry changed and the last
// write is old enough. Pusher goroutine only.
func (p *entityPusher) writeIndexIfDue() {
	now := p.now()
	p.mu.Lock()
	due := (p.indexDirty || p.indexAt.IsZero()) && now.Sub(p.indexAt) >= indexEvery
	if due {
		p.indexDirty, p.indexAt = false, now
	}
	p.mu.Unlock()
	if !due || !p.g.hasMembers() {
		return
	}
	if p.g.members == nil {
		return
	}
	if err := members.WriteHomeIndex(p.g.members.DataRoot(), members.BuildHomeIndex(p.reg.List(entities.Filter{}), now)); err != nil {
		p.g.logger.Warn("members: the device index for `conduit member grant` was not written", "component", "home", "error", err)
	}
}
