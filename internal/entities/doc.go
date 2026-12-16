// Package entities is the gateway's model of home devices: one registry of
// normalized entities (lights, switches, covers, locks, sensors, ...), the
// sources that fill it, the safety policy that decides what may be
// controlled and how, and the commander that turns a client tap or an
// agent request into a device command. It is standard library only and
// knows nothing about MQTT clients, HTTP or the gateway: transports are
// injected interfaces.
//
// # Model
//
//   - Entity is the normalized view a client sees. Its JSON is exactly one
//     entry of the wire contract's entity_state message. Entity.Identity
//     names the physical device behind the id; it is never sent.
//   - Registry stores entities by id, bounds and cleans everything a
//     source supplies (broker data is untrusted: names lose control and
//     format characters, line and paragraph separators become spaces),
//     computes Tier and
//     Controllable from the Policy, and delivers real changes only to
//     subscribers.
//   - Source owns entities and carries their commands. Z2M derives
//     entities from zigbee2mqtt's bridge/devices and state topics and
//     compiles commands into <base>/<name>/set messages sent through a
//     Publisher. Through the same Publisher it asks mains devices whose
//     state it does not know yet for it, once each (<base>/<name>/get,
//     z2m_ask.go). Mappings turns configured plain MQTT topics into read-only
//     sensors. A Home Assistant source can be added beside them: it holds
//     its own service-call client and implements Execute. When two sources
//     report the same id, the higher registered priority wins.
//   - Policy assigns every entity a Tier (direct, confirm, locked) from the
//     "control" config. Some rules are code, not config: lock and
//     alarm_control_panel are always locked, locked entities are only
//     controllable when allow-listed, sensors are never controllable,
//     unlock and every confirm/locked command need a confirmation, and
//     disarm always needs a code and is never available to the agent;
//     scene and script take only run (no value) and are confirm unless a
//     tier list or an entity override names them (confirmByDefault), even
//     when the owner replaces the default confirm list. An
//     arm the source refuses with ErrCodeRequired asks a tap for the code
//     (command_code.go) and is refused to the agent. Wrong codes (disarm
//     or arm) share one per-entity lockout of coded commands.
//   - Commander.Do is the single entry point for commands; see its doc for
//     the order of checks. Confirmation tokens are single use, expire after
//     60 s and are bound to the connection, the entity's Identity, the
//     action and the value. Confirmation prompts and Describe quote the
//     registry name and always name the id. Errors sent to clients are
//     generic per code. Every decision goes to an audit callback without
//     values.
//
// # Limits and behaviour worth knowing
//
//   - Fans are on/off only (no percentage from zigbee2mqtt yet).
//     zigbee2mqtt climate exposes produce no entity yet.
//   - Entity ids come from zigbee2mqtt friendly names, so renaming a device
//     in zigbee2mqtt changes its entity id (state carries over; scenes
//     that name the old id show it as unknown). Ids are otherwise stable:
//     collision suffixes do not move when other devices come and go.
//   - Friendly names that cannot be used in an MQTT topic (wildcards,
//     control characters, empty segments, a "bridge" first segment, a
//     "set"/"get"/"availability" last segment) are skipped with an error.
//   - Rate limits, token expiry and the wrong-code lockout use the injected
//     clock. If the wall clock jumps backwards, buckets do not refill and
//     tokens live longer until it catches up; nothing is granted early.
//   - There is one dispatcher goroutine for all subscribers. A subscriber
//     cancelled while a change is being delivered may receive that one
//     change. A subscriber that blocks forever blocks every other
//     subscriber, and the dispatcher never exits (Registry.Done never
//     closes).
//
// # For the wiring code
//
//   - Create one Registry (with the Policy built from the "control" config
//     by NewPolicy; on a config change call SetPolicy). On shutdown call
//     Close, which never waits; to wait for the dispatcher goroutine to
//     exit, then receive from Done (never inside a subscriber). Treat control.* config keys as high risk: they decide what
//     the agent and clients may switch.
//   - Create the sources with NewZ2M and NewMappings (they register
//     themselves). Subscribe the MQTT client to Z2M.Subscription() and
//     Mappings.Topics(), and call HandleMessage from the MQTT callback; it
//     is cheap, never blocks on subscribers, and its error is for a log
//     line. Start Mappings.Run(ctx) on its own goroutine for stale_after.
//   - The Publisher must publish with retain=false and honour the ctx.
//   - Call Commander.Do from the WebSocket handler (OriginTap, with the
//     connection key and the client's shown-set) or the agent tool
//     (OriginAgent, after the approval gate). For the agent, Prepare
//     validates and freezes the command first (toggle resolved, the
//     approval text, the device's Identity); pass its Command and Identity
//     to Do so an approval never reaches a device that took over the id,
//     and the turn in Request.Caller for the audit.
//   - Z2M.CheckRawPublish decides whether a raw MQTT publish (topic and
//     payload) may go out under the base topic: only a direct device's
//     set topic, setting only the properties its entities govern; it
//     fails closed and returns a *RawPublishError with a typed reason.
//     Z2M.ClassifyTopic is the lookup behind it.
//     Do publishes synchronously, so pass a ctx with a timeout (a few
//     seconds). Send Result.Error to clients, log Result.Internal.
//   - Subscribe to send entity_state. The callback gets a Change: a delta
//     (merge by id; a removed entity arrives as its placeholder, state
//     "unknown" and unavailable) or, when changes piled up beyond twice
//     MaxEntities while a delivery was pending, a resync holding the whole
//     registry (drop anything not in it, then recompute what each client
//     is shown and send it a snapshot). Subscribers run on the single
//     dispatcher goroutine and may call back into the registry and the
//     commander, Close included, but must hand off to per-connection send
//     queues without blocking. Report OnSubscriberPanic in the log.
//   - Commander.Do reads Request.Code only for a tap's disarm and arm.
//   - Call Commander.ForgetConn when a connection closes; its tokens
//     can never be used again.
package entities
