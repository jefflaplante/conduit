// Package haclient is the Home Assistant transport for the ha entity
// source: the WebSocket API for registries, states and events, service
// calls over that socket (or REST while it is down), and a REST state
// poll as a fallback. It holds no entity logic; everything it learns goes
// to a Sink (*ha.Source).
//
// # Model
//
//   - Run keeps one WebSocket session to {url}/api/websocket: auth_required,
//     auth with the long-lived token, auth_ok (auth_invalid stops Run with
//     ErrAuthInvalid: retrying cannot help and HA bans clients that keep
//     failing). Then, with incrementing ids: get_config (temperature unit),
//     subscribe_events for state_changed, entity_registry_updated,
//     device_registry_updated and area_registry_updated, the area, device
//     and entity registry lists, and get_states. Subscriptions come before
//     the fetches so nothing that changes during the sync is lost; events
//     that arrive meanwhile are applied after the dump.
//   - One reader goroutine routes results to waiting requests (large
//     results are decoded element by element as they are read; elements
//     of the wrong shape are dropped and counted, and a dropped entity or
//     device element marks that registry incomplete so the source fails
//     closed) and events to a bounded queue: state events coalesce by
//     entity id and reach the sink as one HandleStates batch per drain; a
//     backlog beyond 5,000 entities is dropped for a full get_states
//     resync, so a slow sink never blocks the reader. A registry event is
//     passed to Sink.RegistryChanged at once (the entity_id and
//     old_entity_id of an entity registry event; all entities for device
//     and area events), then all three registries are fetched again,
//     debounced and at most once every 5 s. A state_changed event with
//     new_state null is a removal.
//   - Keepalive: a WebSocket ping every 30 s; no frame or pong for 75 s
//     fails the connection. Messages are limited to 32 MiB.
//   - On any failure: Sink.SetConnected(false) (entities unavailable, last
//     values kept), reconnect with exponential backoff and jitter from 1 s
//     to 60 s (reset after a session that lasted a minute), and a full
//     resync on every reconnect. While the socket is down GET /api/states
//     is polled every 30 s (bounded read) and fed to Sink.SetStates;
//     Health.Via is then "rest": states are up to 30 s old and commands go
//     over REST. A poll that started before the socket came back is
//     discarded.
//   - CallService (ha.Caller) goes over the socket while it is up: there
//     HA reports a failed call as a structured error, classified by error
//     code and translation key only (invalid_code: wrong code;
//     code_arm_required: code required). Over REST the body is never read:
//     a 400 on alarm_disarm is KindRejected (HA answers every validation
//     error with 400, so a wrong code cannot be told apart), other 400s
//     and 500s are failures. Timeouts: 20 s for lock, cover,
//     alarm_control_panel and climate (HA's calls block until the device
//     answers), 5 s otherwise, within the caller's ctx. Never retried,
//     redirects never followed, TLS always verified (ca_file adds a
//     private CA), no proxy (an environment proxy would see an http://
//     URL's token in clear). An http:// URL is logged once as unencrypted
//     and reported in Health.PlainHTTP.
//   - Logs carry paths, statuses, kinds and counts. Request bodies (which
//     can hold an alarm code), HA's error text and the token are never
//     logged or put into errors.
//
// # For the wiring code
//
//   - c, err := haclient.New(haclient.Options{Config: cfg, Logger: log});
//     src, err := ha.New(cfg, registry, c); go c.Run(ctx, src). Construct
//     only when cfg.Enabled.
//   - Stop by cancelling ctx: Run returns nil once every goroutine it
//     started has exited. Run returns ErrAuthInvalid when the token is
//     rejected: log it as an error and do not restart until the config
//     changes. Run may be called once per Client.
//   - Health() gives Connected, Via, PlainHTTP, Dropped, AuthInvalid,
//     LastMessage, Reconnects and LastError (safe to log); the source adds
//     Live, LastEvent, Stats and ZigbeeIEEE.
//   - Pass Commander.Do a ctx of at least 20 s for locks, covers, alarm
//     panels and thermostats; CallService never waits longer than that.
//   - Run closes idle HTTP connections when it returns.
package haclient
