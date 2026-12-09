# Home Control

An operator's guide to home devices in Conduit: what the feature does, the
safety rules it enforces, and how to set it up with zigbee2mqtt, plain MQTT
topics and Home Assistant. The wire protocol and every edge case are in
[docs/rich-client.md, "Home devices"](../docs/rich-client.md#home-devices);
this guide links there instead of repeating it.

## What it is

With `home.enabled` the gateway keeps one registry of your home devices
(lights, switches, fans, covers, locks, alarm panels, thermostats, sensors,
Home Assistant scenes and scripts). The registry is filled by up to three
sources:

| Source | Config | Reads | Commands |
|---|---|---|---|
| zigbee2mqtt | `home.zigbee2mqtt` | the bridge's device list and device state topics | publishes to `<base>/<friendly name>/set` |
| Topic mappings | `home.mappings` | one exact MQTT topic per sensor | none: mapped sensors are read-only |
| Home Assistant | `home.home_assistant` | Home Assistant's WebSocket API | Home Assistant service calls |

What you get:

- **Live controls in rich clients.** A scene can hold `entity` nodes. A
  client shows each device's live state and the controls the safety policy
  allows. A tap goes straight to the device, without an agent turn.
- **Live readings.** A `metric`, `gauge` or `spark` can be bound to a device
  (`source`) and shows its current value; a spark also gets a short trend.
- **The `Home` tool.** The agent can list devices, read their state and,
  with your approval, operate them.

With `home.enabled` unset nothing is built and the gateway behaves as if the
feature did not exist.

## The safety model

### Tiers

Every controllable device has a tier. The tier decides how much ceremony a
command needs.

| Tier | Default domains | A tap in a client | Changeable |
|---|---|---|---|
| `direct` | `light`, `switch`, `fan`, `media_player` | acts at once | yes |
| `confirm` | `cover`, `climate`, `valve`, `scene`, `script` | the client asks "Open “Garage door” (cover.garage_door)?" first | yes |
| `locked` | `lock`, `alarm_control_panel` | read-only, unless the id is on `home.control.allow`; then it asks first | locks and alarm panels are always `locked` |

Rules that are code, not configuration:

- `lock` and `alarm_control_panel` are always `locked`. Listing them under
  another tier is a startup error.
- Sensors (`sensor`, `binary_sensor`) are never controllable and take no
  tier. Listing them is a startup error.
- `unlock` always asks first, and every command on a `confirm` or `locked`
  device asks first.
- Disarming an alarm always asks for its code. Five wrong codes in 10
  minutes lock that alarm's coded commands for 5 minutes.
- `scene` and `script` stay `confirm` unless you name them in a tier list or
  per entity. Replacing the `confirm` list does not make them `direct`.
- A domain no list names is `confirm` when its source can command it.

The confirmation text is written by the gateway from the device's registry
name and its id, never from the label on the tile, so a misleading label
cannot change what you approve. A confirmation is single use, bound to the
connection, the device, the action and the value, and expires after 60
seconds.

### What a tap can do, and what the agent can do

| | Tap in a rich client (owner) | Agent (`Home` tool) |
|---|---|---|
| `direct` device | acts at once | needs your approval (`YES <code>` in the chat), unless the turn is a live conversation and the device's MQTT topic is approval-exempt (zigbee2mqtt devices only) |
| `confirm` device | asks first, in the client | always needs your approval |
| `locked` device on `allow` | asks first, in the client | needs your approval; refused outright from a turn nobody can answer |
| `locked` device not on `allow` | read-only | refused |
| Scene or script (`run`) | per its tier (confirm by default) | always needs your approval, whatever the tier; refused outright from a turn nobody can answer |
| Disarm an alarm | asks for the code | never |
| Arm an alarm that needs a code | asks for the code | refused: arm it in the app |
| Turn without a person in it (cron, heartbeat, sub-agent, wake, automation token) | n/a | nothing is ever sent |

Only owner connections that declare the `entities` capability see device
names and states or can send commands. Every other connection gets
nothing. Tokens without an explicit role count as owner, so tag tokens with
`conduit token set-role <id> automation` when a client must not switch
devices. The gateway logs a warning when an untagged token declares
`entities`.

The tool policy table (`tool_policy`) is enforced on taps for classes
`home.<domain>.<action>` (for example `home.lock.unlock`) and
`home.mqtt.publish`, even while the rest of the policy is in shadow mode.
`deny` refuses both kinds of tap. `ask` refuses a tap on an `entity` node
(it has no turn to ask in) and turns a tap on an MQTT `action` button into
an ordinary agent turn. So a `tool_policy.default` of `ask` refuses every
entity tap. The gateway logs one warning at startup when the table refuses
any home class; the fix is `"home": "allow"` in `tool_policy.classes`. `allow` (the default) only lets
the tap reach the tiers; it does not skip a confirmation or a code.

### Why scenes and scripts confirm by default

A scene or script does whatever its author made it do. The gateway cannot
see inside it: a "Movie night" scene may also unlock the front door or open
the garage. So a tap asks first unless you deliberately make one `direct`,
and the agent always needs your approval to run one.

### What the agent can never change

`update_config` refuses `home.enabled`, everything under `home.control` and
everything under `home.home_assistant`, even with your approval. The agent
cannot add a lock to `allow`, make a garage door `direct`, or point Home
Assistant (and with it the token and every command) at another host. You
edit those keys in the config file yourself.

It can propose other changes through `update_config`, which you approve.
Two of them matter here: `mqtt.publish_allowed` and `mqtt.approval`. A
change that widens `mqtt.approval.exempt` is flagged `LOWERS HUMAN
APPROVAL` in the prompt. Read those prompts carefully: an exempt topic lets
the agent switch that device without asking in a live conversation.

## Prerequisites

| Need | For | Notes |
|---|---|---|
| `mqtt.enabled: true` and a reachable broker | zigbee2mqtt and mappings | Not needed for Home Assistant alone. The MQTT service is part of every build; the `with_mqtt` build tag only adds the `MQTT` tool |
| `mqtt.publish_allowed: true` | commands to zigbee2mqtt devices | Without it zigbee2mqtt entities are read-only and the `home` health check warns |
| A Home Assistant long-lived access token | the Home Assistant source | Create it in Home Assistant under your user profile, Security |
| A rich client that declares `entities` | taps and live tiles | A client build that predates entity nodes draws nothing for them (clients skip node types they do not know) |
| `surface.enabled: true` | **required** for any live state or control | State is pushed, and taps accepted, only for devices on a scene the client is shown (home tiles and the open session). Without the surface nothing is shown and every tap is `not_shown`. See [docs/rich-client.md](../docs/rich-client.md#connecting-a-client) |
| `"Canvas"` and `"Widget"` in `tools.enabled_tools` | **required** to get tiles drawn | The agent draws `entity` nodes with these tools; there is no other way to put a device on screen |
| `"Home"` in `tools.enabled_tools` | the agent listing or operating devices | Optional |

No build tag is needed for home devices, the Home Assistant source or the
`Home` tool.

## Enable it, step by step

1. Edit the config file. Turn on the surface, add `Canvas` and `Widget`
   to your existing `tools.enabled_tools` list, and start small: one
   source, read-only where you can.

   ```json
   "surface": {"enabled": true},
   "tools": {"enabled_tools": ["Canvas", "Widget"]},
   "home": {
     "enabled": true,
     "home_assistant": {
       "enabled": true,
       "url": "https://homeassistant.example.com:8123",
       "token": "${HA_TOKEN}",
       "read_only": true
     }
   }
   ```

2. Put the token in the secrets file named by `secrets_file`
   (`KEY=VALUE` lines), not in config.json:

   ```
   HA_TOKEN=<long-lived access token>
   ```

3. Approve the edit. The gateway refuses to start on a config you have not
   approved:

   ```bash
   conduit --config /path/to/config.json config accept
   ```

   It shows each changed key (secrets redacted), flags the
   security-sensitive ones, and refuses a config that does not load. Run it
   yourself in a terminal; it refuses to run from the agent's tools.

4. Restart the gateway (`conduit restart`, or your service manager). Home
   settings are read at startup only.

5. Check the `home` check of `GET /api/status` (owner token):

   ```bash
   curl -s -H "Authorization: Bearer $CONDUIT_TOKEN" \
     http://localhost:18789/api/status | jq '.checks[] | select(.name == "home")'
   ```

   ```json
   {"name": "home", "state": "ok", "detail": "42 entities, 40 available, 0 controllable; home assistant: connected via websocket, read-only, 42 taken, ..."}
   ```

   `ok` with your entity counts means the source is up. See
   [Health check](#health-check) for what `warn` and `crit` mean.

6. In a rich client, draw a tile with an `entity` node (see
   [Dashboards](#dashboards)). When states look right, remove `read_only`,
   accept the config again and restart.

Every config error under `home` fails at load with the key named, so a bad
setting stops the gateway at startup, never at the first tap.

## zigbee2mqtt

```json
"mqtt": {
  "enabled": true,
  "broker_url": "tcp://broker.example:1883",
  "topics": [],
  "publish_allowed": true
},
"home": {
  "enabled": true,
  "zigbee2mqtt": {"base_topic": "zigbee2mqtt"}
}
```

- The gateway subscribes to `<base_topic>/#` itself. You do not need to list
  it in `mqtt.topics`.
- These extra subscriptions are **feed-only**: the messages reach the home
  sources and nothing else. The `MQTT` tool, its buffer and the MQTT event
  rules see only what `mqtt.topics` subscribes to. List the base topic in
  `mqtt.topics` only if you also want the agent to read raw zigbee2mqtt
  traffic.
- Entity ids come from zigbee2mqtt friendly names. Renaming a device in
  zigbee2mqtt changes its id; tiles that name the old id then show it as
  unknown. Friendly names that cannot be used in a topic (wildcards,
  control characters, empty segments, `bridge` as the first segment, `set`,
  `get` or `availability` as the last) are skipped.
- From zigbee2mqtt the gateway derives lights, switches, fans (on/off only),
  covers, locks and sensors. Thermostats from zigbee2mqtt produce no entity
  yet.
- Device list cap: `max_devices_bytes` (default 0 = 8 MiB) bounds the
  retained `bridge/devices` message.
- After a restart or reconnect the broker replays retained messages, so the
  device list and last states come back.

Commands are published at `mqtt.qos` (raised to at least 1 so the broker
acknowledges), never retained, with a 3 second budget.

## Topic mappings

Mappings turn plain MQTT topics into read-only sensors, for devices that are
not in zigbee2mqtt or Home Assistant.

```json
"home": {
  "enabled": true,
  "mappings": [
    {"id": "sensor.water_flow", "name": "Water flow", "topic": "acme/water/state",
     "path": "flow", "unit": "L/min", "stale_after": "10m", "area": "Utility"},
    {"id": "binary_sensor.shed_door", "name": "Shed door", "topic": "acme/shed/door",
     "binary": {"on": "open", "off": "closed"}}
  ]
}
```

- `id` must be `sensor.*` or `binary_sensor.*`. A `binary_sensor` needs
  `binary` with two different values.
- `topic` is one exact topic (no `+` or `#`, at most 256 bytes). The
  gateway subscribes to it itself, feed-only.
- `path` is a dot path into a JSON payload (at most 8 segments of letters,
  digits, `_` and `-`); empty uses the whole payload.
- `stale_after` (a Go duration such as `10m`) marks the sensor unavailable
  when the topic goes quiet that long.
- At most 500 mappings; ids must be unique.

## Home Assistant

```json
"home": {
  "enabled": true,
  "home_assistant": {
    "enabled": true,
    "url": "https://homeassistant.example.com:8123",
    "token": "${HA_TOKEN}",
    "read_only": true
  }
}
```

**Write the URL literally.** The URL decides where the token and every
command are sent. config.json is protected from the agent's file tools
(only `update_config` changes it, and it refuses this key), but an
environment variable and the `secrets_file` are not: an agent with the
`Bash` tool can in principle rewrite the secrets file. `${HA_URL}` would be
expanded from them, so keep the URL itself in config.json. See
[Security](security.md#home-control).

**Token.** Put `${HA_TOKEN}` in config.json and the value in the
`secrets_file` (or the service environment; an existing environment
variable wins over the secrets file). The token is never written back to
the config file, logged, or shown by the gateway.

- An empty token is a fatal load error, for the server and for every CLI
  command that loads the config (for example `config accept`, `token`,
  `tui`, `chain`, `briefing`, `maintenance`). Keeping it in `secrets_file`
  means those commands find it too, whatever shell they run in.
- A token equal to `[redacted]` is refused: it means the config was
  written back from a redacted copy. Set the real token again.

**Start with `read_only: true`.** The source is then built without a
command path: you see every entity and its state, nothing can be switched.
Turn it off once ids and states look right.

**Use https.** An `http://` URL sends the token and every command
unencrypted; the gateway logs a warning at startup and the health check
warns. For a private CA, set `ca_file` to the PEM bundle. Certificates are
always verified, redirects are not followed and no proxy is used.

### What is taken

By default every entity of these domains: light, switch, fan, cover, lock,
climate, alarm_control_panel, binary_sensor, scene, script, sensor.
Narrow with `domains` and `exclude` (globs of `a-z 0-9 _ . *`, for example
`sensor.*_linkquality`). Skipped: disabled and hidden entities,
`entity_category: config` (and `diagnostic` unless `include_diagnostic`).
`max_entities` (default 2000, at most 4000) caps the count, taken in the
domain order above, then by id.

### Zigbee devices: one command path

With `zigbee: "zigbee2mqtt"` (the default), entities of devices Home
Assistant discovered from zigbee2mqtt are skipped, so the zigbee2mqtt source
stays their command path and no device appears twice. If you use Home
Assistant without the zigbee2mqtt source, set `zigbee: "home_assistant"`, or
those devices appear nowhere. `zigbee: "home_assistant"` together with
`home.zigbee2mqtt` is refused at startup.

### Connection and timeouts

- Commands need the WebSocket. While it is down the gateway polls
  `GET /api/states` every 30 seconds so tiles are not blind, but every Home
  Assistant entity is then read-only. Reconnects back off from 1 to 60
  seconds with a full resync.
- A token Home Assistant rejects stops the source for good (`crit` in the
  health check, one error in the log). Fix the token and restart: Home
  Assistant bans clients that keep failing.
- When Home Assistant reports that an entity or its device changed in its
  registry, that entity takes no commands until the registries are fetched
  again, normally within seconds. A command is also refused when its id now
  names a different physical device than the one it was checked against.

Home Assistant answers a service call for some devices only once the device
has acted. The gateway's budgets:

| Command | Budget |
|---|---|
| Lock, cover, alarm panel, thermostat | 20 s |
| Thermostat mode and temperature together (two service calls) | 40 s |
| Scene | 9 s |
| Any other Home Assistant command, scripts included | 5 s |
| zigbee2mqtt publish | 3 s |

A command that gets no answer in time is answered `unavailable` with
`"no_answer": true` and audited `timeout_unknown`: the device may have
acted. A client that knows the flag (the Aegis client does) shows "No
answer in time. It may still have gone through." instead of "Device
offline", which it shows for a plain `unavailable`. Nothing is retried.

## Locks and the alarm

Locks and alarm panels are read-only until you allow-list them:

```json
"home": {
  "control": {"allow": ["lock.front_door", "alarm_control_panel.house"]}
}
```

- Every lock, unlock, arm and disarm then asks for a confirmation in the
  client.
- `disarm` always asks for the alarm's code as well. The code is used for
  that one command; it is never logged, audited or stored.
- `arm` runs without a code unless the panel needs one (a Home Assistant
  panel with `code_arm_required`); then the client asks for it.
- After 5 wrong codes in 10 minutes the alarm's coded commands from the
  gateway are refused for 5 minutes. With an integration that reports a
  rejected code as an unstructured error, any failed disarm counts as wrong.
  The panel's own keypad and the Home Assistant app are not affected.
- The agent can never disarm, never supplies a code, and can lock, unlock or
  arm only with your approval in a live conversation.

**Recommendation:** require a code to arm on the panel itself (in Home
Assistant, `code_arm_required`). Then arming from a tile asks for the code
too, and the agent cannot arm at all.

## Scenes and scripts

Home Assistant scenes and scripts are entities with one action, `run`
(`scene.turn_on` or `script.turn_on` with the entity id only: no variables,
no transition). A scene's state is always `idle`; a script's is `running`
or `idle`. `last_run` says when it last ran, when known.

They are `confirm` by default. To make one scene run on a tap:

```json
"home": {
  "control": {
    "entities": {"scene.movie_night": {"tier": "direct"}}
  }
}
```

To make every script read-only unless allow-listed:

```json
"control": {
  "tiers": {"locked": ["lock", "alarm_control_panel", "script"]},
  "allow": ["script.goodnight"]
}
```

Only do the first for a scene you have checked touches nothing you would
want to confirm. The agent needs your approval to run a scene or script
whatever its tier.

`ok` on a run means Home Assistant accepted the call: a script has started
(not finished); a scene's states have been applied. There is no way to stop
a running script from a tile.

## The agent: the Home tool

Enable it with `"Home"` in `tools.enabled_tools`. It is registered only
with `home.enabled`. Actions: `list`, `get`, `act` and `describe`; see
[Tools Reference](tools-reference.md#home).

### Letting the agent switch some devices without asking

The agent's commands to `direct` zigbee2mqtt devices skip the approval
prompt only when all of these hold:

- the turn is a live conversation with you (not cron, a heartbeat, a
  sub-agent, a wake, an automation token, or a turn resumed after a
  restart);
- the device's command topic is exempt from MQTT approval, the same rule
  the `MQTT` tool follows.

Exempt exact topics, one per device:

```json
"mqtt": {
  "publish_allowed": true,
  "approval": {"exempt": ["zigbee2mqtt/desk_lamp/set"]}
}
```

- Entries are MQTT topic filters: `+` matches one level, `#` the rest.
  `*` is not a wildcard. Matching is exact and case-sensitive.
- A filter such as `zigbee2mqtt/+/set` exempts every device, locks and
  garage doors included, for the `MQTT` tool, which knows nothing about
  tiers. The Home tool still applies tiers (only `direct` devices take the
  shortcut), and a direct-publish button under the zigbee2mqtt base topic
  is still held to the device's tier by the publish guard.
- The exemption also lets the `MQTT` tool publish to that topic without
  asking, from any origin, cron included.
- Home Assistant entities have no MQTT topic, so every agent command to
  them needs your approval.

The approval prompt is written by the gateway from the device's name, id
and the validated value; numbers are rounded to what the prompt shows, so
what runs is exactly what you approved.

## Dashboards

A tile or canvas shows devices with `entity` nodes. The examples below are
scene JSON as the agent sends it to the `Canvas` or `Widget` tool; you can
also simply ask the agent for "a home tile with the kitchen lights".

A lights tile:

```json
{"type": "panel", "title": "Kitchen", "children": [
  {"type": "grid", "columns": 2, "children": [
    {"type": "entity", "entity": "light.kitchen_ceiling", "label": "Ceiling"},
    {"type": "entity", "entity": "switch.desk_lamp", "show": "toggle"}
  ]}
]}
```

`show` is `auto` (default), `toggle`, `slider`, `value` or `buttons`. An id
the gateway does not know is still a valid scene; it shows as unavailable.

A security tile (the lock and alarm need `control.allow` to be operable):

```json
{"type": "panel", "title": "Doors", "children": [
  {"type": "stack", "axis": "v", "children": [
    {"type": "entity", "entity": "lock.front_door"},
    {"type": "entity", "entity": "cover.garage_door"},
    {"type": "entity", "entity": "alarm_control_panel.house", "show": "buttons"},
    {"type": "entity", "entity": "scene.movie_night"}
  ]}
]}
```

Live readings with `source`:

```json
{"type": "grid", "columns": 3, "children": [
  {"type": "metric", "label": "Flow", "source": {"entity": "sensor.water_flow"}},
  {"type": "gauge", "label": "Hallway", "min": 10, "max": 30, "unit": "°C",
   "source": {"entity": "climate.hallway", "attribute": "temperature"}},
  {"type": "spark", "label": "Flow trend", "source": {"entity": "sensor.water_flow"}}
]}
```

- Only `metric`, `gauge` and `spark` take `source`. Without `attribute` the
  node shows the entity's state. A node bound to an attribute shows no unit
  unless the node sets `unit`.
- A `source` is display only: tapping it switches nothing. Only an `entity`
  node makes a device controllable.
- A spark bound to the state gets up to 120 recent numeric readings, kept
  in memory while the spark is shown. History starts when the spark first
  appears and is lost on restart.
- A home tile of entity nodes stays current by itself; it needs no
  `refresh_every`.

Prefer an `entity` node to an `action` node with an `mqtt` publish for any
device that has an entity id: the entity node shows state and goes through
the device's tier.

### Buttons that publish MQTT directly

An `action` node can carry a fixed publish, for a device with no entity id:

```json
{"type": "action", "action_id": "office_lamp", "label": "Lamp",
 "mqtt": {"topic": "acme/office/lamp/set", "payload": "{\"state\":\"TOGGLE\"}"}}
```

An owner's tap is published with no agent turn only when MQTT is enabled,
`mqtt.publish_allowed` is on, the topic is approval-exempt, and the tool
policy does not say `ask` for `home.mqtt.publish`. Otherwise the tap becomes
an ordinary agent turn, except that a policy `deny` refuses the tap
(`mqtt_refused`, no turn). Limits: 5 taps at once per topic (then 1 a second),
20 at once across all topics (then 5 a second). With a zigbee2mqtt source,
a direct publish under its base topic is refused unless every entity of the
device is `direct` and controllable and the payload sets only properties
those entities govern. Details:
[docs/rich-client.md](../docs/rich-client.md#actions-that-publish-mqtt-directly).

## Health check

`GET /api/status` (owner tokens) has a `home` check while home devices are
on. The detail holds counts only, never a device name or the Home Assistant
host.

| State | Cause |
|---|---|
| `crit` | MQTT broker disconnected (only when zigbee2mqtt or mappings are configured, or no Home Assistant source is enabled); the registry's dispatcher stopped; Home Assistant rejected the token; the Home Assistant source failed to start or its transport stopped; Home Assistant not connected 60 s after startup, or its WebSocket down for more than 60 s |
| `warn` | read-only because `mqtt.publish_allowed` is off (same condition); no zigbee2mqtt device list 60 s after startup; Home Assistant states from the REST fallback; a Home Assistant registry change waiting more than 30 s; Home Assistant registry elements dropped; Home Assistant URL is plain `http` |
| `ok` | everything else, including the first 60 s while waiting for the zigbee2mqtt device list |

`home_assistant.read_only` is shown in the detail but does not warn: you
chose it. See [Health Monitoring](health-monitoring.md#home-check).

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| Tile shows the device but no controls | `controllable: false`: a sensor; a lock or alarm not on `control.allow`; `mqtt.publish_allowed` off (zigbee2mqtt); `read_only` (Home Assistant); Home Assistant on the REST fallback | Check the `home` health detail; add the id to `allow`; turn on `publish_allowed`; remove `read_only`; fix the WebSocket |
| `entity_result` code `not_shown` | The device is not on an `entity` node of a scene this client shows now (home tiles and the client's active session). A `source` reference does not count | Put an `entity` node for it on a visible tile or the open session's canvas |
| `rate_limited` | Per device: 5 commands at once, then 60 a minute; all devices: 20 at once, then 300 a minute; per connection: 20 frames at once, then 5 a second, 10 confirmation requests at once, then 30 a minute, and 4 slow Home Assistant commands in flight; or the alarm code lockout | Wait. Raise `control.rate` if your use is legitimate (the other limits are fixed) |
| "No answer in time. It may still have gone through." (`entity_result` with `"no_answer": true`) | The device or Home Assistant did not answer within the budget (see the timeouts table). The outcome is unknown | Check the device's state before retrying. A slow lock or cover may still finish |
| "Device offline" (`unavailable` without `no_answer`) | The device is unknown or unavailable, the broker or Home Assistant WebSocket is down, a Home Assistant registry change is pending, or the gateway is restarting. The command did not go through as asked (one exception: a thermostat whose mode was set but whose temperature then failed) | Check the `home` health check and the device's own availability |
| State shows `unknown` | The device has not reported yet; the id is not in the registry (a typo, a renamed zigbee2mqtt device, an excluded or skipped Home Assistant entity) | Ask the agent to `list` devices, or read the Home Assistant skip counts in the health detail |
| Entity missing entirely | `domains` or `exclude` leaves it out; hidden, disabled or a config/diagnostic entity; over `max_entities`; Home Assistant registries were incomplete (fail closed) | Check the "skipped" counts in the `home` health detail and adjust |
| Zigbee device does not appear at all | Home Assistant only, with the default `zigbee: "zigbee2mqtt"`: devices discovered from zigbee2mqtt are skipped | Add `home.zigbee2mqtt`, or set `home_assistant.zigbee` to `home_assistant` |
| Zigbee device appears twice | Two sources report it under different ids: a mapping on its topic, or a device Home Assistant does not mark as zigbee2mqtt-discovered (identifier `zigbee2mqtt_<ieee>`) | Remove the mapping, or `exclude` the Home Assistant copy |
| `config accept` or startup fails with `home_assistant: token is empty` | `${HA_TOKEN}` is not set in the environment of that command | Put `HA_TOKEN=...` in the `secrets_file` so every command finds it |
| `home assistant rejected the access token (not retrying)` | Wrong, revoked or expired token (`auth_invalid`) | Create a new long-lived token, update the secret, restart |
| A client draws nothing where an entity node should be | The client build predates entity nodes, or did not declare `entities`, or the connection is not an owner token | Update the client; use an owner token |
| No tiles at all, or every tap answered `not_shown` | `surface.enabled` is off, or `Canvas`/`Widget` are not in `tools.enabled_tools`, so no scene holds the device | Turn on the surface, enable the tools, restart, and ask the agent to draw a tile |
| Taps on all entity controls refused with a message to ask the assistant | `tool_policy` answers `ask` for home classes (for example `default: ask`) | Add `"home": "allow"` to `tool_policy.classes` |

## Limits and known gaps

- Spark history is in memory only: after a restart every trend starts
  again from the current reading.
- Scenes and scripts: no stop, no variables, no transition.
- No automations: the gateway does not run rules on device state. Use the
  MQTT event rules or Home Assistant automations.
- Home Assistant commands need its WebSocket; the REST fallback is
  read-only.
- Nothing is queued or retried: a command while the broker or Home
  Assistant is down is answered `unavailable`.
- Commands, confirmations and device states are not persisted. Every
  decision is in the log and in the tool policy decision log
  (`<data_dir>/logs/policy-decisions.jsonl`, `conduit policy report`).
- zigbee2mqtt: fans are on/off only and thermostats produce no entity.
- The raw-publish guard covers one zigbee2mqtt instance, the one at
  `home.zigbee2mqtt.base_topic`.

## See also

- [docs/rich-client.md, "Home devices"](../docs/rich-client.md#home-devices): the wire contract, frames and every rule in detail
- [Configuration: home](configuration.md#home-devices)
- [MQTT Integration](mqtt.md)
- [Security: home control](security.md#home-control)
