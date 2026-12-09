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
//     results are decoded element by element as they are read) and events
//     to a bounded queue: state events coalesce by entity id, and a backlog
//     beyond 5,000 entities is dropped for a full get_states resync, so a
//     slow sink never blocks the reader. Registry events trigger a refresh
//     of all three registries, debounced and at most once every 5 s. A
//     state_changed event with new_state null is a removal.
//   - Keepalive: a WebSocket ping every 30 s; no frame or pong for 75 s
//     fails the connection. Messages are limited to 32 MiB.
//   - On any failure: Sink.SetConnected(false) (entities unavailable, last
//     values kept), reconnect with exponential backoff and jitter from 1 s
//     to 60 s (reset after a session that lasted a minute), and a full
//     resync on every reconnect. While the socket is down GET /api/states
//     is polled every 30 s (bounded read) and fed to Sink.SetStates; a poll
//     that started before the socket came back is discarded.
//   - CallService (ha.Caller) goes over the socket while it is up, because
//     there HA reports a failed call as a structured error: that is how a
//     rejected alarm code is recognized (see mentionsWrongCode). Otherwise
//     it is POST {url}/api/services/{domain}/{service}. 5 s timeout, never
//     retried, redirects never followed, TLS always verified (ca_file adds
//     a private CA). Failures are *ha.CallError with a kind and status only.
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
//   - Health() gives Connected, AuthInvalid, LastMessage, Reconnects and
//     LastError (safe to log); the source adds Live, LastEvent, Stats and
//     ZigbeeIEEE.
package haclient
