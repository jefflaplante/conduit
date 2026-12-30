package gateway

import (
	"context"
	"fmt"
	"strings"
	"time"

	"conduit/internal/entities"
	"conduit/internal/top"
	"conduit/internal/topui"
)

// The gateway's own figures as read-only home sensors (sensor.conduit_*,
// docs/top.md): a tile of the System page binds its headline numbers to
// them and they move between redraws. They exist while home devices are on.

const (
	topSensorSource = "conduit"
	// topSensorEvery is the pace while a connected client shows one of the
	// sensors, topSensorIdle otherwise: a look keeps the collector
	// sampling, so nobody looking must stay rare.
	topSensorEvery = 2 * time.Second
	topSensorIdle  = time.Minute
)

type topSensors struct {
	reg     *entities.Registry
	read    func() top.Snapshot
	watched func() bool
	now     func() time.Time
	last    time.Time
}

// Name implements entities.Source.
func (*topSensors) Name() string { return topSensorSource }

// Execute implements entities.Source: a reading takes no command.
func (*topSensors) Execute(context.Context, entities.Entity, entities.Command) error {
	return &entities.Error{Code: entities.CodeNotControllable, Msg: "Conduit's own figures are read-only"}
}

// startTopSensors registers the sensors and keeps them until ctx ends.
func (g *Gateway) startTopSensors(ctx context.Context) {
	h := g.homeEntities
	if h == nil {
		return
	}
	s := &topSensors{reg: h.reg, read: g.TopSnapshot, watched: g.topSensorsWatched, now: time.Now}
	if err := h.reg.Register(s, 0); err != nil {
		g.logger.Warn("conduit's own sensors are off", "component", "top", "error", err)
		return
	}
	g.topSvc.wg.Add(1)
	go func() {
		defer g.topSvc.wg.Done()
		t := time.NewTicker(topSensorEvery)
		defer t.Stop()
		for {
			s.tick()
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

// topSensorsWatched reports whether a connected client that draws live
// readings is there while the home screen names one of the sensors.
func (g *Gateway) topSensorsWatched() bool {
	if g.surface == nil || g.homeEntities == nil || !g.homeEntities.push.hasClients() {
		return false
	}
	for _, id := range g.surface.HomeCachedSourceRefs().IDs {
		if strings.HasPrefix(id, topui.SensorPrefix) {
			return true
		}
	}
	return false
}

func (p *entityPusher) hasClients() bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.clients) > 0
}

func (s *topSensors) tick() {
	now := s.now()
	if !s.last.IsZero() && now.Sub(s.last) < topSensorIdle && !s.watched() {
		return
	}
	s.last = now
	_ = s.reg.Apply(topSensorSource, topSensorEntities(s.read()), nil) // fails only for a full registry
}

// topSensorEntities are the sensors as s has them. What is not known is
// unavailable, never nought.
func topSensorEntities(s top.Snapshot) []entities.Entity {
	waiting := 0
	for _, t := range s.Turns {
		if t.State == top.StateQueued || t.State == top.StateWaiting {
			waiting++
		}
	}
	h := s.Host
	share := 0.0
	if h.MemTotalBytes > 0 {
		share = 100 * float64(h.MemUsedBytes) / float64(h.MemTotalBytes)
	}
	one := func(id, name, unit, state string, known bool) entities.Entity {
		e := entities.Entity{ID: topui.SensorPrefix + id, Name: "Conduit " + name, State: state, Available: known, Identity: "conduit:" + id}
		if unit != "" {
			e.Attributes = map[string]any{"unit": unit}
		}
		return e
	}
	return []entities.Entity{
		one(topui.SensorSpeed, "tokens per second", "tok/s", fmt.Sprintf("%.1f", s.LLM.TokensPerSecond), true),
		one(topui.SensorRunning, "turns running", "", fmt.Sprint(len(s.Turns)-waiting), true),
		one(topui.SensorWaiting, "turns waiting", "", fmt.Sprint(waiting), true),
		one(topui.SensorMemory, "memory", "MB", fmt.Sprintf("%.0f", float64(s.Process.RSSBytes)/(1<<20)), s.Process.RSSBytes > 0),
		one(topui.SensorCPU, "host CPU", "%", fmt.Sprintf("%.0f", h.CPUPercent), h.Supported),
		one(topui.SensorHostMemory, "host memory", "%", fmt.Sprintf("%.0f", share), h.Supported && h.MemTotalBytes > 0),
	}
}
