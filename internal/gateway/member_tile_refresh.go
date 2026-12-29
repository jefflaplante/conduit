package gateway

import (
	"context"
	"errors"
	"fmt"
	"time"

	"conduit/internal/members"
	"conduit/internal/principal"
	"conduit/internal/surface"
	"conduit/internal/tools/scheduling"
)

// Timed refreshes of the tiles on members' home screens (Widget
// refresh_every). The schedule is stored with the tile; the owner's
// scheduler, whose jobs can run shell commands, has no part in it. The loop
// of the reminders looks at what is due. A refresh is one background turn
// as the member, like a scheduled task: their model, tools and limits,
// behind everyone who is waiting. One runs at a time for the household, it
// does not begin while a turn of the member's runs, and it is stopped and
// put off when the member writes meanwhile. When a tile is due next is kept
// in memory: a time that passed while the gateway was off is skipped.

const (
	tileRefreshCheckEvery = 30 * time.Second
	tileRefreshPutOff     = 5 * time.Minute
	tileRefreshPoll       = 500 * time.Millisecond
)

// tileRefresh is one tile's place in the loop. Guarded by
// memberReminderLoop.mu.
type tileRefresh struct {
	schedule string
	next     time.Time
	tries    int
	running  bool
	seen     time.Time
}

var (
	errHomeExtras   = errors.New("page layouts, home rules, tile sizes and refresh schedules are not available on this account's home screen")
	errRefreshOff   = errors.New("scheduled work is switched off for this account, so a tile cannot have a refresh schedule")
	errTileGaveWay  = errors.New("the member's own message came first")
	errRefreshLimit = fmt.Errorf("%d tiles have a refresh schedule already, which is the limit; end one first (refresh_every off)", members.MaxTileRefreshes)
)

// memberHomeExtras refuses a guest what is more than their tiles and pages.
func (g *Gateway) memberHomeExtras(pid string) error {
	if m, ok := g.refreshMember(pid); !ok || !m.HomeExtrasOn() {
		return errHomeExtras
	}
	return nil
}

// memberRefreshCheck is the hub's question before a member's tile gets a
// schedule.
func (g *Gateway) memberRefreshCheck(pid, cron string, others int) error {
	if m, ok := g.refreshMember(pid); !ok || !m.RefreshOn() {
		return errRefreshOff
	}
	if others >= members.MaxTileRefreshes {
		return errRefreshLimit
	}
	gap, err := scheduling.ShortestGap(cron, time.Now())
	if err != nil {
		return err
	}
	if gap < members.MinTaskInterval {
		return fmt.Errorf("that is too often: leave at least %d minutes between two refreshes", int(members.MinTaskInterval.Minutes()))
	}
	return nil
}

func (g *Gateway) refreshMember(pid string) (members.Member, bool) {
	p, err := principal.Member(pid)
	if err != nil {
		return members.Member{}, false
	}
	return g.memberHomeMember(p)
}

// runDueTileRefreshes starts the refresh that is due longest, unless one
// runs.
func (g *Gateway) runDueTileRefreshes(ctx context.Context, now time.Time) {
	if g.members == nil || g.surface == nil || g.draining() {
		return
	}
	l := &g.memberReminderLoop
	l.mu.Lock()
	early := now.Before(l.tilesNext)
	if !early {
		l.tilesNext = now.Add(tileRefreshCheckEvery)
	}
	l.mu.Unlock()
	if early {
		return
	}
	type due struct {
		p   principal.Principal
		w   *surface.Widget
		key string
		at  time.Time
	}
	var first *due
	busy := false
	for _, m := range g.members.Active() {
		p, err := principal.Member(m.ID)
		if err != nil || !m.RefreshOn() {
			continue
		}
		waits := g.members.TurnRunning(m.ID)
		for _, w := range g.surface.MemberRefreshes(m.ID) {
			key := surface.MemberTileKey(m.ID, w.ID)
			at, running := g.tileDue(key, w, now)
			busy = busy || running
			if !running && !waits && !at.After(now) && (first == nil || at.Before(first.at)) {
				first = &due{p, w, key, at}
			}
		}
	}
	l.mu.Lock()
	for key, t := range l.tiles {
		if !t.seen.Equal(now) && !t.running {
			delete(l.tiles, key) // the tile, its schedule or its owner is gone
		} else if t.running {
			busy = true
		}
	}
	if first == nil || busy {
		l.mu.Unlock()
		return
	}
	t := l.tiles[first.key]
	t.running = true
	t.tries++
	l.wg.Add(1)
	l.mu.Unlock()
	go func() {
		defer l.wg.Done()
		err := errors.New("stopped by a fault")
		defer func() { g.tileRefreshed(ctx, first.p, first.w, first.key, err) }()
		g.runSafe("member_tile_refresh", nil, func() { err = g.refreshMemberTile(ctx, first.p, first.w) })
	}()
}

// tileDue is when tile w is due and whether its refresh runs now. A tile
// seen for the first time, or with another schedule, is due at the
// schedule's next time.
func (g *Gateway) tileDue(key string, w *surface.Widget, now time.Time) (time.Time, bool) {
	l := &g.memberReminderLoop
	l.mu.Lock()
	defer l.mu.Unlock()
	t := l.tiles[key]
	if t == nil || (t.schedule != w.Refresh.Every && !t.running) {
		t = &tileRefresh{schedule: w.Refresh.Every, next: nextTileRefresh(key, w.Refresh.Every, now)}
		if l.tiles == nil {
			l.tiles = map[string]*tileRefresh{}
		}
		l.tiles[key] = t
	}
	t.seen = now
	return t.next, t.running
}

// nextTileRefresh spreads the tiles of all members over the hour by their
// key, which names the member.
func nextTileRefresh(key, every string, now time.Time) time.Time {
	cron, err := surface.RefreshSchedule(every, key)
	if err == nil {
		var next time.Time
		if next, err = scheduling.NextTime(cron, now); err == nil {
			return next
		}
	}
	return now.Add(24 * time.Hour) // cannot happen for a schedule a put accepted
}

// refreshMemberTile runs one refresh of p's tile w.
func (g *Gateway) refreshMemberTile(ctx context.Context, p principal.Principal, w *surface.Widget) error {
	return g.memberSlot(ctx, func() error {
		// Asked again: waiting for the slot can take a while.
		m, ok := g.refreshMember(p.ID)
		cur, there := g.surface.MemberHomeWidget(p.ID, w.ID)
		if !ok || !m.RefreshOn() || !there || cur.Refresh == nil || cur.Hidden {
			return nil
		}
		ctx, stop := context.WithCancelCause(ctx)
		defer stop(nil)
		go func() {
			t := time.NewTicker(tileRefreshPoll)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					if g.members.TurnWaiting(p.ID) {
						stop(errTileGaveWay)
						return
					}
				}
			}
		}()
		_, _, err := g.runMemberBackground(ctx, p, "tile", "member-tile-refresh", homeRefreshPrompt(cur))
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return err
	})
}

// tileRefreshed says when the tile is due again: at its schedule's next
// time, or sooner when the refresh failed or gave way.
func (g *Gateway) tileRefreshed(ctx context.Context, p principal.Principal, w *surface.Widget, key string, err error) {
	if ctx.Err() != nil {
		return // the gateway stops
	}
	now := time.Now()
	l := &g.memberReminderLoop
	l.mu.Lock()
	if t := l.tiles[key]; t != nil {
		t.running = false
		t.next = nextTileRefresh(key, t.schedule, now)
		if again := now.Add(tileRefreshPutOff); err != nil && t.tries < reminderTries && again.Before(t.next) {
			t.next = again
		} else {
			t.tries = 0
		}
	}
	l.mu.Unlock()
	if errors.Is(err, errTileGaveWay) {
		return
	}
	action := "sent"
	if err != nil {
		action = "failed"
		g.logger.Warn("members: a tile was not refreshed", "component", "members", "principal", p.ID, "widget", w.ID, "error", err)
	}
	g.auditMember(members.Event{Event: members.EventTileRefresh, Principal: p.ID, Item: w.ID, Action: action, OK: members.Bool(err == nil)})
}
