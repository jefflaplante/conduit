package haclient

import (
	"context"
	"sync"
	"time"

	"conduit/internal/entities/ha"
)

// queue holds state events between the reader and the sink. It is bounded
// and never blocks the reader: events coalesce by entity id (the latest
// wins), and when more than max distinct entities are waiting it drops
// them all and asks for a full resync instead.
type queue struct {
	mu       sync.Mutex
	items    map[string]ha.StateEvent
	order    []string
	resync   bool
	registry bool
	max      int
	signal   chan struct{}
}

func newQueue(max int) *queue {
	return &queue{items: map[string]ha.StateEvent{}, max: max, signal: make(chan struct{}, 1)}
}

func (q *queue) push(ev ha.StateEvent) {
	q.mu.Lock()
	if !q.resync {
		if _, ok := q.items[ev.EntityID]; !ok {
			if len(q.items) >= q.max {
				q.items, q.order, q.resync = map[string]ha.StateEvent{}, nil, true
			} else {
				q.order = append(q.order, ev.EntityID)
			}
		}
		if !q.resync {
			q.items[ev.EntityID] = ev
		}
	}
	q.mu.Unlock()
	q.notify()
}

func (q *queue) registryChanged() {
	q.mu.Lock()
	q.registry = true
	q.mu.Unlock()
	q.notify()
}

func (q *queue) notify() {
	select {
	case q.signal <- struct{}{}:
	default:
	}
}

// take empties the queue.
func (q *queue) take() (events []ha.StateEvent, resync, registry bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, id := range q.order {
		events = append(events, q.items[id])
	}
	resync, registry = q.resync, q.registry
	q.items, q.order, q.resync, q.registry = map[string]ha.StateEvent{}, nil, false, false
	return events, resync, registry
}

// subscriptions: state changes and every registry change.
var subscribedEvents = []string{"state_changed", "entity_registry_updated", "device_registry_updated", "area_registry_updated"}

// run syncs the sink and then delivers queued events until ctx is done or
// a command fails. Subscriptions are made before the registries and
// states are fetched, so nothing that changes during the sync is missed:
// events that arrive meanwhile wait in the queue and are applied after
// the dump (the latest event per entity is never older than the dump).
func (s *session) run(ctx context.Context, sink Sink) error {
	c := s.c
	var cfg rawConfig
	if err := s.command(ctx, "get_config", nil, valueOf(&cfg)); err != nil {
		return err
	}
	for _, ev := range subscribedEvents {
		if err := s.command(ctx, "subscribe_events", map[string]any{"event_type": ev}, nil); err != nil {
			return err
		}
	}
	regs, err := s.registries(ctx, sink)
	if err != nil {
		return err
	}
	var states []rawState
	var dropped int
	if err := s.command(ctx, "get_states", nil, listOf(&states, &dropped)); err != nil {
		return err
	}
	// The session takes calls before the sink is told its entities are
	// available: a command sent the moment an entity shows as available
	// must find the socket, not be refused as "websocket down".
	c.setLive(s)
	c.deliverMu.Lock()
	if err := sink.SetConnected(true); err != nil {
		c.log.Warn("home assistant: connected", "error", err.Error())
	}
	if cfg.UnitSystem.Temperature != "" {
		if err := sink.SetUnitSystem(cfg.UnitSystem.Temperature); err != nil {
			c.log.Warn("home assistant: unit system", "error", err.Error())
		}
	}
	c.deliverErr("registries", sink.SetRegistries(regs))
	c.deliverErr("states", sink.SetStates(toStates(states)))
	c.up = true
	c.gen++
	c.via.Store(viaWebSocket)
	c.deliverMu.Unlock()
	c.setUp()
	c.log.Info("home assistant connected", "path", "/api/websocket", "entities", len(regs.Entries), "states", len(states))
	s.wantRelations()
	return s.deliver(ctx, sink, time.Now())
}

// deliver is the event loop after the sync: one HandleStates batch per
// drain of the queue.
func (s *session) deliver(ctx context.Context, sink Sink, lastRefresh time.Time) error {
	c := s.c
	var timer *time.Timer
	var timerC <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	check := time.NewTicker(c.t.pendingCheck)
	defer check.Stop()
	var warned time.Time
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-check.C:
			since := sink.PendingSince()
			stale := !since.IsZero() && time.Since(since) > c.t.pendingStale
			c.stale.Store(stale)
			if stale && time.Since(warned) > c.t.pendingWarnEvery {
				warned = time.Now()
				c.log.Warn("home assistant: registry changes waiting for a refresh; those entities take no commands",
					"pending_for", time.Since(since).Round(time.Second).String())
			}
			continue
		case <-s.q.signal:
		case <-timerC:
			timerC = nil
			regs, err := s.registries(ctx, sink)
			if err != nil {
				return err
			}
			lastRefresh = time.Now()
			c.deliverMu.Lock()
			c.deliverErr("registries", sink.SetRegistries(regs))
			c.deliverMu.Unlock()
			s.wantRelations()
			continue
		}
		events, resync, registry := s.q.take()
		if registry && timerC == nil {
			// Debounced: wait for more registry events, and never refresh
			// more often than registryMinGap. The source already refuses
			// commands to the changed entities (RegistryChanged).
			wait := max(c.t.registryDebounce, c.t.registryMinGap-time.Since(lastRefresh))
			timer = time.NewTimer(wait)
			timerC = timer.C
		}
		if resync {
			var states []rawState
			var dropped int
			if err := s.command(ctx, "get_states", nil, listOf(&states, &dropped)); err != nil {
				return err
			}
			c.log.Warn("home assistant: event backlog dropped; resynced all states", "states", len(states))
			c.deliverMu.Lock()
			c.deliverErr("states", sink.SetStates(toStates(states)))
			c.deliverMu.Unlock()
			continue
		}
		if len(events) == 0 {
			continue
		}
		c.deliverMu.Lock()
		c.deliverErr("states", sink.HandleStates(events))
		c.deliverMu.Unlock()
	}
}

// registries fetches all three registries. The sink's registry generation
// is read first, so changes reported during the fetch stay pending. An
// element that cannot be read is dropped and counted; a dropped entity or
// device element marks that registry incomplete, so the source fails
// closed for entities it cannot resolve.
func (s *session) registries(ctx context.Context, sink Sink) (ha.Registries, error) {
	gen := sink.RegistryGeneration()
	var areas []rawArea
	var devices []rawDevice
	var entries []rawEntry
	var d Dropped
	if err := s.command(ctx, "config/area_registry/list", nil, listOf(&areas, &d.Areas)); err != nil {
		return ha.Registries{}, err
	}
	if err := s.command(ctx, "config/device_registry/list", nil, listOf(&devices, &d.Devices)); err != nil {
		return ha.Registries{}, err
	}
	if err := s.command(ctx, "config/entity_registry/list", nil, listOf(&entries, &d.Entries)); err != nil {
		return ha.Registries{}, err
	}
	s.c.dropped.Store(&d)
	if d != (Dropped{}) {
		s.c.log.Warn("home assistant: unreadable registry elements dropped; entities they would describe are not taken",
			"entries", d.Entries, "devices", d.Devices, "areas", d.Areas)
	}
	return ha.Registries{Entries: toEntries(entries), Devices: toDevices(devices), Areas: toAreas(areas),
		EntriesIncomplete: d.Entries > 0, DevicesIncomplete: d.Devices > 0, Generation: gen}, nil
}

// deliverErr logs what the sink refused (the registry full, a bad unit).
// The text holds ids and counts only.
func (c *Client) deliverErr(what string, err error) {
	if err != nil {
		c.log.Warn("home assistant: sink refused "+what, "error", err.Error())
	}
}
