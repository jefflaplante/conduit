# HTTP API & WebSocket Protocol

Reference for the Conduit Gateway HTTP endpoints and WebSocket protocol.

## HTTP Endpoints

| Endpoint | Method | Auth | Description |
|----------|--------|------|-------------|
| `/health` | GET | No | Health check |
| `/metrics` | GET | Yes | Gateway metrics and session stats |
| `/diagnostics` | GET | Yes | Real-time diagnostic events |
| `/ws` | WebSocket | Yes | Real-time WebSocket API |
| `/api/channels/status` | GET | Yes | Channel adapter status |
| `/debug/prompt` | GET | Yes | System prompt debug inspection |
| `/api/status` | GET | Owner | Gateway and host status with health checks (`load`, `memory`, `disk`, `ai`, `home`); see [docs/rich-client.md](../docs/rich-client.md#gateway-status) |
| `/api/plugins/<name>/ingest` | POST | Owner | Hands the JSON body to the ingest tool of a plugin whose entry sets `ingest`, with no agent turn; answers the plugin's `data` or `{"error", "code"}`; see [docs/plugins.md](../docs/plugins.md#ingest) |
| `/api/plugins/<name>/query` | POST | Owner | Hands the JSON body to the query tool (a read tool) of a plugin whose entry sets `query`, with no agent turn and no policy check; answers the plugin's `data` or `{"error", "code"}`; see [docs/plugins.md](../docs/plugins.md#query) |
| `/api/plugins/<name>/call/<tool>` | POST | Owner | Hands the JSON body to a tool the plugin's entry lists in `device_tools`, with no agent turn; answers the plugin's `data` or `{"error", "code"}`; see [docs/plugins.md](../docs/plugins.md#device-tools) |
| `/api/housekeeping` | GET | Owner | Housekeeping report (stores, growth, task runs, retention plans, warnings); `?summary=1` for the summary only, `?refresh=1` to rebuild (at most once a minute; otherwise a 5-minute cache); see [docs/housekeeping.md](../docs/housekeeping.md#report) |
| `/api/media`, `/api/media/<id>` | POST, GET | Upload: owner; fetch: owner, members their own images | Rich-client image upload and fetch; see [docs/rich-client.md](../docs/rich-client.md#images) |
| `/api/voice/capabilities` (any token), `/api/voice/speak`, `/api/voice/transcribe` (owner) | GET, POST | Yes | Rich-client voice; see [docs/rich-client.md](../docs/rich-client.md#voice) |

### Health Check

```bash
curl http://localhost:18789/health
```

Response:
```json
{
  "status": "healthy",
  "version": "1.0.0",
  "uptime": "2h30m15s"
}
```

### Metrics

```bash
curl -H "Authorization: Bearer conduit_v1_..." http://localhost:18789/metrics
```

Response includes:
- Active sessions count
- WebSocket connections
- Memory usage
- Request rates
- Tool execution stats

### Debug Prompt

Inspect the system prompt: per-section breakdown with priorities, char counts, included/dropped status, token estimates, and context window budget info. Useful for optimizing prompt size on constrained context windows (e.g. local LLMs).

```bash
# Default (no session context)
curl -H "Authorization: Bearer conduit_v1_..." http://localhost:18789/debug/prompt

# With a specific session
curl -H "Authorization: Bearer conduit_v1_..." "http://localhost:18789/debug/prompt?session=default"
```

| Query Param | Type | Required | Description |
|-------------|------|----------|-------------|
| `session` | string | No | Session key to build prompt for. Omit for session-less prompt. |

Response:
```json
{
  "prompt_text": "You are a personal assistant...",
  "total_chars": 12345,
  "estimated_tokens": 3086,
  "context_window": 200000,
  "budget_chars": 120000,
  "budget_constrained": false,
  "sections": [
    {"name": "Identity", "priority": 1, "chars": 520, "included": true},
    {"name": "Tooling", "priority": 1, "chars": 1843, "included": true},
    {"name": "Voice/TTS", "priority": 4, "chars": 285, "included": true}
  ],
  "dropped_sections": []
}
```

When `budget_constrained` is `true`, lower-priority sections may be dropped to fit within the token budget. The `dropped_sections` array lists any omitted sections.

### Diagnostics

Server-sent events stream for real-time diagnostics:

```bash
curl -H "Authorization: Bearer conduit_v1_..." http://localhost:18789/diagnostics
```

## WebSocket API

Connect to `ws://localhost:18789/ws` for real-time bidirectional communication.

### Authentication

Send auth token in the handshake:

```javascript
const ws = new WebSocket('ws://localhost:18789/ws', [], {
  headers: { 'Authorization': 'Bearer conduit_v1_...' }
});
```

Or include in first message:

```json
{
  "type": "auth",
  "token": "conduit_v1_..."
}
```

### Message Types

```go
const (
    TypeIncomingMessage MessageType = "incoming_message"
    TypeOutgoingMessage MessageType = "outgoing_message"
    TypeChannelStatus   MessageType = "channel_status"
    TypeChannelCommand  MessageType = "channel_command"
    TypeAgentRequest    MessageType = "agent_request"
    TypeAgentResponse   MessageType = "agent_response"
    TypeChatMessage     MessageType = "chat_message"
    TypeStreamDelta     MessageType = "stream_delta"
    TypeToolEvent       MessageType = "tool_event"
)
```

### Chat Messages

Send a chat message:

```json
{
  "type": "chat_message",
  "session_key": "tui_abc123",
  "text": "Hello, can you help me?"
}
```

Receive streaming response:

```json
{
  "type": "stream_delta",
  "session_key": "tui_abc123",
  "delta": "Sure, I'd be happy to help! "
}
```

### Tool Events

Tool execution notifications:

```json
{
  "type": "tool_event",
  "session_key": "tui_abc123",
  "tool_name": "WebSearch",
  "status": "started",
  "params": {"query": "golang best practices"}
}
```

```json
{
  "type": "tool_event",
  "session_key": "tui_abc123",
  "tool_name": "WebSearch",
  "status": "completed",
  "result": {"success": true, "content": "..."}
}
```

### Agent Request/Response

For direct AI provider interaction:

Request:
```json
{
  "type": "agent_request",
  "id": "req_123",
  "session_key": "session_abc",
  "message": "Explain quantum computing",
  "metadata": {
    "model": "claude-3-5-sonnet-20241022"
  }
}
```

Response:
```json
{
  "type": "agent_response",
  "id": "req_123",
  "session_key": "session_abc",
  "text": "Quantum computing is...",
  "tool_calls": [],
  "metadata": {
    "tokens_used": 150,
    "model": "claude-3-5-sonnet-20241022"
  }
}
```

### Channel Messages

Incoming message from a channel:

```json
{
  "type": "incoming_message",
  "id": "telegram_abc123",
  "timestamp": "2026-02-05T22:00:00Z",
  "channel_id": "telegram",
  "session_key": "telegram_987654321",
  "user_id": "987654321",
  "text": "Hello!",
  "metadata": {
    "from_username": "user123",
    "from_first_name": "User"
  }
}
```

Outgoing message to a channel:

```json
{
  "type": "outgoing_message",
  "id": "response_xyz789",
  "timestamp": "2026-02-05T22:00:01Z",
  "channel_id": "telegram",
  "session_key": "telegram_987654321",
  "user_id": "987654321",
  "text": "Hi! How can I help?",
  "metadata": {}
}
```

### Session Commands

Create new session:

```json
{
  "type": "session_create",
  "channel": "tui",
  "user_id": "user123"
}
```

List sessions:

```json
{
  "type": "session_list"
}
```

### Error Handling

Errors are returned with type `error`:

```json
{
  "type": "error",
  "code": "auth_failed",
  "message": "Invalid or expired token"
}
```

Common error codes:
- `auth_failed` - Authentication failure
- `rate_limited` - Too many requests
- `session_not_found` - Invalid session key
- `tool_error` - Tool execution failed
- `provider_error` - AI provider error

## Rich-Client Frames

Native clients that send `client_hello` get more frames. This is a summary;
[docs/rich-client.md](../docs/rich-client.md) is the full specification.

`client_hello` declares capabilities, for example
`{"type": "client_hello", "client": "acme-app", "version": "1.0", "capabilities": ["surface.v1", "surface.home.v1", "session.info.v1", "entities"]}`.
`entities` asks for home device state and lets an owner connection send
device commands. Only owner connections that declare it receive device
names or states.

| Frame | Direction | Purpose |
|---|---|---|
| `entity_state` | gateway → client | Device states: `snapshot: true` is the full set the client is shown (an empty set is `"entities": []`); otherwise a delta merged by `id`. Each entry has `id`, `domain`, `name`, `state`, `attributes`, `capabilities`, `available`, `controllable`, `tier`, `ts`, and optionally `area` and (snapshots only) `history`. At most one frame per 250 ms per client, at most 512 KiB each |
| `entity_command` | client → gateway | A tap on a device control: `request_id` (1-64 of letters, digits, `_ . : -`), `entity`, `action` (`turn_on`, `turn_off`, `toggle`, `set`, `open`, `close`, `stop`, `lock`, `unlock`, `arm`, `disarm`, `run`), optional `value` (object of at most 8 scalar members, 1 KiB), and on the second step `confirm_token` and, for a code, `code` |
| `entity_result` | gateway → client | The answer: `request_id`, `entity`, `ok`, and on failure `code` (`unavailable`, `rate_limited`, `denied`, `invalid`, `not_shown`, `not_controllable`, `failed`) and `error`, or `needs` (`confirm` or `code`) with `prompt` and a fresh `confirm_token` (single use, 60 s). `no_answer: true` (contract v1.6) marks a command that got no answer in time: the device may still act. It is sent only with `ok: false` and `code: "unavailable"` (never with `needs`) and omitted otherwise, so a plain `unavailable` is a known failure, not an unknown outcome |
| `surface_ack` | gateway → client | A tap on an `action` node with a fixed `mqtt` publish was published directly, with no agent turn: `{action_id, widget_id?, request_id?, ok: true}`. A refused direct publish is an `error_response` with code `mqtt_unavailable`, `mqtt_refused` (including a `tool_policy` `deny` for `home.mqtt.publish`, with no turn), `rate_limited` or `mqtt_failed`. A tap that is not a direct publish (topic not exempt, or policy `ask`) is an ordinary agent turn |
| `client_call` / `client_result` | gateway → client / client → gateway | The agent's `Device` tool calling a tool the client declared; a queued call carries `queued_at`, and a repeat after no answer keeps its `call_id` (at-least-once) |

`stream_end` carries `awaiting_user` (`true` or `false`) while a rich client
is showing the session: the model was asked to end a reply that waits on the
user's answer with `[[awaiting-user]]`, which the gateway removes from the
stream, the stored message and `stream_end`. The field is absent when the
model was not asked.

## Rate Limiting

Rate limits apply per client:

| Tier | Requests/Minute | Applies To |
|------|-----------------|------------|
| Anonymous | 100 | `/health` only |
| Authenticated | 1000 | All endpoints |

Rate limit headers:
```
X-RateLimit-Limit: 1000
X-RateLimit-Remaining: 950
X-RateLimit-Reset: 1709078400
```
