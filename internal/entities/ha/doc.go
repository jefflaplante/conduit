// Package ha is the Home Assistant source for the entity registry: the
// model and every decision, behind transport interfaces. It is standard
// library only; internal/haclient is the transport.
//
// # Model
//
//   - The transport hands in HA's registries (SetRegistries), a full
//     state dump (SetStates: anything not in it is removed), batches of
//     state_changed events (HandleStates), registry changes as soon as HA
//     reports them (RegistryChanged) and whether it has a live data path
//     (SetConnected). Each state is normalized on arrival into the
//     contract's states and attributes (normalize.go); raw HA attributes
//     are never kept. unavailable, unknown and values a domain cannot show
//     keep the last good state and mark the entity unavailable.
//   - Taken domains: light, switch, fan, cover, lock, climate,
//     alarm_control_panel, sensor, binary_sensor (Config.Domains narrows).
//     Skipped: invalid ids, disabled or hidden entities, entity_category
//     config (and diagnostic unless include_diagnostic), exclude globs,
//     and, while zigbee2mqtt is the Zigbee command path (the default),
//     every entity of a device HA discovered from zigbee2mqtt (identifier
//     ("mqtt", "zigbee2mqtt_...")), so no Zigbee device appears twice.
//     The rest is sorted by domain (controllable domains first) and id and
//     cut at max_entities, so the same input takes the same entities.
//     Only states are cut (at 4 x max_entities); registry entries never
//     are (bound 100,000).
//   - Fail closed: when the transport dropped unreadable registry
//     elements (Registries.EntriesIncomplete/DevicesIncomplete), or the
//     entry bound was exceeded, an entity without an entry, or whose
//     device is missing, is not taken. While a registry change is pending,
//     a new entity without an entry is not taken.
//   - Registry changes: RegistryChanged marks the named ids (an
//     entity_registry_updated event's entity_id and old_entity_id), or all
//     entities, not controllable; Execute refuses them with unavailable
//     until a SetRegistries whose Generation was read after the change is
//     applied. HA fires the registry event before the state changes of a
//     rename, so a swapped entity id is never commanded under the old
//     identity.
//   - Name: the friendly_name attribute (HA's composed name, reflecting a
//     user rename), else the registry name, else "<device> <original_name>"
//     (HA keeps only the entity's own part, e.g. "Lock", in
//     original_name), else the entity id. Area: the entity's, else its
//     device's.
//   - Identity: "ha:<platform>:<unique id>" (HA keys entities by domain,
//     platform and unique id), hashed as "ha:sha256:..." when longer than
//     the registry's bound. An entity without a registry entry has
//     "ha:<entity id>"; HA cannot rename those from its UI, and a swap of
//     one cannot be detected.
//   - Controllable is the source's view (the registry's policy decides
//     tiers and the allow list): settable domains, when a Caller is
//     present, and no registry change pending. Sensors never; nothing in
//     read-only mode (nil Caller).
//   - Commands become service calls (command.go). The alarm code is read
//     from entities.CodeFromContext only while the request body is built
//     (disarm requires it; arm sends it when present). Failures are
//     classified by *CallError Kind, never by text, and no error carries
//     Caller text. Transport failures are unavailable. A failed disarm
//     that is not a transport failure or a rejected token is
//     entities.ErrWrongCode whatever HA said (KindWrongCode, KindRejected,
//     not found, failed, unknown), so an unrecognized rejection counts
//     toward the commander's wrong-code lockout. KindCodeRequired becomes
//     entities.ErrCodeRequired.
//
// # Limits
//
//   - Alarm states outside the contract's (v1.2) list are shown as
//     pending. Climate modes other than the contract's five (dry,
//     fan_only, anything else) are shown as the state but never offered:
//     hvac_modes lists only the contract's modes the device has; hvac_mode
//     is a capability when at least two are settable. A mode with a
//     temperature is one climate.set_temperature call.
//   - Locks reporting open/opening are shown as unlocked/unlocking.
//   - Sensor readings that look numeric must be plain finite decimals
//     (no NaN, Inf, 1e400, hex floats or digit separators) of magnitude at
//     most 1e12; others keep the last reading.
//   - zigbee "home_assistant" together with an enabled zigbee2mqtt source
//     shows every Zigbee device twice, under two ids (the ids are not
//     merged).
//
// # For the wiring code
//
//   - Build Config from the gateway config ("home_assistant" section, a
//     named field) and Validate it at load. Treat it as high risk: it
//     decides which devices can be switched. Never write the config file
//     back from Config's MarshalJSON (the token becomes the placeholder);
//     keep the raw text. Validate refuses a placeholder token.
//   - Construct the transport first, then the source with it as Caller:
//     c := haclient.New(...); src, err := ha.New(cfg, reg, c); then start
//     c.Run(ctx, src) on its own goroutine. ha.New registers the source.
//   - Commands to locks, covers, alarm panels and thermostats can take up
//     to 20 s in HA: pass Commander.Do a ctx of at least 20 s for these
//     domains (5 s is enough for the others).
//   - Every Set*/Handle*/RegistryChanged method returns an error meant
//     for a log line (mostly the registry refusing entities when full).
//   - Health facts: Connected (the transport's view), Live (a full state
//     dump arrived since the last disconnect), LastEvent, Stats (counts,
//     computed on call) and ZigbeeIEEE (the zigbee2mqtt devices HA knows,
//     to compare with the zigbee2mqtt source).
package ha
