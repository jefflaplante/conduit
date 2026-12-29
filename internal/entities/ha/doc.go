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
//     alarm_control_panel, binary_sensor, scene, script, sensor
//     (Config.Domains narrows).
//     Skipped: invalid ids, disabled or hidden entities, entity_category
//     config (and diagnostic unless include_diagnostic), exclude globs,
//     and, while zigbee2mqtt is the Zigbee command path (the default),
//     every entity of a device HA discovered from zigbee2mqtt (identifier
//     ("mqtt", "zigbee2mqtt_...")), so no Zigbee device appears twice.
//     The rest is sorted by domain (device domains, then binary sensors,
//     scenes, scripts, then sensors: the Domains order) and id and
//     cut at max_entities, so the same input takes the same entities.
//     Only states are cut (at 4 x max_entities); registry entries never
//     are (bound 100,000).
//   - Fail closed: when the transport dropped unreadable registry
//     elements (Registries.EntriesIncomplete/DevicesIncomplete), or the
//     entry bound was exceeded, an entity without an entry, or whose
//     device is missing, is not taken. While a registry change is pending,
//     a new entity without an entry is not taken.
//   - Registry changes: RegistryChanged marks the named ids (an
//     entity_registry_updated event's entity_id and old_entity_id; all
//     entities when it names none) and DeviceChanged marks one device's
//     entities (a device change can alter the Zigbee classification);
//     area changes mark nothing (they cannot change which device an
//     entity id names). Marked entities are not controllable and Execute
//     refuses them with unavailable until a SetRegistries whose Generation
//     was read after the mark is applied (the marks are cleared in the
//     same critical section that installs the new targets). HA fires the
//     registry event before the state changes of a rename, so once that
//     event has been received a swapped entity id is never commanded
//     under the old identity. A command that passed the checks before the
//     event arrived can still go out: that window is inherent
//     (milliseconds) and is not closed by a registry re-fetch. Stats reports PendingSince
//     and PendingStale (a mark older than 30 s: the refresh is not
//     landing).
//   - Commands need the WebSocket (SetConnected(true)): only it delivers
//     the registry events above. SetConnected(false) marks everything
//     pending, so states that keep arriving through the REST fallback are
//     shown (available) but read-only until a reconnect's registry fetch.
//   - Name: the registry name (a user's explicit rename), else the
//     friendly_name attribute (HA's composed name), else "<device> <original_name>"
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
//     present, the WebSocket up, and no registry change pending. Sensors never; nothing in
//     read-only mode (nil Caller).
//   - Commands become service calls (command.go). The alarm code is read
//     from entities.CodeFromContext only while the request body is built
//     (disarm requires it; arm sends it when present). Failures are
//     classified by *CallError Kind, never by text, and no error carries
//     Caller text. Transport failures and not found are unavailable. A
//     failed disarm that is not one of those or a rejected token is
//     entities.ErrWrongCode whatever HA said (KindWrongCode, KindRejected,
//     failed, code required, unknown), so an unrecognized rejection counts
//     toward the commander's wrong-code lockout. The trade-off: an alarm
//     integration that raises unstructured errors for other reasons can
//     lock the tile's disarm for 5 minutes after 5 such failures in 10
//     minutes; the panel's keypad and the Home Assistant app are not
//     affected. Elsewhere KindCodeRequired becomes entities.ErrCodeRequired.
//
// # Limits
//
//   - Alarm states outside the contract's (v1.2) list are shown as
//     pending. Climate modes other than the contract's five (dry,
//     fan_only, anything else) are shown as the state but never offered:
//     hvac_modes lists only the contract's modes the device has; hvac_mode
//     is a capability when at least two are settable. A mode with a
//     temperature is two calls (set_hvac_mode, then set_temperature): HA
//     passes set_temperature's hvac_mode to integrations unchecked and
//     some ignore it. If the second fails the internal error says "mode
//     changed, temperature not set".
//   - Locks reporting open/opening are shown as unlocked/unlocking.
//   - Scenes and scripts (home contract v1.5): a scene is always idle,
//     with HA's state (the last activation time) as last_run when it
//     parses; unknown (never activated) is still available. A script is
//     running (HA on) or idle (off), last_run from last_triggered. No
//     other HA attribute is kept (not a scene's member entities, not a
//     script's fields). run is scene.turn_on / script.turn_on with
//     entity_id alone, never variables or a transition; a running script
//     is still sent run (HA applies the script's own mode). ok means HA
//     accepted the call: script.turn_on returns once the script has
//     started, scene.turn_on once the scene's states are applied (hence
//     the scene's longer budget, timeouts.go).
//   - Automations (home contract v1.9) are on (enabled) or off, with
//     last_triggered and current (runs under way). turn_on and turn_off
//     enable and disable, run is automation.trigger with entity_id alone.
//     Their configuration is never kept (relations.go keeps ids only).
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
//     domains, 9 s for a scene (it waits for its member devices), 5 s for
//     the others, scripts included. CallClassOf/CallClass.Timeout is the
//     one table the gateway and haclient read.
//   - Every Set*/Handle*/RegistryChanged method returns an error meant
//     for a log line (mostly the registry refusing entities when full).
//   - Commands work only while the transport's WebSocket is up; during a
//     REST fallback the tiles are read-only (controllable false). Show
//     that, not an error.
//   - Health facts: Connected (the WebSocket is up), Live (a full state
//     dump arrived since the last disconnect), LastEvent, Stats (counts,
//     computed on call; PendingStale means registry changes have waited
//     over 30 s for a refresh and those entities take no commands: a
//     health check should surface it), PendingSince and ZigbeeIEEE (the
//     zigbee2mqtt devices HA knows, to compare with the zigbee2mqtt
//     source).
package ha
