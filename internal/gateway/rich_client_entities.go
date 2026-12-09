package gateway

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sort"
	"sync/atomic"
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
	// Rate of the debug lines for messages a source could not use and
	// for refused commands: a noisy device or client must not flood the
	// log.
	homeDropLogBurst = 10
	homeDropLogRate  = 0.2 // per second

	// entity_command frames per connection, before anything else is done
	// with them: 20 at once, then 5 a second. Over it the frame is
	// answered rate_limited and neither logged (beyond the rate-limited
	// debug line) nor audited. The bucket lives on the Client, so it goes
	// with the connection and no connection can use up another's.
	entityCmdBurst = 20
	entityCmdRate  = 5.0
)

// homePolicyProbe is one class per domain the startup check evaluates
// (warnHomePolicy).
var homePolicyProbe = []string{
	"home.light.turn_on", "home.switch.turn_on", "home.fan.turn_on", "home.cover.open",
	"home.climate.set", "home.valve.open", "home.lock.unlock", "home.alarm_control_panel.disarm",
}

// homeEntities is the wiring of the home entity registry.
type homeEntities struct {
	reg  *entities.Registry
	cmd  *entities.Commander
	z2m  *entities.Z2M      // nil without home.zigbee2mqtt
	maps *entities.Mappings // nil without home.mappings
	// usesMQTT: a source reads MQTT (zigbee2mqtt, mappings, or no Home
	// Assistant source at all). Without it the broker is not needed.
	usesMQTT bool
	// readOnly: an MQTT source is configured and mqtt.publish_allowed is
	// off, so the MQTT sources have no command path and their entities
	// are drawn read-only.
	readOnly bool
	// ha is the Home Assistant source (rich_client_entities_ha.go); nil
	// without home.home_assistant. haErr says why it failed to start.
	ha    *haWiring
	haErr string
	// cmdTimeout bounds one command; haTimeout one to a Home Assistant
	// entity, slowTimeout one to a Home Assistant lock, cover, alarm panel
	// or thermostat (commandTimeout).
	cmdTimeout, haTimeout, slowTimeout time.Duration

	push     *entityPusher
	logger   *slog.Logger
	dropLogs *ratelimit.TokenBuckets
	// quietLogs bounds the debug lines for refused commands. cmdClock,
	// when set (tests), drives the per-connection command buckets.
	quietLogs *ratelimit.TokenBuckets
	cmdClock  func() time.Time

	unsubscribe func()
	stopSweep   context.CancelFunc
	sweepDone   chan struct{}

	// For the health check (rich_client_entities_health.go): when the
	// sources were built, the topics they read, and when the last message
	// on one of them arrived (Unix nanoseconds, 0 = none yet).
	startedAt  time.Time
	z2mPrefix  string              // "<base>/", "" without zigbee2mqtt
	mapTopics  map[string]struct{} // the mappings' exact topics
	lastSource atomic.Int64
}

// initHomeEntities builds the registry, its sources and the commander when
// home.enabled, feeds the sources from the MQTT service and starts the
// pusher. Config validation guarantees MQTT is on and the policy and
// mappings build; an error here still only disables the feature.
func (g *Gateway) initHomeEntities(cfg *config.Config) {
	if !cfg.Home.Enabled {
		return
	}
	usesMQTT := cfg.Home.NeedsMQTT()
	if usesMQTT && g.mqttService == nil {
		g.logger.Error("home devices disabled: the MQTT service is not configured", "component", "home")
		return
	}
	var pub entities.Publisher
	if usesMQTT && cfg.MQTT.PublishAllowed {
		pub = entityPublisher{svc: mqtt.NewServiceAdapter(g.mqttService)}
	}
	h, err := newHomeEntities(cfg.Home, pub, g.logger, g.auditEntityEvent)
	if err != nil {
		g.logger.Error("home devices disabled", "component", "home", "error", err)
		return
	}
	h.push = newEntityPusher(g, h.reg)
	h.unsubscribe = h.reg.Subscribe(h.push.onChange)

	var added []string
	if usesMQTT {
		var filters []string
		if h.z2m != nil {
			filters = append(filters, h.z2m.Subscription())
		}
		if h.maps != nil {
			topics := h.maps.Topics()
			sort.Strings(topics)
			filters = append(filters, topics...)
		}
		added = g.mqttService.AddSubscriptions(filters...)
		// OnAllEvents, not OnEvent: the sources need the feed-only traffic,
		// which every other consumer (the MQTT tool, the event rules) must
		// not see.
		g.mqttService.OnAllEvents(func(e mqtt.Event) { h.handleMessage(e.Topic, e.Payload, e.Retained) })
	}
	if cfg.Home.HomeAssistantEnabled() {
		// A failure here leaves the other sources running; the health
		// check reports it.
		if err := h.startHomeAssistant(cfg.Home, g.logger); err != nil {
			h.haErr = err.Error()
			g.logger.Error("home assistant source disabled", "component", "home", "error", err)
		}
	}

	h.startSweep()
	h.push.start()
	g.homeEntities = h
	if h.z2m != nil {
		// A tap on an action with a raw zigbee2mqtt publish is held to the
		// device's entity tier (rich_client_entities_guard.go).
		g.actionMQTT.guard = h.mqttGuard
	}
	g.warnHomePolicy()
	g.logger.Info("home devices enabled", "component", "home", "zigbee2mqtt", h.z2m != nil,
		"mappings", len(cfg.Home.Mappings), "home_assistant", h.ha != nil, "read_only", h.readOnly, "subscriptions_added", added)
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
		usesMQTT:    hc.NeedsMQTT(),
		readOnly:    hc.NeedsMQTT() && pub == nil,
		cmdTimeout:  entityCommandTimeout,
		haTimeout:   haCommandTimeout,
		slowTimeout: haSlowCommandTimeout,
		startedAt:   time.Now(),
		mapTopics:   map[string]struct{}{},
		logger:      logger,
		dropLogs:    ratelimit.NewTokenBuckets(homeDropLogBurst, homeDropLogRate, 1),
		quietLogs:   ratelimit.NewTokenBuckets(homeDropLogBurst, homeDropLogRate, 1),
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
		h.z2mPrefix = h.z2m.BaseTopic() + "/"
	}
	if len(hc.Mappings) > 0 {
		if h.maps, err = entities.NewMappings("", hc.Mappings, h.reg, 0, nil); err != nil {
			return fail(err)
		}
		for _, topic := range h.maps.Topics() {
			h.mapTopics[topic] = struct{}{}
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
	h.noteSourceMessage(topic)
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

// allowCommand spends one of the connection's entity_command tokens. The
// bucket is made on first use and lives on the Client.
func (h *homeEntities) allowCommand(c *Client) bool {
	c.mu.Lock()
	b := c.entityCmds
	if b == nil {
		b = ratelimit.NewTokenBuckets(entityCmdBurst, entityCmdRate, 1)
		if h.cmdClock != nil {
			b.SetClock(h.cmdClock)
		}
		c.entityCmds = b
	}
	c.mu.Unlock()
	return b.Allow("")
}

// quiet logs a refused command at debug, rate-limited across all
// connections, and nothing else: a client sending frames at line rate
// cannot flood the log or the policy decision log.
func (h *homeEntities) quiet(msg string, client *Client, reason string) {
	if !h.quietLogs.Allow("") {
		return
	}
	h.logger.Debug(msg, "component", "home", "client_id", client.ID, "reason", reason)
}

// warnHomePolicy logs one warning when the tool policy table refuses
// home device taps: a table entry or default of ask or deny for home.*
// refuses every tap for that class (there is no turn to ask in).
func (g *Gateway) warnHomePolicy() {
	eng := g.actionMQTT.audit
	if eng == nil {
		return
	}
	probe := homePolicyProbe
	if h := g.homeEntities; h != nil && h.ha != nil {
		// Home Assistant brings alarm panels that can be armed.
		probe = append(append([]string(nil), probe...), "home.alarm_control_panel.arm")
	}
	var refused []string
	for _, r := range eng.Evaluate(tapContext(&Client{}, ""), probeActions(probe)) {
		if r.Decision != policy.Allow {
			refused = append(refused, r.Class+"="+string(r.Decision))
		}
	}
	if len(refused) > 0 {
		g.logger.Warn("tool_policy refuses home device taps: ask and deny both refuse a tap. "+
			`Add "home": "allow" to tool_policy.classes to allow them (the confirm and locked tiers still apply)`,
			"component", "home", "classes", refused)
	}
}

func probeActions(classes []string) []policy.Action {
	out := make([]policy.Action, 0, len(classes))
	for _, c := range classes {
		out = append(out, policy.Action{Class: c})
	}
	return out
}

// stop ends the Home Assistant transport, the pusher, the sweep and the
// registry. Called after the MQTT service has stopped, so no message
// arrives meanwhile.
func (h *homeEntities) stop() {
	if h.ha != nil {
		h.ha.stop(h.logger)
	}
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
	if capable && client.roleUntagged {
		client.untaggedHomeWarn.Do(func() {
			g.logger.Warn("a token with no role is controlling home devices (untagged tokens count as owner); tag it with `conduit token set-role`",
				"component", "home", "client_id", client.ID, "token_id", client.TokenID, "client", client.ClientName())
		})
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

// noteEntitySessionChanged marks the clients whose active session is
// sessionKey for a shown-set check on the next tick.
func (g *Gateway) noteEntitySessionChanged(sessionKey string) {
	if h := g.homeEntities; h != nil {
		h.push.checkActive(sessionKey)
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
// visible home tiles (for a home client) and the visible canvas and
// widgets of the ONE session the connection has open now (its active
// session; Aegis moves it with the thread on screen). Sessions it watched
// earlier do not count. A client that is not entities-capable is shown
// nothing. The same rule decides what state a client is pushed and which
// entities it may command.
func (g *Gateway) shownEntities(client *Client) []string {
	home, session := g.shownEntityGroups(client)
	ids := append(append([]string(nil), home...), session...)
	sort.Strings(ids)
	return ids
}

// shownEntityGroups is shownEntities in two sorted groups: the home
// screen's ids, then the active session's that are not on the home screen.
func (g *Gateway) shownEntityGroups(client *Client) (home, session []string) {
	if !client.EntitiesCapable() || g.surface == nil {
		return nil, nil
	}
	onHome := map[string]struct{}{}
	if client.HomeCapable() {
		home, _ = g.surface.HomeShownEntities()
		for _, id := range home {
			onHome[id] = struct{}{}
		}
	}
	if key := client.SessionKey(); key != "" {
		ids, _ := g.surface.Store().ShownEntities(key)
		for _, id := range ids {
			if _, dup := onHome[id]; !dup {
				session = append(session, id)
			}
		}
	}
	return home, session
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
