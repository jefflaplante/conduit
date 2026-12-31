package gateway

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"

	"conduit/internal/config"
	"conduit/internal/entities"
	"conduit/internal/entities/ha"
	"conduit/internal/haclient"
)

// The Home Assistant source (config home.home_assistant, docs/rich-client.md
// "Home Assistant"). internal/entities/ha holds the model and every
// decision, internal/haclient the WebSocket transport; this file builds
// them, runs the transport for the gateway's lifetime and answers what
// the command path and the health check need to know.
//
//   - The source registers below the MQTT sources (priority), so an id
//     both know keeps zigbee2mqtt or a mapping as its command path.
//   - read_only builds the source without a Caller: states, no commands.
//   - Commands to its locks, covers, alarm panels and thermostats wait for
//     the device in Home Assistant: they get slowTimeout (20 s; 40 s for a
//     thermostat mode and temperature change) and their own per-connection
//     bound (trySlowControl); its scenes sceneTimeout (9 s) and the same
//     bound; its other entities haTimeout (5 s); zigbee2mqtt keeps
//     cmdTimeout (3 s). The Home Assistant budgets match haclient's call
//     deadlines through ha.CallClassOf.
//   - auth_invalid ends the transport for good (haclient logs it once at
//     Error); the health check stays crit until the config changes and
//     the gateway restarts.

// haCommandTimeout bounds any other command to a Home Assistant entity
// (haclient allows a service call as long).
const haCommandTimeout = ha.OrdinaryCallTimeout

// haSlowCommandTimeout bounds a command to a Home Assistant lock, cover,
// alarm panel or thermostat: Home Assistant answers those service calls
// only once the device has.
const haSlowCommandTimeout = ha.SlowCallTimeout

// haSceneCommandTimeout bounds a scene: scene.turn_on answers once the
// scene's devices are set. It stays under the client's 10 s busy release.
const haSceneCommandTimeout = ha.SceneCallTimeout

// Which Home Assistant commands are slow, and their budgets, come from
// ha.CallClassOf, the table haclient's call deadlines read too: locks,
// covers, alarm panels and thermostats (wait for the device), scenes
// (scene.turn_on waits for its member devices); everything else,
// script.turn_on included (it returns once the script has started), is
// ordinary.

// haTransport is what the wiring needs from *haclient.Client; tests
// substitute a fake.
type haTransport interface {
	Health() haclient.Health
}

// haWiring is one running Home Assistant source and its transport.
type haWiring struct {
	src       *ha.Source
	transport haTransport
	readOnly  bool
	now       func() time.Time

	mu        sync.Mutex // guards the next four
	startedAt time.Time
	cancel    context.CancelFunc
	done      chan struct{} // closed when the transport's Run has returned
	transRun  func(context.Context, haclient.Sink) error

	everUp    atomic.Bool
	downSince atomic.Int64 // Unix ns of the last up→down; 0 while up or never up
	// stopped: Run returned before shutdown (auth_invalid, a panic, or an
	// error); authInvalid: because the token was rejected.
	stopped     atomic.Bool
	authInvalid atomic.Bool
}

// haPriority is the source's registry priority: the configured one, or
// (0, the default) one below the MQTT sources (zigbee2mqtt's priority
// and the mappings' 0), so nothing that worked before changes source.
func haPriority(hc config.HomeConfig) int {
	if p := hc.HomeAssistant.Priority; p != 0 {
		return p
	}
	lowest := 0
	if hc.Zigbee2MQTT != nil && hc.Zigbee2MQTT.Priority < lowest {
		lowest = hc.Zigbee2MQTT.Priority
	}
	return lowest - 1
}

// startHomeAssistant builds the transport and the source and runs the
// transport until stop. hc.HomeAssistant must be set and enabled.
func (h *homeEntities) startHomeAssistant(hc config.HomeConfig, logger *slog.Logger) error {
	cfg := *hc.HomeAssistant
	client, err := haclient.New(haclient.Options{Config: cfg, Logger: logger})
	if err != nil {
		return err
	}
	var caller ha.Caller
	if !cfg.ReadOnly {
		caller = client
	}
	w, err := h.addHomeAssistant(hc, caller, client)
	if err != nil {
		return err
	}
	w.run(client.Run, logger)
	return nil
}

// addHomeAssistant registers the source with the registry. caller nil
// makes it read-only. It starts nothing.
func (h *homeEntities) addHomeAssistant(hc config.HomeConfig, caller ha.Caller, transport haTransport) (*haWiring, error) {
	cfg := *hc.HomeAssistant
	cfg.Priority = haPriority(hc)
	src, err := ha.New(cfg, h.reg, caller)
	if err != nil {
		return nil, err
	}
	w := &haWiring{src: src, transport: transport, readOnly: caller == nil, startedAt: time.Now(), now: time.Now}
	h.ha = w
	return w, nil
}

// haSink is the source as the transport's sink, noting connection changes
// for the health check.
type haSink struct {
	*ha.Source
	w *haWiring
}

var _ haclient.Sink = haSink{}

func (s haSink) SetConnected(up bool) error {
	s.w.noteConnected(up)
	return s.Source.SetConnected(up)
}

func (w *haWiring) noteConnected(up bool) {
	switch {
	case up:
		w.everUp.Store(true)
		w.downSince.Store(0)
	case w.everUp.Load() && w.downSince.Load() == 0:
		w.downSince.Store(w.now().UnixNano())
	}
}

// run starts the transport on its own goroutine until stop. Run's return
// before shutdown is final: auth_invalid must not be retried (Home
// Assistant bans clients that keep failing), and anything else is a bug
// the health check reports.
func (w *haWiring) run(run func(context.Context, haclient.Sink) error, logger *slog.Logger) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	w.mu.Lock()
	w.cancel, w.done, w.transRun = cancel, done, run
	w.mu.Unlock()
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				w.stopped.Store(true)
				logger.Error("home assistant transport panicked", "component", "home", "panic", fmt.Sprint(r),
					"stack", string(debug.Stack()))
			}
		}()
		err := run(ctx, haSink{Source: w.src, w: w})
		if ctx.Err() != nil {
			return
		}
		w.stopped.Store(true)
		switch {
		case errors.Is(err, haclient.ErrAuthInvalid):
			w.authInvalid.Store(true) // haclient logged it at Error
		case err != nil:
			logger.Error("home assistant transport stopped", "component", "home", "error", err.Error())
		default:
			logger.Error("home assistant transport stopped", "component", "home")
		}
	}()
}

// stop ends the transport and waits for it, at most homeStopWait; false =
// it still runs.
func (w *haWiring) stop(logger *slog.Logger) bool {
	w.mu.Lock()
	cancel, done := w.cancel, w.done
	w.mu.Unlock()
	if cancel == nil {
		return true
	}
	cancel()
	t := time.NewTimer(homeStopWait)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		logger.Warn("home assistant transport did not stop in time", "component", "home")
		return false
	}
}

func (w *haWiring) started() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.startedAt
}

// restart starts the transport over, as at the gateway's start. After a
// rejected token this is one attempt more, made because a person asked.
func (w *haWiring) restart(logger *slog.Logger) error {
	w.mu.Lock()
	run := w.transRun
	w.mu.Unlock()
	if run == nil {
		return errors.New("the connection was never started")
	}
	if !w.stop(logger) {
		return errors.New("the present connection does not end; try again in a moment")
	}
	w.mu.Lock()
	w.startedAt = w.now()
	w.mu.Unlock()
	w.everUp.Store(false)
	w.downSince.Store(0)
	w.stopped.Store(false)
	w.authInvalid.Store(false)
	w.run(run, logger)
	return nil
}

// commandTimeout is the budget of one command to id: slowTimeout for a
// Home Assistant lock, cover, alarm panel or thermostat, twice that for a
// thermostat change of mode and temperature (two service calls, each of
// which may wait for the device), sceneTimeout for a scene, haTimeout for
// any other Home Assistant entity, cmdTimeout for everything else
// (zigbee2mqtt publishes).
func (h *homeEntities) commandTimeout(id string, value map[string]any) time.Duration {
	if h.ha != nil && h.reg.SourceOf(id) == h.ha.src.Name() {
		domain := entities.DomainOf(id)
		d := ha.CallClassOf(domain).Timeout(orDefault(h.haTimeout, haCommandTimeout),
			orDefault(h.slowTimeout, haSlowCommandTimeout), orDefault(h.sceneTimeout, haSceneCommandTimeout))
		if domain == entities.DomainClimate && climateTwoCalls(value) {
			return 2 * d
		}
		return d
	}
	return orDefault(h.cmdTimeout, entityCommandTimeout)
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// climateTwoCalls reports whether a climate set becomes two service calls
// (set_hvac_mode, then set_temperature).
func climateTwoCalls(value map[string]any) bool {
	_, mode := value["hvac_mode"]
	_, t := value["target_temperature"]
	_, lo := value["target_low"]
	_, hi := value["target_high"]
	return mode && (t || lo || hi)
}

// slowCommand reports whether a command to id goes to Home Assistant in a
// domain whose service calls wait for devices (a slow domain or a scene).
func (h *homeEntities) slowCommand(id string) bool {
	return h.ha != nil && ha.CallClassOf(entities.DomainOf(id)) != ha.CallOrdinary && h.reg.SourceOf(id) == h.ha.src.Name()
}

// maxSlowInFlight bounds the slow Home Assistant commands one connection
// may have in flight. They have their own bound, apart from the shared
// control bound (runControl), so they can never fill it and push other
// control frames inline onto the read loop.
const maxSlowInFlight = 4

// trySlowControl runs fn on its own goroutine when the connection has
// fewer than maxSlowInFlight slow commands in flight, and refuses
// otherwise: a slow command never runs inline on the read loop.
func (g *Gateway) trySlowControl(what string, client *Client, fn func()) bool {
	client.mu.Lock()
	if client.slowControl == nil {
		client.slowControl = make(chan struct{}, maxSlowInFlight)
	}
	sem := client.slowControl
	client.mu.Unlock()
	select {
	case sem <- struct{}{}:
		g.goSafe(what, client, func() {
			defer func() { <-sem }()
			fn()
		})
		return true
	default:
		return false
	}
}
