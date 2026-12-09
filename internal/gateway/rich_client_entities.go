package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sort"
	"time"

	"conduit/internal/config"
	"conduit/internal/entities"
	"conduit/internal/mqtt"
	"conduit/internal/policy"
	"conduit/internal/ratelimit"
	"conduit/internal/tools/types"
)

// Home devices for rich clients (config `home`, docs/rich-client.md "Home
// devices"). The entities package holds the registry, the sources and the
// safety policy; this file builds them, feeds them from the MQTT service
// and decides which entities each client is shown. Pushing state is in
// rich_client_entities_push.go, commands in
// rich_client_entities_command.go.
//
// Only owner connections that render the surface and declared the
// "entities" capability are shown entity state or may command: device
// names and states stay with the owner. Everything here is nil and inert
// unless home.enabled.

const (
	// homeStopWait bounds the wait for the registry's dispatcher and the
	// stale sweep at shutdown.
	homeStopWait = 2 * time.Second
	// Rate of the debug lines for messages a source could not use: a
	// noisy device must not flood the log.
	homeDropLogBurst = 10
	homeDropLogRate  = 0.2 // per second
)

// homeEntities is the wiring of the home entity registry.
type homeEntities struct {
	reg  *entities.Registry
	cmd  *entities.Commander
	z2m  *entities.Z2M      // nil without home.zigbee2mqtt
	maps *entities.Mappings // nil without home.mappings
	// readOnly: mqtt.publish_allowed is off, so no source has a command
	// path and every entity is drawn read-only.
	readOnly bool
	push     *entityPusher
	logger   *slog.Logger
	dropLogs *ratelimit.TokenBuckets

	unsubscribe func()
	stopSweep   context.CancelFunc
	sweepDone   chan struct{}
}

// initHomeEntities builds the registry, its sources and the commander when
// home.enabled, feeds the sources from the MQTT service and starts the
// pusher. Config validation guarantees MQTT is on and the policy and
// mappings build; an error here still only disables the feature.
func (g *Gateway) initHomeEntities(cfg *config.Config) {
	if !cfg.Home.Enabled {
		return
	}
	if g.mqttService == nil {
		g.logger.Error("home devices disabled: the MQTT service is not configured", "component", "home")
		return
	}
	var pub entities.Publisher
	if cfg.MQTT.PublishAllowed {
		pub = entityPublisher{svc: mqtt.NewServiceAdapter(g.mqttService)}
	}
	h, err := newHomeEntities(cfg.Home, pub, g.logger, g.auditEntityEvent)
	if err != nil {
		g.logger.Error("home devices disabled", "component", "home", "error", err)
		return
	}
	h.push = newEntityPusher(g, h.reg)
	h.unsubscribe = h.reg.Subscribe(h.push.onChange)

	var filters []string
	if h.z2m != nil {
		filters = append(filters, h.z2m.Subscription())
	}
	if h.maps != nil {
		topics := h.maps.Topics()
		sort.Strings(topics)
		filters = append(filters, topics...)
	}
	added := g.mqttService.AddSubscriptions(filters...)
	g.mqttService.OnEvent(func(e mqtt.Event) { h.handleMessage(e.Topic, e.Payload, e.Retained) })

	h.startSweep()
	h.push.start()
	g.homeEntities = h
	g.logger.Info("home devices enabled", "component", "home", "zigbee2mqtt", h.z2m != nil,
		"mappings", len(cfg.Home.Mappings), "read_only", h.readOnly, "subscriptions_added", added)
	if h.readOnly {
		g.logger.Warn("home devices are read-only: mqtt.publish_allowed is off", "component", "home")
	}
}

// newHomeEntities builds the registry, sources and commander. It starts
// nothing but the registry's dispatcher.
func newHomeEntities(hc config.HomeConfig, pub entities.Publisher, logger *slog.Logger, audit func(entities.AuditEvent)) (*homeEntities, error) {
	policyCfg, err := entities.NewPolicy(hc.Control)
	if err != nil {
		return nil, err
	}
	h := &homeEntities{
		readOnly: pub == nil,
		logger:   logger,
		dropLogs: ratelimit.NewTokenBuckets(homeDropLogBurst, homeDropLogRate, 1),
	}
	h.reg = entities.NewRegistry(entities.RegistryOptions{
		Policy: policyCfg,
		OnSubscriberPanic: func(r any) {
			logger.Error("home entity subscriber panicked", "component", "home", "panic", fmt.Sprint(r))
		},
	})
	fail := func(err error) (*homeEntities, error) {
		h.reg.Close()
		return nil, err
	}
	if hc.Zigbee2MQTT != nil {
		if h.z2m, err = entities.NewZ2M(*hc.Zigbee2MQTT, h.reg, pub); err != nil {
			return fail(err)
		}
	}
	if len(hc.Mappings) > 0 {
		if h.maps, err = entities.NewMappings("", hc.Mappings, h.reg, 0, nil); err != nil {
			return fail(err)
		}
	}
	h.cmd = entities.NewCommander(h.reg, entities.CommanderOptions{Audit: audit})
	return h, nil
}

// startSweep runs the mappings' stale_after sweep until stop.
func (h *homeEntities) startSweep() {
	h.sweepDone = make(chan struct{})
	if h.maps == nil {
		close(h.sweepDone)
		h.stopSweep = func() {}
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.stopSweep = cancel
	go func() {
		defer close(h.sweepDone)
		h.maps.Run(ctx)
	}()
}

// handleMessage feeds one MQTT message to the sources. It runs on the MQTT
// callback goroutine and is cheap (in-memory parsing, never blocking on
// subscribers). A panic is contained here so a source bug cannot take
// down the MQTT client's goroutine.
func (h *homeEntities) handleMessage(topic string, payload []byte, retained bool) {
	defer func() {
		if r := recover(); r != nil {
			h.logger.Error("home entity source panicked", "component", "home", "panic", fmt.Sprint(r),
				"stack", string(debug.Stack()))
		}
	}()
	if h.z2m != nil {
		h.logDrop(h.z2m.HandleMessage(topic, payload, retained))
	}
	if h.maps != nil {
		h.logDrop(h.maps.HandleMessage(topic, payload, retained))
	}
}

// logDrop logs why a source could not use a message, at debug and
// rate-limited. The error names the topic, never the payload.
func (h *homeEntities) logDrop(err error) {
	if err == nil || !h.dropLogs.Allow("") {
		return
	}
	h.logger.Debug("home entity message not used", "component", "home", "error", err.Error())
}

// stop ends the pusher, the sweep and the registry. Called after the MQTT
// service has stopped, so no message arrives meanwhile.
func (h *homeEntities) stop() {
	if h.unsubscribe != nil {
		h.unsubscribe()
	}
	if h.push != nil {
		h.push.stop()
	}
	if h.stopSweep != nil {
		h.stopSweep()
	}
	h.reg.Close()
	timeout := time.NewTimer(homeStopWait)
	defer timeout.Stop()
	for _, done := range []<-chan struct{}{h.reg.Done(), h.sweepDone} {
		if done == nil {
			continue
		}
		select {
		case <-done:
		case <-timeout.C:
			h.logger.Warn("home devices: a goroutine did not stop in time", "component", "home")
			return
		}
	}
}

func (g *Gateway) stopHomeEntities() {
	if g.homeEntities != nil {
		g.homeEntities.stop()
	}
}

// entityPublisher sends zigbee2mqtt commands through the MQTT service the
// MQTT tool uses (one broker connection): never retained, QoS from config
// (raised to at least 1 by the client, so the broker acknowledges).
type entityPublisher struct {
	svc types.MQTTService
}

func (p entityPublisher) Publish(ctx context.Context, topic string, payload []byte) error {
	st := p.svc.Status()
	if !st.PublishAllowed {
		return &entities.Error{Code: entities.CodeNotControllable, Msg: "mqtt.publish_allowed is off"}
	}
	if !st.Connected {
		return &entities.Error{Code: entities.CodeUnavailable, Msg: "the MQTT broker is not connected"}
	}
	_, err := p.svc.Publish(ctx, topic, payload, directQoS(st), false)
	return err
}

// EntitiesCapable reports whether the client is sent entity state and may
// command: an owner surface client that declared "entities" while home
// devices are on.
func (c *Client) EntitiesCapable() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.entities
}

func (c *Client) setEntitiesCapable(v bool) {
	c.mu.Lock()
	c.entities = v
	c.mu.Unlock()
}

func hasCapability(list []string, want string) bool {
	for _, c := range list {
		if c == want {
			return true
		}
	}
	return false
}

// helloEntities records the capability from a client_hello and, for a
// capable client, asks for a snapshot (sent on the pusher's next tick,
// even when the client is shown nothing, so it drops stale entities).
// Call after the surface and home capabilities are recorded.
func (g *Gateway) helloEntities(client *Client, declared bool) {
	h := g.homeEntities
	capable := declared && h != nil && client.Owner && client.SurfaceCapable()
	client.setEntitiesCapable(capable)
	if h == nil {
		return
	}
	if capable {
		h.push.add(client)
	} else {
		h.push.remove(client.ID)
	}
}

// resendEntitySnapshot asks for a fresh snapshot for the client (after
// surface_sync).
func (g *Gateway) resendEntitySnapshot(client *Client) {
	if h := g.homeEntities; h != nil && client.EntitiesCapable() {
		h.push.force(client.ID)
	}
}

// noteEntitySessionChanged marks the clients watching sessionKey for a
// shown-set check on the next tick.
func (g *Gateway) noteEntitySessionChanged(sessionKey string) {
	if h := g.homeEntities; h != nil {
		h.push.checkWatching(sessionKey)
	}
}

// noteEntityHomeChanged marks every entities client for a check.
func (g *Gateway) noteEntityHomeChanged() {
	if h := g.homeEntities; h != nil {
		h.push.checkAll()
	}
}

// forgetEntityClient drops a closed connection's push state and its
// confirmation tokens.
func (g *Gateway) forgetEntityClient(client *Client) {
	if h := g.homeEntities; h != nil {
		h.push.remove(client.ID)
		h.cmd.ForgetConn(client.ID)
	}
}

// shownEntities is the sorted set of entity ids the client is shown: the
// home screen's (for a home client) and that of every session the
// connection has open (a rich client keeps several threads, each with its
// canvas and widgets, and receives surface ops for all of them), visible
// nodes only. A client that is not entities-capable is shown nothing. The
// same function decides what state a client is pushed and which entities
// it may command.
func (g *Gateway) shownEntities(client *Client) []string {
	if !client.EntitiesCapable() || g.surface == nil {
		return nil
	}
	set := map[string]struct{}{}
	if client.HomeCapable() {
		home, _ := g.surface.HomeShownEntities()
		for _, id := range home {
			set[id] = struct{}{}
		}
	}
	for _, k := range client.WatchedSessions() {
		sess, _ := g.surface.Store().ShownEntities(k)
		for _, id := range sess {
			set[id] = struct{}{}
		}
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// entityClass is the policy action class of a command:
// home.<domain>.<action>, or home.invalid for a frame that names no valid
// entity or action.
func entityClass(entity, action string) string {
	if !entities.ValidID(entity) || !validEntityAction(action) {
		return "home.invalid"
	}
	return "home." + entities.DomainOf(entity) + "." + action
}

// entityPolicy is the tool policy table's answer for a command. As for
// direct MQTT publishes it is enforced here even in shadow mode; no
// engine (policy off) is allow.
func (g *Gateway) entityPolicy(client *Client, class, entity string) policy.Decision {
	eng := g.actionMQTT.audit
	if eng == nil {
		return policy.Allow
	}
	res := eng.Evaluate(tapContext(client, client.SessionKey()), []policy.Action{{Class: class, Target: entity}})
	if len(res) == 0 {
		return policy.Allow
	}
	return res[0].Decision
}
