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
	entries, devices, areas, err := s.registries(ctx)
	if err != nil {
		return err
	}
	var states []rawState
	if err := s.command(ctx, "get_states", nil, listOf(&states)); err != nil {
		return err
	}
	c.deliverMu.Lock()
	if err := sink.SetConnected(true); err != nil {
		c.log.Warn("home assistant: connected", "error", err.Error())
	}
	if cfg.UnitSystem.Temperature != "" {
		if err := sink.SetUnitSystem(cfg.UnitSystem.Temperature); err != nil {
			c.log.Warn("home assistant: unit system", "error", err.Error())
		}
	}
	c.deliverErr("registries", sink.SetRegistries(entries, devices, areas))
	c.deliverErr("states", sink.SetStates(toStates(states)))
	c.up = true
	c.gen++
	c.deliverMu.Unlock()
	c.setUp(s)
	c.log.Info("home assistant connected", "path", "/api/websocket", "entities", len(entries), "states", len(states))
	return s.deliver(ctx, sink, time.Now())
}

// deliver is the event loop after the sync.
func (s *session) deliver(ctx context.Context, sink Sink, lastRefresh time.Time) error {
	c := s.c
	var timer *time.Timer
	var timerC <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.q.signal:
		case <-timerC:
			timerC = nil
			entries, devices, areas, err := s.registries(ctx)
			if err != nil {
				return err
			}
			lastRefresh = time.Now()
			c.deliverMu.Lock()
			c.deliverErr("registries", sink.SetRegistries(entries, devices, areas))
			c.deliverMu.Unlock()
			continue
		}
		events, resync, registry := s.q.take()
		if registry && timerC == nil {
			// Debounced: wait for more registry events, and never refresh
			// more often than registryMinGap.
			wait := max(c.t.registryDebounce, c.t.registryMinGap-time.Since(lastRefresh))
			timer = time.NewTimer(wait)
			timerC = timer.C
		}
		if resync {
			var states []rawState
			if err := s.command(ctx, "get_states", nil, listOf(&states)); err != nil {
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
		for _, ev := range events {
			c.deliverErr("state", sink.HandleState(ev))
		}
		c.deliverMu.Unlock()
	}
}

func (s *session) registries(ctx context.Context) ([]ha.RegistryEntry, []ha.Device, []ha.Area, error) {
	var areas []rawArea
	var devices []rawDevice
	var entries []rawEntry
	if err := s.command(ctx, "config/area_registry/list", nil, listOf(&areas)); err != nil {
		return nil, nil, nil, err
	}
	if err := s.command(ctx, "config/device_registry/list", nil, listOf(&devices)); err != nil {
		return nil, nil, nil, err
	}
	if err := s.command(ctx, "config/entity_registry/list", nil, listOf(&entries)); err != nil {
		return nil, nil, nil, err
	}
	return toEntries(entries), toDevices(devices), toAreas(areas), nil
}

// deliverErr logs what the sink refused (the registry full, a bad unit).
// Rate is bounded by HA's event rate; the text holds ids and counts only.
func (c *Client) deliverErr(what string, err error) {
	if err != nil {
		c.log.Warn("home assistant: sink refused "+what, "error", err.Error())
	}
}
