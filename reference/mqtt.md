# MQTT Integration

Conduit can subscribe to an MQTT broker to ingest device events from home automation systems like zigbee2mqtt and Home Assistant. This makes real-time sensor data (temperature, motion, light states, battery levels) available to the AI agent via a tool, and enables automated monitoring through the heartbeat system.

## Overview

```
MQTT Broker (zigbee2mqtt, Home Assistant)
        │
        ▼
┌─────────────────┐
│  mqtt.Service    │  ← long-lived subscriber, auto-reconnects
│  (internal/mqtt) │
└────────┬────────┘
         │ per-message callback
         ▼
┌─────────────────┐
│  EventBuffer     │  ← per-topic ring buffers, pruned by age
│  (in-memory)     │
└────────┬────────┘
         │ queried via MQTTService interface
         ▼
┌─────────────────┐     ┌──────────────────┐
│  MQTT Tool       │     │  HEARTBEAT.md     │
│  (AI agent use)  │     │  (periodic check) │
│  status/recent/  │     │  "check temps,    │
│  history/topics/ │     │   alert if..."    │
│  publish         │     └──────────────────┘
└─────────────────┘
```

MQTT is **not a channel adapter** — it's pub/sub, not conversational. The integration is an event ingest system: Conduit subscribes, buffers events in memory, and exposes them to the AI via the `MQTT` tool.

## Configuration

Add an `mqtt` section to your config JSON:

```json
{
  "mqtt": {
    "enabled": true,
    "broker_url": "tcp://192.168.1.10:1883",
    "client_id": "conduit",
    "username": "${MQTT_USERNAME}",
    "password": "${MQTT_PASSWORD}",
    "topics": ["zigbee2mqtt/#"],
    "qos": 0,
    "buffer_max_age_seconds": 3600,
    "buffer_max_events": 1000,
    "buffer_max_topics": 500,
    "publish_allowed": false
  }
}
```

### Fields

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `false` | Enable MQTT event ingest |
| `broker_url` | string | **required** | Broker address: `tcp://host:1883` or `ssl://host:8883` |
| `client_id` | string | unique `conduit-<host>-<random>` per process | MQTT client ID (must be unique per instance) |
| `username` | string | `""` | Broker username (supports `${ENV_VAR}`) |
| `password` | string | `""` | Broker password (supports `${ENV_VAR}`) |
| `topics` | string[] | **required** | Topic subscriptions (wildcards OK: `#`, `+`) |
| `qos` | int | `0` | QoS level for subscriptions (0, 1, or 2) |
| `buffer_max_age_seconds` | int | `3600` | Max age of buffered events before pruning |
| `buffer_max_events` | int | `1000` | Max events per topic (ring buffer) |
| `buffer_max_topics` | int | `500` | Max number of tracked topics |
| `publish_allowed` | bool | `false` | Allow the AI to publish MQTT messages |
| `tls` | object | `null` | Optional TLS configuration (see below) |

### TLS Configuration

```json
{
  "mqtt": {
    "broker_url": "ssl://192.168.1.10:8883",
    "tls": {
      "ca_cert": "/path/to/ca.pem",
      "client_cert": "/path/to/client.pem",
      "client_key": "/path/to/client.key",
      "insecure": false
    }
  }
}
```

### Environment Variables

| Variable | Description |
|----------|-------------|
| `MQTT_USERNAME` | Broker username |
| `MQTT_PASSWORD` | Broker password |

## MQTT Tool

The `MQTT` tool is compiled in with the `with_mqtt` build tag (`make build TOOLS=mqtt`, `make build-full`, or the `full` and `iot` container images) and registered when MQTT is enabled. The MQTT service itself (ingest, event rules, home devices, direct-publish buttons) is part of every build; only the tool needs the tag. It uses action-based dispatch with five actions.

### status

Connection info and event counts.

```json
{"action": "status"}
```

Returns:
```json
{
  "connected": true,
  "broker_url": "tcp://192.168.1.10:1883",
  "subscribed_topics": ["zigbee2mqtt/#"],
  "active_topics": 42,
  "total_events": 12847,
  "publish_allowed": false
}
```

### topics

List all active topics with last value and event count.

```json
{"action": "topics"}
```

Returns:
```json
{
  "topics": [
    {
      "topic": "zigbee2mqtt/Living Room Sensor",
      "event_count": 156,
      "last_event": "2026-03-19T10:30:00Z",
      "last_value": {"temperature": 22.1, "humidity": 45, "battery": 87}
    }
  ]
}
```

### recent

Recent events across all topics, optionally filtered by glob pattern.

| Parameter | Type | Default | Description |
|-----------|------|---------|-------------|
| `limit` | int | 20 | Max events (capped at 100) |
| `topic_pattern` | string | — | Glob filter (e.g. `zigbee2mqtt/*`) |

```json
{"action": "recent", "limit": 10}
{"action": "recent", "topic_pattern": "zigbee2mqtt/*", "limit": 5}
```

### history

Event history for a specific topic.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `topic` | string | Yes | Exact topic path |
| `limit` | int | No | Max events (default 20, max 100) |

```json
{"action": "history", "topic": "zigbee2mqtt/Living Room Sensor", "limit": 10}
```

### publish

Publish a message to a topic. **Gated by `publish_allowed` config** (default `false`).

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `topic` | string | Yes | Target topic |
| `payload` | string | Yes | JSON payload |
| `qos` | int | No | QoS level (default 0; every publish is sent at QoS 1 or more so the broker acknowledges it) |
| `retained` | bool | No | Retain message (default false) |

```json
{"action": "publish", "topic": "zigbee2mqtt/Light/set", "payload": "{\"state\":\"ON\"}"}
```

Returns an error if `publish_allowed` is `false`. Otherwise the publish needs
the owner's `YES <code>` approval in the originating chat (non-interactive
turns fail closed) unless `mqtt.approval.required` is `false` or the topic
matches an `mqtt.approval.exempt` filter:

```json
{"mqtt": {"publish_allowed": true, "approval": {"exempt": ["zigbee2mqtt/lights/#"]}}}
```

Here lights publish directly (from any origin, cron included) and every other
topic still asks. `update_config` can change the `approval` block only with
the owner's approval, and flags a change that asks less often.

## zigbee2mqtt Topic Patterns

Common topic patterns when using zigbee2mqtt:

| Pattern | Description |
|---------|-------------|
| `zigbee2mqtt/<device_name>` | Device state reports (temperature, humidity, battery, etc.) |
| `zigbee2mqtt/bridge/state` | Bridge online/offline status |
| `zigbee2mqtt/bridge/devices` | Full device list |
| `zigbee2mqtt/bridge/groups` | Group definitions |
| `zigbee2mqtt/bridge/logging` | Bridge log messages |
| `zigbee2mqtt/<device>/set` | Command topic for controlling devices |
| `zigbee2mqtt/<device>/get` | Request current state from a device |

### Example Device Payloads

**Temperature/humidity sensor:**
```json
{
  "temperature": 22.1,
  "humidity": 45,
  "battery": 87,
  "linkquality": 156,
  "voltage": 2985
}
```

**Contact sensor:**
```json
{
  "contact": true,
  "battery": 100,
  "linkquality": 112
}
```

**Motion sensor:**
```json
{
  "occupancy": true,
  "illuminance_lux": 42,
  "battery": 95
}
```

**Smart plug:**
```json
{
  "state": "ON",
  "power": 45.2,
  "energy": 12.34,
  "current": 0.19,
  "voltage": 238.1
}
```

## Home Devices and MQTT

With `home.enabled` the gateway builds a registry of home devices (see
[Home Control](home.md)). Two of its sources read MQTT: zigbee2mqtt
(`home.zigbee2mqtt`) and topic mappings (`home.mappings`). They use the same
MQTT connection as the `MQTT` tool. Home Assistant (`home.home_assistant`)
does not use MQTT.

### Feed-only subscriptions

The gateway subscribes to `<base_topic>/#` and to every mapping topic
itself, even when `mqtt.topics` does not list them. A filter `mqtt.topics`
already covers (for example `#`) is not subscribed twice. A shared
subscription in `mqtt.topics` (`$share/<group>/...`, EMQX's `$queue/...`)
counts as its filter without the prefix.

These extra subscriptions are **feed-only**. A message that only they match
goes to the home device sources and nowhere else:

| Consumer | Sees feed-only messages |
|---|---|
| Home device sources (zigbee2mqtt, mappings) | yes |
| `MQTT` tool (`status`, `topics`, `recent`, `history`), event buffer, retained store, device list | no |
| MQTT event rules (`mqtt.events`), even a rule on `#` | no |
| `status.subscribed_topics` | no: it lists `mqtt.topics` only |

So zigbee2mqtt traffic cannot fill `buffer_max_topics`, and neither the
agent nor a rule sees it unless you add it to `mqtt.topics`. A message that
`mqtt.topics` also matches is handled exactly as before and reaches the home
sources once too.

When an owner filter only partly overlaps a feed filter (owner
`zigbee2mqtt/+/availability`, feed `zigbee2mqtt/#`), a broker may deliver
a matching message once per subscription (MQTT 3.1.1 allows it). The `MQTT`
tool and the event rules then see it twice, as with two overlapping filters
of your own. Subscribe to the whole base topic, or to nothing under it, to
avoid that.

### Commands to devices

Commands to zigbee2mqtt entities are published to
`<base_topic>/<friendly name>/set` through this connection. They need
`mqtt.publish_allowed: true`; without it those entities are read-only. They
use `mqtt.qos` (raised to at least 1), are never retained, and are not
retried. `mqtt.approval` does not apply to the owner's taps on entity
controls (the home tiers do), but it does decide when the agent's `Home`
tool may skip the approval prompt for a `direct` device.

### Direct publish from action nodes

A rich-client `action` node may carry a fixed publish:

```json
{"type": "action", "action_id": "office_lamp", "label": "Lamp",
 "mqtt": {"topic": "acme/office/lamp/set", "payload": "{\"state\":\"TOGGLE\"}"}}
```

An owner's tap on it is published straight to the broker, with no agent
turn and nothing in the transcript, when all of these hold:

- every visible node with that `action_id` carries the same `mqtt`;
- MQTT is enabled (no build tag needed);
- `mqtt.publish_allowed` is true and the topic is exempt from approval
  (`mqtt.approval.required` false, or an `approval.exempt` filter matches);
- `tool_policy` does not answer `ask` for class `home.mqtt.publish`
  (`deny` refuses the tap).

Otherwise the tap is an ordinary agent turn and the model publishes through
the `MQTT` tool, where approval applies. A direct publish uses `mqtt.qos`
(at least 1), is never retained, and gets 3 seconds for the broker's
acknowledgement. Limits: 5 taps at once per topic, then 1 a second; 20 at
once across all topics, then 5 a second. Nothing is queued or retried.
Answers are a `surface_ack` frame, or an `error_response` with code
`mqtt_unavailable`, `mqtt_refused`, `rate_limited` or `mqtt_failed`. Every
direct publish is logged (never the payload) and recorded in the tool
policy decision log as `home.mqtt.publish`, origin `tap`. Details:
[docs/rich-client.md](../docs/rich-client.md#actions-that-publish-mqtt-directly).

Exempt exact topics, one per device command. An exempt filter such as
`zigbee2mqtt/+/set` also lets the `MQTT` tool publish there without asking,
from any origin, locks and garage doors included.

### Raw-publish guard on entity topics

With a zigbee2mqtt source configured, a direct publish under its base topic
is refused (`mqtt_refused`) unless it is a plain device command the entity
policy would allow on a tap anyway:

- the topic is `<base>/<friendly name>/set` (a JSON object payload) or
  `<base>/<friendly name>/set/<property>`;
- the device is in the current device list, every entity derived from it is
  in the registry and `direct`, at least one is commandable, and all
  commandable ones are controllable;
- the payload sets only properties those entities govern (`state`,
  `brightness`, `color_temp`, `position`, ...) or `transition`.

Bridge requests (`<base>/bridge/...`), `/get`, state and availability
topics, unknown devices, and everything before the first device list are
refused. The guard covers the one instance at `home.zigbee2mqtt.base_topic`;
topics outside it are left to the approval exemption. It applies to the
direct-publish path only: the `MQTT` tool's own publishes are governed by
`publish_allowed` and approval as before.

## Heartbeat Integration

The most powerful use of MQTT data is through the [Agent Heartbeat](agent-heartbeat.md) system. Add monitoring tasks to your `HEARTBEAT.md`:

```markdown
## MQTT Monitoring

- Check all temperature sensors. Alert if any room is below 15°C or above 30°C.
- Check battery levels on all zigbee devices. Warn if any are below 20%.
- Check if the front door contact sensor has been open for more than 10 minutes.
- Report if any device hasn't reported in the last hour (may be offline).
```

During each heartbeat cycle, the AI reads these tasks, uses the MQTT tool to check sensor data, and sends alerts through configured channels (Telegram, etc.) if anything needs attention.

## Event Buffer

Events are stored in memory only — they do not survive restarts. This is intentional:

- zigbee2mqtt devices report frequently (every few seconds to minutes)
- Persistent storage would grow quickly and isn't needed for real-time awareness
- Historical data should be handled by dedicated systems (InfluxDB, Home Assistant recorder)

### Buffer Behavior

- **Per-topic ring buffers**: Each topic gets its own ring buffer of `buffer_max_events` capacity
- **Age-based pruning**: Events older than `buffer_max_age_seconds` are removed every 60 seconds
- **Topic cap**: If `buffer_max_topics` is reached, new topics are dropped (existing topics still receive events)
- **Total events counter**: Monotonically increasing, counts all events ever received

## Architecture

### Package Layout

```
internal/mqtt/
├── client.go           # Paho MQTT client wrapper with auto-reconnect
├── event_buffer.go     # Per-topic ring buffers with age-based pruning
├── service.go          # Owns client + buffer, provides query API
├── adapter.go          # Bridges internal types to tool-layer interface
├── subscriptions.go    # Feed-only subscriptions for the home device sources
├── errors.go           # Sentinel errors
└── event_buffer_test.go

internal/tools/mqtt/
├── tool.go             # MQTT tool with action dispatch
└── tool_test.go
```

### Connection Management

The MQTT client uses `paho.mqtt.golang` with:
- Auto-reconnect with exponential backoff (up to 2 minutes)
- Connect retry on initial connection failure
- 60-second keepalive with 10-second ping timeout
- Automatic re-subscription to all topics on reconnect

### Safety

- **Publish is off by default**: `publish_allowed` must be explicitly set to `true`
- **Publish needs approval by default**: `approval.required` defaults to `true`; exempt topics with `approval.exempt`
- **Feed-only home subscriptions**: topics the home device sources subscribe to on their own are not visible to the `MQTT` tool or event rules
- **No persistent state**: Buffer is in-memory only, no database writes
- **No channel adapter**: MQTT does not create conversational sessions
- **Credentials via env vars**: Username/password support `${ENV_VAR}` expansion

## Troubleshooting

### Connection Issues

Check the Conduit logs for `[MQTT]` prefixed messages:
```
[MQTT] Connected to tcp://192.168.1.10:1883
[MQTT] Subscribed to zigbee2mqtt/# (QoS 0)
[MQTT] Connection lost: EOF
[MQTT] Reconnecting to tcp://192.168.1.10:1883...
```

### No Events Appearing

1. Verify the broker is reachable: `mosquitto_sub -h 192.168.1.10 -t "zigbee2mqtt/#" -v`
2. Check topic subscriptions match what you expect
3. Use `MQTT(action="status")` to confirm connection state
4. Use `MQTT(action="topics")` to see which topics have received data

### High Memory Usage

Reduce buffer sizes:
```json
{
  "mqtt": {
    "buffer_max_events": 100,
    "buffer_max_topics": 100,
    "buffer_max_age_seconds": 600
  }
}
```
