// Package entities is the gateway's model of home devices: one registry of
// normalized entities (lights, switches, covers, locks, sensors, ...), the
// sources that fill it, the safety policy that decides what may be
// controlled and how, and the commander that turns a client tap or an
// agent request into a device command. It is standard library only and
// knows nothing about MQTT clients, HTTP or the gateway: transports are
// injected interfaces.
//
// The pieces:
//
//   - Entity is the normalized view a client sees. Its JSON is exactly one
//     entry of the wire contract's entity_state message (ids like
//     light.kitchen_ceiling, state "on"/"off", brightness 0-100, ...).
//   - Registry stores entities by id, bounds everything a source supplies
//     (broker data is untrusted), computes Tier and Controllable from the
//     Policy, and notifies subscribers of real changes only.
//   - Source owns entities and carries their commands. Z2M derives
//     entities from zigbee2mqtt's bridge/devices and state topics and
//     compiles commands into <base>/<name>/set messages sent through a
//     Publisher. Mappings turns configured plain MQTT topics into read-only
//     sensors. A Home Assistant source can be added beside them: it holds
//     its own service-call client and implements Execute. When two sources
//     report the same id, the higher registered priority wins.
//   - Policy assigns every entity a Tier (direct, confirm, locked) from the
//     "control" config. Some rules are code, not config: lock and
//     alarm_control_panel are always locked, locked entities are only
//     controllable when allow-listed, sensors are never controllable,
//     unlock and every confirm/locked command need a confirmation, and
//     disarm always needs a code.
//   - Commander.Do is the single entry point for commands. For a client
//     tap it checks, in order: availability, that the entity is shown to
//     that client, controllability, the action and value, rate limits, and
//     then the two-step confirmation with single-use tokens bound to the
//     connection, entity, action and value. For the agent the caller's
//     approval gate replaces the confirmation step (Describe writes its
//     prompt). Every decision goes to an audit callback without values.
//
// Concurrency: all exported types are safe for concurrent use. Subscribers
// are called synchronously, without the registry lock, in change order;
// they must not call back into Registry.Apply, Registry.SetPolicy or a
// source's HandleMessage.
package entities
