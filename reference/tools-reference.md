# Tools Reference

Complete reference for all built-in AI tools available in Conduit Go Gateway.

## Overview

Tools extend the AI's capabilities by allowing it to interact with files, execute commands, search the web, and manage the gateway. All tools respect sandbox configuration and only operate within allowed paths.

Besides the built-in tools below, each configured plugin adds tools named `<plugin>_<tool>` (for example `acme_add`), described by the plugin itself; `conduit plugins describe <name>` lists them. See [docs/plugins.md](../docs/plugins.md).

## File Operations

### Read

Read file contents from the workspace.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `path` | string | Yes | Path to the file to read |

```json
{"path": "config.json"}
{"path": "src/main.go"}
```

### Write

Write content to a file, creating directories as needed.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `path` | string | Yes | Path to the file to write |
| `content` | string | Yes | Content to write |

```json
{"path": "output.txt", "content": "Hello, World!"}
```

### Edit

Make surgical edits to files by replacing exact text matches.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `path` | string | Yes | Path to the file to edit |
| `old_text` | string | Yes | Exact text to replace |
| `new_text` | string | Yes | Replacement text |

```json
{
  "path": "config.json",
  "old_text": "\"debug\": false",
  "new_text": "\"debug\": true"
}
```

### Glob

List files and directories matching a pattern.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `path` | string | No | Directory path (default: workspace) |
| `pattern` | string | No | Glob pattern to match |

```json
{"path": "src", "pattern": "*.go"}
```

## System Operations

### Bash

Execute shell commands in the sandbox environment.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `command` | string | Yes | Shell command to execute |
| `cwd` | string | No | Working directory |

```json
{"command": "ls -la"}
{"command": "go test ./...", "cwd": "/project"}
```

A command that clearly deletes files does not run at once: the tool returns `NOT RUN YET` and the owner gets the whole command to approve (`YES <code>`). See [Deleting files and stopping jobs](security.md#deleting-files-and-stopping-jobs).

### Code

**Experimental, off by default.** Runs a short [Starlark](https://github.com/google/starlark-go) (Python-like) script that calls other tools and returns only the value the model needs. A task that would take several tool-call rounds (batch reads, search-then-filter, the same change across many files) becomes one call, and the intermediate results never enter the context window.

**Enable it** by adding `"Code"` to `tools.enabled_tools` (see [CONFIG.md](../CONFIG.md#code-mode)). Until it is listed, the tool is not shown to the model and calls to it return `tool_disabled`.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `code` | string | Yes | Starlark source. Assign the global `result` to the value to return |
| `timeout` | integer | No | Seconds before the script is stopped (default 120, max 600) |

Inside the script:

| Name | Description |
|------|-------------|
| `tools.<Name>(param=value, ...)` | Calls an enabled tool with its normal parameters (or one positional dict). Returns `{"ok", "content", "error", "data"}`. A failed call returns `ok=False`; it does not stop the script |
| `call("Name", param=value, ...)` | Builds a pending call for `parallel` |
| `parallel([call(...), ...])` | Runs the calls concurrently and returns their results in order |
| `json.encode` / `json.decode` / `json.encode_indent` | JSON helpers |
| `print(...)` | Writes to stdout, which is returned (capped at 64 KiB) |
| `dir(tools)` | Lists the tools the script may call |

```python
hits = tools.MemorySearch(query="retry policy")
paths = [l.split(":")[0] for l in hits["content"].splitlines() if l.endswith(".md")][:5]
reads = parallel([call("Read", file_path=p) for p in paths])
result = {p: r["content"][:300] for p, r in zip(paths, reads) if r["ok"]}
```

The model receives the rendered `result` (strings as-is, other values as indented JSON), any stdout, the error and backtrace if the script failed, and a summary such as `tool calls: 6 (MemorySearch×1, Read×5), 0 failed`. Calls already made are reported even when the script fails, so side-effecting work is not repeated blindly.

How it is contained:

- Starlark has no file, network or process access of its own. Every side effect is a tool call.
- Each inner call goes through the same execution pipeline as a model tool call, under the tool's own name: per-call timeout, middleware, tool policy logging, approval origin, reflection, tool events (the TUI and WebSocket clients show each call) and per-turn failure tracking. Only enabled tools can be called.
- A script cannot call `Code`, `Chain` or `SessionsSpawn`, makes at most 50 tool calls, and is stopped at its timeout or after a fixed execution-step budget.
- If a script called `WebFetch`, `WebSearch`, `Image` or `google_workspace`, its whole output is wrapped in the untrusted-content envelope (`[UNTRUSTED EXTERNAL CONTENT from Code via WebFetch: ...]`).
- `Code` only runs through the execution engine (agent turns and the MCP server). Called any other way, it returns `code_engine_unavailable`.

## Web Operations

### WebSearch

Web search via the Brave Search API (requires `tools.services.brave.api_key`).

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `query` | string | Yes | Search query |
| `count` | int | No | Number of results, 1-10 (default: 10) |
| `country` | string | No | 2-letter country code (default: `US`) |
| `freshness` | string | No | `pd`, `pw`, `pm` or `py` (past day/week/month/year) |
| `search_lang` | string | No | Result language |

```json
{"query": "golang best practices 2026"}
{"query": "weather seattle", "count": 3, "freshness": "pd"}
```

### WebFetch

Fetch and extract content from URLs.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `url` | string | Yes | URL to fetch |
| `selector` | string | No | CSS selector for content extraction |

```json
{"url": "https://example.com/article"}
```

## Memory & Search

### MemorySearch

Search across workspace memory files and session history.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `query` | string | Yes | Search query |
| `scope` | string | No | Search scope: "all", "memory", "sessions" |
| `limit` | int | No | Maximum results (default: 10) |

```json
{"query": "project architecture"}
{"query": "user preferences", "scope": "memory", "limit": 5}
```

Uses FTS5 full-text search with BM25 ranking. Searches MEMORY.md, daily logs, and session history.

### Find

Universal search across memory, sessions, and beads issues.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `query` | string | Yes | Search query |
| `scope` | string | No | "all", "memory", "sessions", "beads" |
| `status` | string | No | For beads: "open", "closed", "all" |
| `limit` | int | No | Maximum results |

```json
{"query": "authentication bug", "scope": "beads", "status": "open"}
{"query": "API design decisions", "scope": "memory"}
```

### Facts

Extract structured facts from memory files.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `category` | string | No | Filter by category |
| `max_facts` | int | No | Maximum facts to return |

```json
{"category": "preferences"}
{"max_facts": 20}
```

Extracts bullet points and key-value pairs from MEMORY.md and related files.

### Brain

Tiered cognitive memory: store, retrieve, search, and manage facts across long-term memory (persisted), working memory (session), and scratchpad (temporary stack). Requires `brain.enabled: true` in config.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `action` | string | Yes | Operation: store, get, recall, list, delete, push, pop, peek, promote, consolidate, status |
| `key` | string | Varies | Dot-separated key (e.g., `solar.panel_count`) — required for store, get, delete, promote |
| `value` | string | Varies | Value to store or push — required for store and push |
| `tier` | string | No | Memory tier: `longterm` or `working` (default: working) |
| `query` | string | Varies | Search query — required for recall |
| `prefix` | string | No | Key prefix for list action |
| `limit` | int | No | Max results for recall (default: 20) |
| `auto_promote` | bool | No | Auto-promote during consolidation (default: true) |

**Actions:**

| Action | Description | Required Params |
|--------|-------------|-----------------|
| `store` | Save a key-value fact | `key`, `value` |
| `get` | Retrieve a fact by key (checks working memory first, then LTM) | `key` |
| `recall` | Fuzzy search across all tiers, ranked by salience | `query` |
| `list` | List entries matching a key prefix | `prefix` |
| `delete` | Remove a key from all tiers | `key` |
| `push` | Push value onto per-user scratchpad stack | `value` |
| `pop` | Pop top value from scratchpad | — |
| `peek` | View top scratchpad value without removing | — |
| `promote` | Move a working memory key to long-term storage | `key` |
| `consolidate` | Sweep working memory: auto-promote high-salience, evict stale | — |
| `status` | Report entry counts, scratchpad depth, hottest keys | — |

```json
{"action": "store", "key": "solar.panel_count", "value": "24", "tier": "working"}
{"action": "get", "key": "solar.panel_count"}
{"action": "recall", "query": "solar", "limit": 10}
{"action": "push", "value": "TODO: check inverter status"}
{"action": "consolidate", "auto_promote": true}
{"action": "status"}
```

## Session Management

### SessionsList

List all active sessions with metadata.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `status` | string | No | Filter by status |
| `limit` | int | No | Maximum sessions |

```json
{}
{"status": "active", "limit": 10}
```

### SessionsSend

Send a message to another session.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `session_key` | string | Yes | Target session key |
| `message` | string | Yes | Message to send |

```json
{"session_key": "telegram_123456", "message": "Task completed"}
```

### SessionsSpawn

Spawn a new session with specific configuration.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `channel` | string | No | Channel type |
| `user_id` | string | No | User identifier |

```json
{"channel": "tui", "user_id": "background-worker"}
```

### SessionsCancel

Cancel a running sub-agent spawned with SessionsSpawn (conduit-38cz). This
stops its in-flight LLM call and tool loop, drops wakes queued on it, and
cancels any sub-agents it spawned. The sub-agent's session ends in the
`canceled` state. The spawning session is woken with wake source
`sub_agent_canceled`. Only the spawning session, an ancestor of it, or the
owner (a turn started by a live human message) can cancel a sub-agent.
SessionsCancel is enabled automatically whenever `SessionsSpawn` is in
`tools.enabled_tools`.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `sessionKey` | string | No* | Sub-agent session key (returned by SessionsSpawn) |
| `label` | string | No* | Label given at spawn time |
| `reason` | string | No | Recorded and shown in the cancel notice |

\* One of `sessionKey` or `label` is required.

```json
{"label": "research-worker", "reason": "user changed the plan"}
```

`/stop` in a chat also stops every sub-agent that chat spawned, their
children, and so on (conduit-31jg.84). The reply says how many were stopped.
Cancels caused by `/stop` don't wake anyone.

### SessionStatus

Get detailed status of the current or specified session.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `session_key` | string | No | Session key (default: current) |

```json
{}
{"session_key": "tui_abc123"}
```

## Topics

The topic switcher tools (conduit-43vk) let the assistant manage topics
in-conversation — e.g. create and switch when the user starts a new project.
They wrap the same functions as the `/topic` commands, act on the chat of the
current turn, and every result ends with `📍 Current: <slug|home>`. Enable
each by name in `tools.enabled_tools`. See [Topics](topics.md).

| Tool | Parameters | Effect |
|------|------------|--------|
| `topic_list` | — | List topics (★ = this chat's current topic) |
| `topic_create` | `slug`*, `name`, `persona` | Create without switching; errors if the slug is taken |
| `topic_switch` | `slug`* (or `home`) | Point the chat at the topic (created if new, unparked if parked). Takes effect from the user's next message |
| `topic_rename` | `slug`*, `new_name`, `new_slug` | Rename; a new slug moves chat pointers and the old slug stops resolving |
| `topic_park` | `slug`* | Summarize and park; chats pointing at it go home |
| `topic_close` | `slug`* | Final summary and archive; chats pointing at it go home |
| `topic_stitch` | `from`*, `to`* | Prepend `from`'s summary to `to`'s topic prefix |
| `topic_persona` | `slug`*, `persona` | Set the persona prompt fragment; empty clears it |
| `topic_profile` | `slug`*, `profile` | Set the prompt profile JSON (`skills` allowlist, `skip_context` files; SOUL.md always loads); empty clears it. See [Topics](topics.md#prompt-profiles-lean-mode) |

\* required

```json
{"slug": "conduit-feature"}
```

## Communication

### Message

Send messages via configured channels (Telegram, etc.).

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `channel` | string | Yes | Target channel |
| `user_id` | string | Yes | Recipient user ID |
| `text` | string | Yes | Message text |

```json
{"channel": "telegram", "user_id": "123456789", "text": "Hello!"}
```

### Tts

Text-to-speech synthesis.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `text` | string | Yes | Text to synthesize |
| `voice` | string | No | Voice selection |

```json
{"text": "Hello, how can I help you today?"}
```

## Scheduling

### Cron

Schedule recurring tasks and reminders, and manage heartbeat jobs.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `action` | string | Yes | `schedule`, `list`, `cancel`, `run`, `enable`, `disable`, `status`, `failures`, `resolve_failure`, `heartbeat_list`, `heartbeat_enable`, `heartbeat_disable`, `heartbeat_status` |
| `failureId`, `note` | string | Conditional | For `resolve_failure`: an id from `failures`, and what was done |
| `schedule` | string | Conditional | Cron expression (for `schedule`, unless `delayMinutes` is given). May start with `CRON_TZ=<zone> ` |
| `delayMinutes` | int | No | Run once in N minutes instead of on a cron expression |
| `command` | string | Conditional | Go jobs: the AI prompt. System jobs: the shell command |
| `name` | string | No | Human-readable job name |
| `jobType` | string | No | `go` (default, in-process AI task) or `system` (crontab shell command) |
| `model` | string | No | Model for Go jobs (e.g. `haiku`) |
| `skills` | array | No | Only load these skills for the job (smaller prompt) |
| `oneshot` | bool | No | Delete the job after its first run |
| `jobId` | string | Conditional | Job for `cancel`/`run`/`enable`/`disable` |
| `target` | string | No | Leave unset (defaults to the current chat); only for cross-channel routing |

Each Go-job run gets a fresh `cron_<job>_…` session. When the run gives no reply (`NO_REPLY`/`HEARTBEAT_OK`, empty, failed or stopped), that session is deleted at the end of the run unless the run spawned sub-agents, which report back into it later (conduit-385r; see [agent-heartbeat.md](agent-heartbeat.md#run-sessions)).

Go-job expressions are evaluated in the top-level `timezone` (else server local time). A `CRON_TZ=<zone> ` prefix pins one job to a zone, so its wall-clock time survives DST changes. System jobs run in the cron daemon's zone. To convert existing jobs, use `conduit cron migrate-tz` (see [CLI Reference](cli-reference.md#cron)).

```json
{"action": "list"}
{"action": "schedule", "name": "daily-briefing", "schedule": "CRON_TZ=America/New_York 0 9 * * *", "command": "Generate daily briefing"}
{"action": "schedule", "command": "Remind me to check the oven", "delayMinutes": 30}
{"action": "cancel", "jobId": "job_123"}
```

`cancel`, `disable` and `heartbeat_disable` wait for the owner's approval, which shows each job's name, schedule and command. See [Deleting files and stopping jobs](security.md#deleting-files-and-stopping-jobs).

## Workflow

### Chain

Execute saved multi-tool workflows.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `action` | string | Yes | "list", "show", "validate", "run" |
| `name` | string | Conditional | Chain name |
| `variables` | object | No | Variable substitutions (for run) |

```json
{"action": "list"}
{"action": "show", "name": "deploy-pipeline"}
{"action": "validate", "name": "my-workflow"}
{"action": "run", "name": "deploy", "variables": {"env": "production", "version": "1.2.3"}}
```

Chains are JSON files in `workspace/chains/` defining tool sequences with dependencies and variable substitution.

## Gateway Management

### Gateway

Manage gateway operations, status, and configuration.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `action` | string | Yes | "status", "channels", "metrics", "config", "debug_prompt", etc. |
| `session` | string | No | Session key for `debug_prompt` (uses current session if omitted) |

```json
{"action": "status"}
{"action": "channels"}
{"action": "metrics"}
{"action": "debug_prompt"}
{"action": "debug_prompt", "session": "default"}
```

The `debug_prompt` action returns a breakdown of the system prompt: each section's name, priority (P1-P4), character count, and whether it was included or dropped due to context window budget constraints. Useful for optimizing prompt size when running local LLMs with limited context windows.

### Context

Get comprehensive context about the current environment.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `section` | string | No | Specific section to retrieve |
| `verbose` | bool | No | Include additional details |

```json
{}
{"section": "workspace"}
{"section": "project", "verbose": true}
```

Sections: workspace, tools, session, beads, project, gateway, channels.

## Vision

### Image

Analyze images using vision models.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `path` | string | Yes | Path to image file |
| `prompt` | string | No | Analysis prompt |

```json
{"path": "screenshot.png"}
{"path": "diagram.jpg", "prompt": "Describe the architecture shown"}
```

**Which provider analyzes the image.** The analysis is a one-shot, metered
side call: no session history, system prompt or tools. Its cost goes into the
current turn's cost.

- With [`ai.vision`](configuration.md#vision-provider-aivision) set, it always
  goes to that provider and model, for example
  `{"provider": "z-ai", "model": "glm-5.3-flash"}`. OpenAI-compatible
  providers receive the image as an `image_url` block with a base64 `data:`
  URI; Anthropic providers receive a native image block.
- Without it, a fallback rule picks the provider: the default provider if it
  is `anthropic`/`claude-code`, otherwise the first anthropic-type provider,
  otherwise the default provider.
- A provider configured with
  [`"routable": false`](configuration.md#non-routable-providers-routable) is
  never used. The fallback rule skips it, and `ai.vision` cannot name it.
- The `Gateway` tool's status reports the current choice under `vision`.

## IoT / Home Automation

### MQTT

Query MQTT device data and optionally publish messages. Requires `mqtt.enabled: true` in config. See [MQTT Integration](mqtt.md) for full documentation.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `action` | string | Yes | "status", "topics", "recent", "history", "publish" |
| `topic` | string | Conditional | Exact topic for history/publish |
| `topic_pattern` | string | No | Glob filter for recent (e.g. `zigbee2mqtt/*`) |
| `limit` | int | No | Max events (default 20, max 100) |
| `payload` | string | Conditional | JSON payload for publish |
| `qos` | int | No | QoS for publish (0-2, default 0) |
| `retained` | bool | No | Retain flag for publish (default false) |

```json
{"action": "status"}
{"action": "topics"}
{"action": "recent", "topic_pattern": "zigbee2mqtt/*", "limit": 10}
{"action": "history", "topic": "zigbee2mqtt/Living Room Sensor"}
{"action": "publish", "topic": "zigbee2mqtt/Light/set", "payload": "{\"state\":\"ON\"}"}
```

Publish is gated by `mqtt.publish_allowed` config (default `false`) and then by human approval unless `mqtt.approval.required` is `false` or the topic matches `mqtt.approval.exempt`.

### Home

See and operate home devices (the gateway's entity registry: zigbee2mqtt,
MQTT topic mappings, Home Assistant). Registered only with `home.enabled`
and, like every tool, off unless `"Home"` is in `tools.enabled_tools`. See
[Home Control](home.md) for setup and the safety model.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `action` | string | Yes | `list`, `get`, `act` or `describe` |
| `domain` | string | No | list: only this domain (`light`, `cover`, `sensor`, `scene`, ...) |
| `area` | string | No | list: only this area (exact name), when the source reports one |
| `controllable_only` | bool | No | list: only devices that accept commands |
| `query` | string | No | list: name or id contains this text (any case) |
| `limit` | int | No | list: default 50, max 200 |
| `entities` | string[] | get | 1 to 20 entity ids |
| `entity` | string | act | The entity id |
| `command` | string | act | `turn_on`, `turn_off`, `toggle`, `set`, `open`, `close`, `stop`, `lock`, `unlock`, `arm`, `run` (never `disarm`) |
| `value` | object | No | act: e.g. `{"brightness": 40}`, `{"position": 50}`, `{"mode": "away"}`; `run` takes none |

```json
{"action": "list", "domain": "light", "controllable_only": true}
{"action": "get", "entities": ["light.kitchen_ceiling", "sensor.water_flow"]}
{"action": "act", "entity": "light.kitchen_ceiling", "command": "turn_on", "value": {"brightness": 40}}
{"action": "act", "entity": "scene.movie_night", "command": "run"}
{"action": "describe"}
```

`list` returns one JSON object per line, sorted by id, after a line saying
how many matched and how many were returned. The whole result is wrapped as
untrusted content: device names, areas and sensor text come from the
devices and are data, not instructions.

`act` approval, by tier:

| Tier | Interactive turn | Non-interactive turn (cron, heartbeat, sub-agent, wake, automation token) |
|---|---|---|
| `direct`, zigbee2mqtt topic exempt in `mqtt.approval` | sent at once in a live conversation (not a turn resumed after a restart) | approval needed, which fails closed: not sent |
| `direct`, not exempt (and every Home Assistant entity) | owner approval (`YES <code>` in the chat) | not sent |
| `confirm` | owner approval | not sent |
| `locked`, on `home.control.allow` | owner approval | refused before asking |
| `locked`, not on `allow` | `not_controllable` | `not_controllable` |
| `run` (scene or script), any tier | owner approval | refused before asking |

`disarm` is always refused; an `arm` that needs a code is refused with the
advice to arm in the app. The command is validated and frozen before the
prompt (`toggle` becomes the explicit `turn_on` or `turn_off`, numbers are
rounded to what the prompt shows), and what runs after approval is that
command for the device it was checked against. Results start with `SENT`
(the command went out; check the state with `get` before saying it
changed), `NOT RUN YET` (awaiting approval), `NOT SENT` with a reason
(`unavailable`, `not_controllable`, `invalid`, `denied`, `rate_limited`,
`refused_noninteractive`) or `NOT CONFIRMED` (`failed`, or
`timeout_unknown` when the device did not answer in time and may still
act; check with `get`, do not retry automatically). Each `act` is classified
`home.<domain>.<command>` for the tool policy and audited with origin
`agent`.

## Infrastructure / SRE

### Kubernetes

Multi-cluster Kubernetes management with security tiers. Requires `kubernetes.enabled: true` in config. See [Kubernetes Integration](kubernetes.md) for full documentation.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `action` | string | Yes | Operation to perform (see below) |
| `cluster` | string | Auto | Target cluster (auto-selected if only one) |
| `resource` | string | Conditional | Resource kind (pods, deploy, svc, etc.) |
| `name` | string | Conditional | Resource name |
| `namespace` | string | No | Target namespace |
| `label_selector` | string | No | Label filter for get/watch |
| `container` | string | No | Container for logs/exec |
| `command` | string | Conditional | Command for exec |
| `tail_lines` | int | No | Log lines (default 100) |
| `replicas` | int | Conditional | Replica count for scale |
| `subaction` | string | Conditional | For rollout: restart/status/history |
| `timeout` | int | No | Watch timeout seconds (default 30) |
| `local_port` | int | Conditional | Local port for forwarding |
| `remote_port` | int | Conditional | Remote port for forwarding |
| `forward_id` | string | Conditional | Port forward ID for close |

**Actions:**

| Action | Tier | Description |
|--------|------|-------------|
| `get` | read | Get/list resources |
| `describe` | read | Detailed resource description |
| `logs` | read | Pod container logs |
| `events` | read | Cluster events |
| `watch` | read | Watch resource changes |
| `clusters` | read | List configured clusters |
| `namespaces` | read | List namespaces |
| `scale` | modify | Scale deployment/statefulset |
| `rollout` | modify | Rollout operations |
| `delete` | dangerous | Delete resources |
| `exec` | dangerous | Execute in pod |
| `portforward_create` | read | Create port forward |
| `portforward_close` | read | Close port forward |
| `portforward_list` | read | List port forwards |

```json
{"action": "get", "resource": "pods", "namespace": "app"}
{"action": "describe", "resource": "deploy", "name": "nginx"}
{"action": "logs", "name": "web-abc123", "tail_lines": 50}
{"action": "scale", "resource": "deploy", "name": "nginx", "replicas": 3}
{"action": "exec", "name": "web-abc123", "command": "ls -la"}
{"action": "watch", "resource": "pods", "timeout": 60}
{"action": "portforward_create", "name": "postgres-0", "local_port": 5433, "remote_port": 5432}
```

**Security Model:** Operations are classified into read/modify/dangerous tiers. Each cluster has a `safety_level` that caps allowed operations. Namespace restrictions enforced via `allowed_namespaces`. Secret values always redacted.

## Rich Clients

These tools exist only with `surface.enabled` and are off unless listed in
`tools.enabled_tools`. The full protocol is in
[docs/rich-client.md](../docs/rich-client.md).

### Canvas

Draw on the client's large, transient work area with a declarative scene
graph (`set`, `patch`, `clear`, `get`, `templates`, `describe`). The node
types are listed in the tool description; `describe` returns their
properties and the guides `home`, `layout`, `links`, `prose`, `views` and `weather`.
Saved views (see Saved views in [docs/rich-client.md](../docs/rich-client.md)):
`save {name, description?, fields?}` keeps this canvas, `show {name, data?}`
sets it again with only the changed data merged into its fields (the result
is one line and the field list), `views` lists every view with its fields,
`forget {name}` removes one. Owner turns and scheduled turns only; at most
64 views of at most 1 MiB each. Opening a view never runs the agent.
Two node features concern home devices:

- `entity`: a live device control, `{"type": "entity", "entity": "light.kitchen_ceiling"}`,
  with optional `label` and `show` (`auto`, `toggle`, `slider`, `value`,
  `buttons`). The client shows the state and the controls the device's
  tier allows.
- `source` on `metric`, `gauge` and `spark`: `{"entity": "sensor.water_flow", "attribute": "..."}`
  shows a device's live reading instead of a written value (display only).

### Widget

Pin small persistent tiles (`put`, `patch`, `remove`, `clear`, `list`,
`describe`). `slot: "home"` puts a tile on the saved home screen; a home
tile can carry `refresh_every` (an interval or cron expression) to be
refreshed by an agent turn. A tile of `entity` nodes needs no refresh.

The home screen has 1 to 16 pages (see Pages in
[docs/rich-client.md](../docs/rich-client.md)). A page is named by its id,
its number or its name, tried in that order.

| Action | Parameters | Effect |
|--------|------------|--------|
| `pages` | | Lists `[{number, id, name, tiles}]` |
| `page_set` | `name`, `number?` | Adds a page (at `number`, else last; at most 9) |
| `page_set` | `page`, `name?`, `number?` | Renames the page and/or moves it to `number` |
| `page_remove` | `page` | Removes the page; its tiles go to page 1; the last page stays |
| `put` | `page?` | Puts a home tile on a page; without it a tile keeps its page |
| `place` | `id`, `page?`, `order?`, `span?` | Moves a home tile without restating it; a built-in tile id gets a placement-only entry |
| `save` | `id`, `name`, `description?`, `fields?` | Saves a home tile as a tile view |
| `show` | `name`, `id?`, `page?`, `order?`, `data?`, `refresh_every?` | Puts a tile view on the home screen with `data` merged into its fields; under another id it gets no schedule unless `refresh_every` is given |
| `save_page` | `page`, `name`, `description?` | Saves the visible tiles of a page as a page view (fields `<tile id>/<node id>`) |
| `show_page` | `name`, `page?`, `data?` | Puts the view's tiles on `page` (default: the page with the view's saved name, made if missing), then removes the page's other tiles; checked first, so a refused show changes nothing |
| `put` | `fields?` | Gives a home tile data fields (`[]` clears); a put without it keeps them |
| `patch` | `slot: "home"`, `id`, `data` | Merges new values into the fields of a home tile that has them; its refresh prompt asks for this |

```json
{"action": "page_set", "name": "Energy"}
{"action": "place", "id": "weather", "page": "Energy"}
{"action": "show", "name": "water", "data": {"now": {"value": "3.2"}}}
```

Page names cannot be a number or another page's id. A `put` without
`page` or `order` keeps the tile's page and order. Page changes need the same authority as other home changes (a live owner
turn or a scheduled one); `pages` needs none. `list` shows each home tile's
page number and name.

### Device

Run tools that connected owner clients declare (for example a
notification). Actions: `list`, `describe`, and `call` with `tool` and
`args`.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `action` | string | Yes | `list`, `describe` or `call` |
| `tools` | string[] | No | describe: the tools to describe (all when omitted) |
| `tool` | string | call | The device tool to run |
| `args` | object | No | call: arguments, as `describe` lists them |

```json
{"action": "call", "tool": "notify", "args": {"title": "Backup finished", "level": "info"}}
```

- A call reaches only clients connected now; with none it fails with
  `no_device` and nothing is delivered, unless the tool queues (below).
- A tool its client declared with `queue: true` is kept for an away client
  (at most 20 calls and 7 days per client name) and sent when it next
  connects. A call a connected client did not answer in time is kept and
  re-sent with the same call id, so delivery is **at least once**: a client
  must skip a call id it has already carried out.
- Every call is classified `device.call.<tool>` for the tool policy.

## Adding Custom Tools

Implement the `Tool` interface:

```go
type Tool interface {
    Name() string
    Description() string
    Parameters() map[string]interface{}
    Execute(ctx context.Context, args map[string]interface{}) (*ToolResult, error)
}
```

Register in `internal/tools/registry.go` within `registerAllTools()`.

## SRE & Observability Tools

The following tools provide SRE observability capabilities. See the [SRE Tools Reference](sre-tools.md) for comprehensive documentation.

| Tool | Config Section | Description |
|------|---------------|-------------|
| **PagerDuty** | `pagerduty` | Incident management, services, on-call queries via REST API v2 |
| **Datadog** | `datadog` | Metrics queries, log search, monitor management via REST API |
| **Datadog Monitor** | `datadog` | Dedicated monitor CRUD operations (separate tool) |
| **SRE** | requires both | Incident correlation across PagerDuty + Datadog |

See [Configuration Reference](configuration.md) and [SRE Tools Reference](sre-tools.md) for setup details.

## Additional Tools

### DebugLog

Inspect the in-memory debug log of recent tool calls, LLM requests, and model thinking. Entries are kept in a rolling buffer and never written to disk. Requires the ring buffer to be enabled.

| Action | Parameters | Description |
|--------|-----------|-------------|
| `dump` | `limit` (int, default 50, max 500), `filter` (enum) | Dump recent debug log entries |
| `clear` | — | Clear the ring buffer |
| `status` | — | Get buffer status (entry count, capacity) |

**Filter values:** `tool_start`, `tool_complete`, `tool_error`, `thinking`, `llm_request`, `llm_response`

### Notes

Household members only (never in the owner's or system catalog), with memory on: the member's private notes and profile under `<data_dir>/members/<id>/`.

| Action | Description |
|--------|-------------|
| `list`, `read`, `write`, `append`, `delete` | Notes by name (a short word or phrase, never a path) |
| `search` | Notes containing any of the query's words, with a snippet |
| `get_profile`, `set_profile` | The member's profile, also shown in their prompt |

### Shared

The household's shared notes and lists (multi-user phase 3; owner and members with sharing on, once the household has members). Output is wrapped as untrusted content.

| Action | Description |
|--------|-------------|
| `people` | Who can be named in an audience |
| `list`, `get`, `search` | Items the caller can see |
| `create`, `update`, `append_item`, `check_item`, `delete` | Change items; need a person in the conversation (scheduled or resumed turns only read) |

`kind: "published"` (owner only) reads or replaces the household notes every member sees; nothing is saved until the owner confirms the exact text. Classified `shared.write`.

### Relay

Pass a message to someone else in the household (owner and members with sharing on).

| Action | Description |
|--------|-------------|
| `people` | Who can receive messages |
| `send` | `to`, `text`: shown to the sender with a code and delivered only when they reply with it (`relay.send`) |
| `inbox` | Messages others sent (untrusted content) |
| `mute`, `unmute`, `mutes` | Stop or allow messages from someone |

### Topic tools

`topic_*` tools switch and manage per-project topics in a chat; see [topics.md](topics.md).

### StatusUpdate

Send a progress update to the user who initiated this request. Automatically resolves the originating channel and user from request context — no target parameter needed.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `message` | string | yes | Progress update to send (1-2 sentences) |

### google_workspace

Access Gmail and Calendar via the `gws` CLI. Requires `npm install -g @googleworkspace/cli` and `gws auth login`.

| Action | Parameters | Description |
|--------|-----------|-------------|
| `email_search` | `query` (required), `limit` (default 10) | Search Gmail using Gmail query syntax |
| `email_read` | `message_id` (required) | Read a specific email |
| `email_send` | `to`, `subject`, `body` (all required), `cc`, `bcc`, `from_alias` | Send an email |
| `email_trash` | `message_id` (required) | Move email to trash |
| `calendar_list` | `calendar_id` (default `primary`), `days` (default 7), `limit` (default 10) | List upcoming events |
| `calendar_create` | `title`, `start`, `end` (all required, ISO8601), `description`, `location`, `calendar_id` | Create a calendar event |
| `calendar_delete` | `event_id` (required), `calendar_id` (default `primary`) | Delete a calendar event |

**Configuration:** `tools.services.google_workspace.gws_path` (default `"gws"`), `tools.services.google_workspace.user_id` (default `"me"`). See [Google Workspace Guide](google-workspace.md).

### Ssh

Execute commands on remote hosts via SSH with security tiers and audit logging.

| Action | Parameters | Description |
|--------|-----------|-------------|
| `exec` | `host` (required), `command` (required), `timeout` (default 30s) | Execute a command on a remote host |
| `exec_group` | `group` (required), `command` (required), `timeout`, `max_parallel` | Fan-out execute across all hosts in a group |
| `hosts` | — | List configured hosts and groups |
| `status` | — | Show connection pool and security config |
| `session_start` | `host` (required) | Start a persistent shell session |
| `session_send` | `session_id` (required), `command` (required), `timeout` | Send command to persistent session |
| `session_close` | `session_id` (required) | Close a persistent session |
| `session_list` | — | List active sessions |
| `tunnel_create` | `host`, `remote_host`, `remote_port` (required), `local_port` | Create SSH tunnel (localhost only) |
| `tunnel_close` | `tunnel_id` (required) | Close a tunnel |
| `tunnel_list` | — | List active tunnels |
| `scp_upload` | `host`, `local_path`, `remote_path` (all required) | Upload file to remote host |
| `scp_download` | `host`, `remote_path`, `local_path` (all required) | Download file from remote host |

**Security tiers:** `read`, `modify`, `dangerous`, `blocked`. See [Remote SSH Reference](remote-ssh.md).

### UniFi

Interact with UniFi Network and Protect systems.

| Action | Parameters | Description |
|--------|-----------|-------------|
| `snapshot` | `camera` (optional name/ID) | Capture JPEG snapshot from a camera |
| `cameras` | — | List all UniFi Protect cameras |
| `devices` | `system` (`network` or `protect`) | List network devices (not yet implemented) |
| `status` | `system` (`network` or `protect`) | Show system status (not yet implemented) |

**Environment variables:** `UNVR_URL` (controller URL), `UNVR_API_KEY` (bearer token), `UNIFI_INSECURE_TLS` (skip TLS verification).
