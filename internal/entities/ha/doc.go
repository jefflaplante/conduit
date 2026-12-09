// Package ha is the Home Assistant source for the entity registry: the
// model and every decision, behind transport interfaces. It is standard
// library only; internal/haclient is the transport (WebSocket for state,
// HTTP or WebSocket for service calls).
//
// # Model
//
//   - The transport hands in HA's registries (SetRegistries), a full
//     state dump (SetStates: anything not in it is removed), single
//     state_changed events (HandleState) and whether it has a live data
//     path (SetConnected). Each state is normalized on arrival into the
//     contract's states and attributes (see normalize.go); raw HA
//     attributes are never kept. unavailable, unknown and values a domain
//     cannot show keep the last good state and mark the entity
//     unavailable.
//   - Taken domains: light, switch, fan, cover, lock, climate,
//     alarm_control_panel, sensor, binary_sensor (Config.Domains narrows).
//     Skipped: invalid ids, disabled or hidden entities, entity_category
//     config (and diagnostic unless include_diagnostic), exclude globs,
//     and, while zigbee2mqtt is the Zigbee command path (the default),
//     every entity of a device HA discovered from zigbee2mqtt (identifier
//     ("mqtt", "zigbee2mqtt_...")), so no Zigbee device appears twice.
//     The rest is sorted by domain (controllable domains first) and id and
//     cut at max_entities, so the same input takes the same entities.
//     Stats counts each reason.
//   - Name: registry name, else original_name, else friendly_name. Area:
//     the entity's, else its device's. Identity: "ha:" + the registry
//     unique id (stable across renames), else "ha:" + entity id; Execute
//     refuses with unavailable when the id now belongs to another
//     identity.
//   - Controllable is the source's view (the registry's policy decides
//     tiers and the allow list): settable domains, when a Caller is
//     present. Sensors never; nothing in read-only mode (nil Caller).
//   - Commands become service calls (see compile in command.go). The
//     alarm code is read from entities.CodeFromContext only while the
//     disarm request body is built. Caller errors are classified by
//     *CallError Kind, never by text, and no error carries Caller text.
//
// # Limits
//
//   - Arming a panel whose code_arm_required is true is refused as
//     invalid: the v1 contract sends no code with arm.
//   - Climate modes outside the contract's five (dry, fan_only) are shown
//     as the state but never offered: hvac_modes lists only the
//     contract's modes the device has. hvac_mode is a capability when at
//     least two are settable. climate turn_off works when called directly
//     but the commander refuses it (climate has no on_off capability);
//     clients set hvac_mode off.
//   - Locks reporting open/opening are shown as unlocked/unlocking.
//   - zigbee "home_assistant" together with an enabled zigbee2mqtt source
//     shows every Zigbee device twice, under two ids (the ids are not
//     merged).
//   - Up to 4 x max_entities states are tracked; the rest of a larger
//     install is dropped (Stats.Untracked).
//
// # For the wiring code
//
//   - Build Config from the gateway config ("home_assistant" section, a
//     named field) and Validate it at load. Treat it as high risk: it
//     decides which devices can be switched.
//   - Construct the transport first, then the source with it as Caller:
//     c := haclient.New(...); src, err := ha.New(cfg, reg, c); then start
//     c.Run(ctx, src) on its own goroutine. ha.New registers the source.
//   - Every Set*/HandleState method returns an error meant for a log line
//     (mostly the registry refusing entities when it is full).
//   - Health facts: Connected (the transport's view), Live (a full state
//     dump arrived since the last disconnect), LastEvent, Stats (counts
//     only) and ZigbeeIEEE (the zigbee2mqtt devices HA knows, to compare
//     with the zigbee2mqtt source).
package ha
