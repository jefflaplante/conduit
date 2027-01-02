# CONFIG.md — Conduit-Go Configuration Reference

Complete reference for every `config.json` option, how each option behaves, how options interact, and what you need for each use case.

---

## Table of Contents

- [Minimal Config](#minimal-config)
- [Environment Variable Expansion](#environment-variable-expansion)
- [Path Resolution Rules](#path-resolution-rules)
- [Top-Level Options](#top-level-options)
- [database](#database)
- [search](#search)
- [ai](#ai)
- [agent](#agent)
- [workspace](#workspace)
- [tools](#tools)
- [channels](#channels)
- [heartbeat](#heartbeat)
- [agent_heartbeat](#agent_heartbeat)
- [rateLimiting](#ratelimiting)
- [ssh](#ssh)
- [vector](#vector)
- [debug](#debug)
- [stt](#stt)
- [brain](#brain)
- [mqtt](#mqtt)
- [home](#home)
- [cameras](#cameras)
- [push](#push)
- [plugins](#plugins)
- [kubernetes](#kubernetes)
- [pagerduty](#pagerduty)
- [datadog](#datadog)
- [remote_ssh](#remote_ssh)
- [websocket](#websocket)
- [diagnostics](#diagnostics)
- [logging](#logging)
- [auth](#auth)
- [tui](#tui)
- [tls](#tls)
- [threads](#threads)
- [maintenance](#maintenance)
- [Use-Case Recipes](#use-case-recipes)

---

## Minimal Config

The absolute minimum to get a running gateway with AI responses over WebSocket:

```json
{
  "port": 18789,
  "database": {
    "path": "./gateway.db"
  },
  "ai": {
    "default_provider": "anthropic",
    "providers": [
      {
        "name": "anthropic",
        "type": "anthropic",
        "api_key": "${ANTHROPIC_API_KEY}",
        "model": "claude-sonnet-4-20250514"
      }
    ]
  },
  "tools": {
    "enabled_tools": [],
    "sandbox": {
      "workspace_dir": "./workspace",
      "allowed_paths": ["./workspace"]
    }
  },
  "channels": []
}
```

This gives you: HTTP health endpoint on `:18789`, WebSocket chat at `/ws`, SQLite database auto-created and migrated, no tools, no channels, no personality. Everything else below builds on top of this.

---

## Environment Variable Expansion

All string values in the config support `${ENV_VAR}` syntax. Variables are expanded at load time. If a variable is not set, it expands to an empty string.

```json
{
  "api_key": "${ANTHROPIC_API_KEY}",
  "bot_token": "${TELEGRAM_BOT_TOKEN}"
}
```

This works in all string fields at any nesting depth, including inside `channels[].config` maps and `tools.services` maps.

---

## Path Resolution Rules

Relative paths in the config are resolved **relative to the config file's directory**, not the working directory. This matters for:

- `database.path`
- `workspace.context_dir`
- `tools.sandbox.workspace_dir`
- `tools.sandbox.allowed_paths`
- `channels[].config.session_dir`

If your config is at `/opt/conduit/configs/config.json` and contains `"path": "./gateway.db"`, the database is created at `/opt/conduit/configs/gateway.db`.

**Database path auto-detection:** When the `--database` CLI flag is not specified, the database filename is derived from the config filename. `config.telegram.json` yields `config.telegram.db`. The default `config.json` yields `gateway.db`.

---

## Top-Level Options

### `port`

| | |
|---|---|
| Type | `int` |
| Default | `18789` |
| CLI override | `--port`, `-p` |

The HTTP/WebSocket server listen port. The health endpoint is at `GET /health` and the WebSocket endpoint is at `/ws`.

Default listener ports:

| Port | Listener | Setting |
|---|---|---|
| 18789 | HTTP + WebSocket | `port` |
| 18790 | HTTPS (off by default) | `tls.port` |
| 18791, loopback | MCP server for the claude-code provider | the provider's `claude_code.mcp_port` (was 18790 before the HTTPS listener existed) |
| 2222 | SSH/TUI server (off by default) | `ssh.listen_addr` |

The config is refused at load when two enabled listeners would bind the same port on overlapping addresses; the message names both settings. See DEPLOYMENT.md, "Ports".

### `timezone`

| | |
|---|---|
| Type | `string` |
| Default | `""` (uses system local time) |

IANA timezone identifier (e.g., `"America/Los_Angeles"`, `"UTC"`). Used for scheduling, logging timestamps, and quiet hours. Falls back to `agent_heartbeat.timezone` if empty, then to system local time.

### `data_dir`

| | |
|---|---|
| Type | `string` |
| Default | `""` |

Base directory for data files. Supports `~/` expansion. Optional — most paths can be specified individually.

### `secrets_file`

| | |
|---|---|
| Type | `string` |
| Default | `""` |

Path to a KEY=VALUE secrets file (like `.env`). Loaded before environment variable expansion. Supports `~/` expansion. Lines starting with `#` are comments. Existing environment variables take precedence over file values.

```
# Example secrets file
ANTHROPIC_API_KEY=sk-ant-...
TELEGRAM_BOT_TOKEN=123456:ABC...
BRAVE_API_KEY=BSA...
```

---

## `database`

```json
{
  "database": {
    "path": "./gateway.db"
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `path` | string | `"gateway.db"` | SQLite database file path |

The database is auto-created on first run. Four migrations run automatically:

1. `sessions` + `messages` tables
2. `auth_tokens` table
3. `telegram_pairings` table
4. `document_chunks` + FTS5 virtual tables + sync triggers

SQLite is configured with: WAL journal mode, 5s busy timeout, NORMAL synchronous, foreign keys enabled, 10000 page cache. No external database server or CGO required.

---

## `search`

Dedicated search database for FTS5 indices and beads issue indexing. Separated from the main gateway database for independent index management.

```json
{
  "search": {
    "enabled": true,
    "path": "./gateway.search.db",
    "beads_dir": ".beads"
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `true` | Enable search database. When disabled, falls back to grep-based search |
| `path` | string | derived | Path to search database. Defaults to `<gateway-db>.search.db` |
| `beads_dir` | string | `".beads"` | Directory containing beads issues.jsonl for indexing |

---

## `ai`

```json
{
  "ai": {
    "default_provider": "anthropic",
    "providers": [
      {
        "name": "anthropic",
        "type": "anthropic",
        "api_key": "${ANTHROPIC_API_KEY}",
        "model": "claude-sonnet-4-20250514"
      }
    ]
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `default_provider` | string | `"anthropic"` | Which provider name to use for requests |
| `providers` | array | see below | List of configured providers |
| `model_aliases` | object | see below | Map of alias names to full model identifiers |
| `pricing_overrides` | object | `{}` | Per-model pricing overrides (USD per million tokens) |
| `smart_routing` | object | — | **Deprecated**, ignored except its `pricing_overrides` alias (see below) |

### Model aliases

```json
{
  "model_aliases": {
    "haiku": "claude-haiku-4-5-20251001",
    "sonnet": "claude-sonnet-4-6",
    "opus": "claude-opus-4-6",
    "default": "claude-haiku-4-5-20251001"
  }
}
```

Aliases let you reference models by short names. The defaults above are built-in; config values override them.

### Pricing overrides

```json
{
  "ai": {
    "pricing_overrides": {
      "glm-5.3": {"input_per_m_token": 1.40, "output_per_m_token": 4.40},
      "openrouter/deepseek/deepseek-v4.1-flash": {"input_per_m_token": 0.30, "output_per_m_token": 1.20}
    }
  }
}
```

Keys are bare model IDs or provider-prefixed IDs; values are USD per million tokens and win over the built-in pricing matrix. Optional `cache_read_per_m_token` / `cache_write_per_m_token` default to 0.1x / 1.25x (2x with extended TTL) of the input price.

**Deprecated: `ai.smart_routing`.** Smart routing was removed (conduit-2avx); it had never been wired, so it was a no-op. The block is still accepted and logs a one-time warning at load. `enabled`, `track_usage` and `cost_budget_daily` are ignored; `smart_routing.pricing_overrides` is still merged into `ai.pricing_overrides` (which wins on conflicts). Move overrides to `ai.pricing_overrides` and delete the block.

### Provider fields

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | yes | Identifier used by `default_provider` to select this provider |
| `type` | string | yes | Provider type: `"anthropic"` or `"openai"` |
| `api_key` | string | conditional | API key. Required unless using OAuth |
| `base_url` | string | no | Custom API base URL for local/compatible servers (e.g., Ollama) |
| `model` | string | yes | Model identifier (e.g., `"claude-sonnet-4-20250514"`, `"claude-opus-4-6"`) |
| `auth` | object | no | OAuth configuration (alternative to api_key) |
| `thinking` | object | no | Thinking control for an `openai` provider, see [Thinking](#thinking) |

### Thinking

For `openai` providers whose model reasons before it answers. Leave the block out to keep the model's or server's own setting. Self-hosted models: [reference/omlx.md](reference/omlx.md).

| Field | Type | Description |
|-------|------|-------------|
| `type` | string | `"enabled"` or `"disabled"` |
| `budget_tokens` | int | With `enabled`: most tokens to think with. `max_tokens` is raised by the same amount, so the answer keeps its room |
| `step_budget_tokens` | int | With `enabled`: the budget for a call in the middle of a run of tool calls that all worked. A new request, a failed call and a check by the gateway keep `budget_tokens`. Saves time on local models; off by default |
| `effort` | string | Sent as `reasoning_effort`, e.g. `"low"` or `"high"`; the model decides which values it takes. Works without `type` |
| `style` | string | Which request fields carry `type` and `budget_tokens`: `"zai"` or `"omlx"`. Default: `omlx` when `base_url` is on this machine, the local network or a tailnet, else `zai` |
| `send_back` | bool | Return the model's thinking with its tool calls during a turn. Default true |

### Auth (OAuth) fields

| Field | Type | Description |
|-------|------|-------------|
| `auth.type` | string | `"oauth"` or `"api_key"` |
| `auth.oauth_token` | string | OAuth access token (e.g., `"${ANTHROPIC_OAUTH_TOKEN}"`) |
| `auth.refresh_token` | string | OAuth refresh token (optional) |
| `auth.expires_at` | int64 | Token expiry unix timestamp (optional) |
| `auth.client_id` | string | OAuth client ID (optional) |
| `auth.client_secret` | string | OAuth client secret (optional) |

**Choosing API key vs OAuth:** API key is simpler — one environment variable and you're done. OAuth is used for Claude Code integration where tokens are managed by the Claude OAuth flow. If both `api_key` and `auth.oauth_token` are set, OAuth takes precedence. The `agent.identity` config controls which system prompt identity is used for each auth type.

**Multiple providers:** You can define several providers with different names and models. Only the one matching `default_provider` is used. This lets you keep configs for quick model switching:

```json
{
  "providers": [
    { "name": "sonnet", "type": "anthropic", "model": "claude-sonnet-4-20250514", "api_key": "${ANTHROPIC_API_KEY}" },
    { "name": "opus", "type": "anthropic", "model": "claude-opus-4-6", "api_key": "${ANTHROPIC_API_KEY}" }
  ],
  "default_provider": "sonnet"
}
```

### Context compaction

Automatic context compaction for long sessions. When context window usage exceeds the threshold, older messages are summarized to free up context space. Nested under `ai`.

```json
{
  "ai": {
    "compaction": {
      "enabled": true,
      "threshold": 0.70,
      "model": "claude-haiku-4-5-20251001",
      "recent_messages_to_keep": 10
    }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `compaction.enabled` | bool | `false` | Enable automatic context compaction |
| `compaction.threshold` | float | `0.70` | Context window usage fraction that triggers compaction |
| `compaction.model` | string | `"claude-haiku-4-5-20251001"` | Model for generating summaries |
| `compaction.recent_messages_to_keep` | int | `10` | Most recent messages to preserve without summarization |

### Prompt caching

Anthropic prompt caching to reduce costs on repeated requests. Nested under `ai`.

```json
{
  "ai": {
    "prompt_caching": {
      "enabled": true,
      "extended_ttl": true,
      "cache_tools": true,
      "cache_system": true,
      "cache_history": true,
      "history_breakpoint_interval": 10
    }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `prompt_caching.enabled` | bool | `false` | Master switch for prompt caching |
| `prompt_caching.extended_ttl` | bool | `false` | Use 1-hour cache TTL instead of 5-minute default |
| `prompt_caching.cache_tools` | bool | `false` | Cache tool definitions |
| `prompt_caching.cache_system` | bool | `false` | Cache system prompt |
| `prompt_caching.cache_history` | bool | `false` | Cache conversation history |
| `prompt_caching.history_breakpoint_interval` | int | `0` | Messages between history cache breakpoints |

### Provider context window override

Override the auto-detected context window size for a provider:

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `context_window` | int | `0` (auto-detect) | Override context window size in tokens per provider entry |

---

## `agent`

Controls the AI agent's personality, identity, and capabilities. Optional — if omitted the gateway works but the agent has no personality or special behaviors.

```json
{
  "agent": {
    "name": "Conduit",
    "personality": "conduit",
    "identity": {
      "oauth_identity": "You are Claude Code, Anthropic's official CLI for Claude.",
      "api_key_identity": "You are Jules, an AI assistant powered by Claude."
    },
    "capabilities": {
      "memory_recall": true,
      "tool_chaining": true,
      "skills_integration": false,
      "heartbeats": true,
      "silent_replies": true
    }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `name` | string | `"Jules"` | Agent display name, used in prompts |
| `personality` | string | `"conduit"` | Personality module to load. Currently only `"conduit"` |
| `identity.oauth_identity` | string | see above | System prompt preamble when using OAuth auth |
| `identity.api_key_identity` | string | see above | System prompt preamble when using API key auth |
| `capabilities.memory_recall` | bool | `true` | Load MEMORY.md and daily memory logs into context |
| `capabilities.tool_chaining` | bool | `true` | Allow multi-step tool use in a single turn |
| `capabilities.skills_integration` | bool | `true` | Enable skills system integration |
| `capabilities.heartbeats` | bool | `true` | Enable heartbeat task processing |
| `capabilities.silent_replies` | bool | `true` | Allow agent to reply with empty content (for background tasks) |

### History settings

Controls how conversation history is retrieved and budgeted.

```json
{
  "agent": {
    "history": {
      "max_tokens": 16000,
      "min_messages": 4,
      "max_messages": 100,
      "chars_per_token": 4
    }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `history.max_tokens` | int | `16000` | Target token budget for conversation history |
| `history.min_messages` | int | `4` | Minimum recent messages to include (even if over budget) |
| `history.max_messages` | int | `100` | Absolute cap on messages regardless of token budget |
| `history.chars_per_token` | int | `4` | Estimated characters per token for budgeting |

### Prompt scaling settings

Controls dynamic system prompt scaling for small-context models.

```json
{
  "agent": {
    "prompt_scaling": {
      "large_context_threshold": 128000,
      "prompt_budget_percent": 15,
      "chars_per_token": 4
    }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `prompt_scaling.large_context_threshold` | int | `128000` | Context window size (tokens) above which all prompt sections are included |
| `prompt_scaling.prompt_budget_percent` | int | `15` | Percentage of context window allocated to system prompt for small-context models |
| `prompt_scaling.chars_per_token` | int | `4` | Estimated characters per token for budget math |

**Interaction with `workspace`:** When `memory_recall` is true, the agent loads MEMORY.md and `memory/*.md` files from `workspace.context_dir`. When `heartbeats` is true, the agent reads HEARTBEAT.md from the same directory.

### Agent email identity

```json
{
  "agent": {
    "email": {
      "address": "conduit@example.com",
      "aliases": ["assistant@example.com"],
      "display_name": "Conduit AI"
    }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `email.address` | string | `""` | Primary email address for the agent |
| `email.aliases` | string array | `[]` | Additional email addresses the agent responds to |
| `email.display_name` | string | `""` | Display name in email headers |

### Operating principles override

Override the default operating principles injected into the system prompt:

```json
{
  "agent": {
    "identity": {
      "operating_principles": [
        "Be concise and direct",
        "Always verify before acting"
      ]
    }
  }
}
```

When omitted, the agent uses built-in defaults. Setting this replaces them entirely.

---

## `workspace`

Controls workspace context files — the agent's personality, memory, and knowledge. These files are loaded into the system prompt at the start of each conversation.

```json
{
  "workspace": {
    "context_dir": "./workspace",
    "files": {
      "core": ["SOUL.md", "USER.md", "AGENTS.md", "TOOLS.md", "IDENTITY.md", "MEMORY.md", "HEARTBEAT.md"],
      "memory": {
        "enabled": true,
        "daily_lookback_days": 2,
        "max_file_size_kb": 512
      }
    },
    "security": {
      "enforce_access_rules": true,
      "memory_main_only": true
    },
    "caching": {
      "enabled": true,
      "ttl_seconds": 300,
      "max_cache_size_mb": 50
    }
  }
}
```

### Core fields

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `context_dir` | string | `"./workspace"` | Root directory for all context files |
| `files.core` | string array | built-in list | Filenames to look for in `context_dir`, in render order. Empty = `SOUL.md`, `USER.md`, `AGENTS.md`, `TOOLS.md`, `IDENTITY.md`, `MEMORY.md`, `HEARTBEAT.md`, `BOOTSTRAP.md`. Paths outside `context_dir` are ignored |
| `files.state_file` | string | `"memory/jules-state.json"` | Session state JSON rendered as the "Session State" prompt section. Must be relative to `context_dir`, stay inside the workspace (no `..`), and end in `.json` |
| `files.state_inject` | bool | `true` | Inject the Session State section (readable from every session type) |
| `files.memory_md_inject` | bool | `true` | Inject `MEMORY.md` into Project Context (main sessions only) |

### Context files and their roles

| File | Loaded in | Purpose |
|------|-----------|---------|
| `SOUL.md` | All sessions | Agent personality and core identity |
| `USER.md` | All sessions | Information about the human user |
| `AGENTS.md` | All sessions | Operational instructions and behaviors |
| `TOOLS.md` | All sessions | Local tool usage guidance |
| `IDENTITY.md` | All sessions | Additional identity context |
| `MEMORY.md` | Main sessions only | Long-term memory (security-restricted) |
| `HEARTBEAT.md` | Main sessions only | Recurring task instructions (security-restricted) |
| `memory/*.md` | All sessions | Daily memory logs, format: `YYYY-MM-DD.md` |
| `memory/jules-state.json` | All sessions | Session state (`files.state_file`): `written_at` (RFC 3339), `working_on`, `open_loops`, `resume_hint`, rendered compactly (max ~2000 chars) with a staleness warning past 72h. Missing or malformed = no section |

All files are optional. Missing files are silently skipped. The gateway creates none of these automatically — the agent can create and update them at runtime via file tools if enabled.

### Memory settings

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `files.memory.enabled` | bool | `true` | Load daily memory logs from `memory/` subdirectory |
| `files.memory.daily_lookback_days` | int | `2` | How many days of memory logs to load (today + N-1 previous) |
| `files.memory.max_file_size_kb` | int | `512` | Skip memory files larger than this |

### Security settings

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `security.enforce_access_rules` | bool | `true` | Enable file-level access control |
| `security.memory_main_only` | bool | `true` | Restrict MEMORY.md and HEARTBEAT.md to "main" sessions |

Session types: `"main"` (direct/private conversations), `"shared"` (group chats), `"isolated"` (sub-agents). When `memory_main_only` is true, shared and isolated sessions cannot see MEMORY.md or HEARTBEAT.md — this prevents private information from leaking into group contexts.

### Cache settings

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `caching.enabled` | bool | `true` | Cache loaded context files in memory |
| `caching.ttl_seconds` | int | `300` | Cache time-to-live (5 minutes) |
| `caching.max_cache_size_mb` | int | `50` | Maximum memory for cached files |

### Interaction with `tools.sandbox`

`workspace.context_dir` and `tools.sandbox.workspace_dir` are **separate concepts** that often point to the same directory:

- **`workspace.context_dir`** — Where the agent's context files (SOUL.md, MEMORY.md, etc.) are read from. Also where the scheduler stores `cron_jobs.json` and the FTS5 indexer looks for documents to index.
- **`tools.sandbox.workspace_dir`** — The root directory that file tools (Read, Write, Edit, Glob) are sandboxed to. Tools cannot access files outside `workspace_dir` and `allowed_paths`.

If you want the agent to be able to read and write its own context files, both should point to the same directory (or `context_dir` should be within `allowed_paths`).

### Workspace summarization

AI-powered summarization of workspace files for small-context models. When context budget is tight, files are summarized instead of included in full.

```json
{
  "workspace": {
    "summary": {
      "enabled": true,
      "model": "claude-haiku-4-5-20251001",
      "target_ratio": 0.25,
      "cache_dir": ".summaries",
      "cache_ttl_hours": 168,
      "fallback_to_truncate": true
    }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `summary.enabled` | bool | `false` | Enable AI-powered summarization |
| `summary.model` | string | `"claude-haiku-4-5-20251001"` | Model for summarization |
| `summary.target_ratio` | float | `0.25` | Default compression ratio (0.25 = keep 25%) |
| `summary.cache_dir` | string | `".summaries"` | Directory for persisted summaries |
| `summary.cache_ttl_hours` | int | `168` | How long cached summaries are valid (7 days) |
| `summary.fallback_to_truncate` | bool | `true` | Use truncation if AI summarization fails |

---

## `tools`

Controls which tools are available to the AI and how they're sandboxed.

```json
{
  "tools": {
    "enabled_tools": [
      "Read", "Write", "Edit", "Bash", "Glob",
      "MemorySearch", "WebSearch", "WebFetch",
      "Message", "Tts", "Cron", "Image",
      "SessionsList", "SessionsSend", "SessionsSpawn", "SessionStatus",
      "Gateway", "UniFi"
    ],
    "max_tool_chains": 25,
    "sandbox": {
      "workspace_dir": "./workspace",
      "allowed_paths": ["./workspace", "/tmp"]
    },
    "services": {
      "brave": {
        "api_key": "${BRAVE_API_KEY}"
      },
      "tts": {
        "provider": "edge",
        "voice": "en-US-AriaNeural"
      }
    }
  }
}
```

### Core fields

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled_tools` | string array | `[]` | Tool names to enable. Only enabled tools are presented to the AI |
| `max_tool_chains` | int | `25` | Rounds of tool calls a turn may run. Your own turns and sub-agents earn more, up to four times this, while work gets finished ([docs/task-runs.md](docs/task-runs.md)) |
| `max_tool_result_chars` | int | `8192` | Maximum characters in tool result content. Outputs exceeding this are truncated |

### Available tools

The `enabled_tools` values must match the internal tool names exactly:

| Tool name | Package | Description |
|-----------|---------|-------------|
| `Read` | core | Read file contents from workspace |
| `Write` | core | Write/create files in workspace |
| `Edit` | core | Line-based file editing |
| `Bash` | core | Execute shell commands |
| `Glob` | core | List directory contents and find files |
| `MemorySearch` | core | FTS5 full-text search over workspace documents |
| `SessionsList` | core | List active sessions |
| `SessionsSend` | core | Send messages to other sessions |
| `SessionsSpawn` | core | Spawn sub-agent sessions |
| `SessionStatus` | core | Get session status and metadata |
| `Gateway` | core | Gateway operations (status, restart, config, metrics, channels, scheduler) |
| `WebSearch` | web | Web search via the Brave Search API |
| `WebFetch` | web | Fetch and parse web pages to markdown |
| `Message` | communication | Send messages to channels (Telegram, etc.) |
| `Tts` | communication | Text-to-speech generation |
| `Cron` | scheduling | Create and manage cron jobs |
| `Image` | vision | Image analysis |
| `UniFi` | infrastructure | UniFi Network/Protect device and camera management |
| `Code` | core | Experimental code mode: a Starlark script that calls other tools (off unless listed; see [Code mode](#code-mode)) |
| `Canvas` | display | Draw on a rich client's canvas (needs `surface.enabled`; see [docs/rich-client.md](docs/rich-client.md)) |
| `Widget` | display | Pin widgets and home tiles on rich clients (needs `surface.enabled`) |
| `Device` | display | List and call tools that connected rich clients declare |
| `Home` | home | List, read and (with approval) operate home devices (registered only with `home.enabled`; see [`home`](#home)) |

### Sandbox

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `sandbox.workspace_dir` | string | `"./workspace"` | Root directory for file tool operations |
| `sandbox.allowed_paths` | string array | `["./workspace", "/tmp"]` | Additional paths file tools can access |

File tools (Read, Write, Edit, Glob) are restricted to `workspace_dir` and `allowed_paths`. The Bash tool can execute commands but file operations from tools are sandboxed. If a tool tries to access a path outside these boundaries, it returns an error.

### Services

The `services` map provides tool-specific configuration. Each key is a service name, and the value is a map of settings. Environment variables are expanded in all string values.

| Service | Fields | Used by |
|---------|--------|---------|
| `brave` | `api_key` | WebSearch tool — Brave Search API key |
| `tts` | `provider`, `voice` | Tts tool — TTS engine and voice selection |

**UniFi tool** does not use `services` — it reads `UNVR_URL` and `UNVR_API_KEY` environment variables directly.

### Code mode

Code mode is experimental and off by default. It adds the `Code` tool: the model writes a short Starlark script that calls other tools and returns only the result, instead of making one tool call per round. To turn it on, add `"Code"` to `enabled_tools` alongside the tools the scripts should be able to call:

```json
{
  "tools": {
    "enabled_tools": ["Read", "Glob", "MemorySearch", "Bash", "Code"]
  }
}
```

A script can call only enabled tools, never `Code`, `Chain` or `SessionsSpawn`. Each inner call runs through the normal tool pipeline under its own name, so sandbox, policy and approval rules apply to it as to a direct call. There are no other settings yet: the limits (50 calls per script, 120 s default timeout, 600 s maximum) are fixed. After editing a live config, run `conduit config accept` before restarting. See [Code in the tools reference](reference/tools-reference.md#code) for the script API.

To turn it off, remove `"Code"` from `enabled_tools`.

### Tool chain limit

`max_tool_chains` limits how many rounds of tool calls the AI can make in a single conversation turn. This prevents runaway loops. It moves up in steps of its own size, to at most four times the value, while tasks get finished, files change and checks pass; a turn that gets nowhere stops earlier. A member's own limit does not move. Must be > 0. Values below 10 generate a warning — complex tasks may need 15-25 tool calls.

---

## `channels`

Configures external communication channels. Each channel is an adapter that connects the gateway to a messaging platform.

```json
{
  "channels": [
    {
      "name": "telegram",
      "type": "telegram",
      "enabled": true,
      "config": {
        "bot_token": "${TELEGRAM_BOT_TOKEN}"
      }
    }
  ]
}
```

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `name` | string | yes | Unique channel identifier |
| `type` | string | yes | Channel type: `"telegram"` or `"whatsapp"` |
| `enabled` | bool | yes | Whether this channel is active |
| `config` | object | yes | Channel-specific configuration (varies by type) |

### Telegram config

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `bot_token` | string | yes | Telegram Bot API token from @BotFather |
| `webhook_mode` | bool | no | Use webhooks instead of long polling (default: `false`) |
| `webhook_url` | string | conditional | Public URL for webhook mode |
| `debug` | bool | no | Enable Telegram API debug logging (default: `false`) |
| `groups` | object | no | Group chat access control. Keys are group chat IDs |
| `groups.<id>.requireMention` | bool | no | If `true`, bot only responds when @mentioned in this group |
| `groupPolicy` | string | no | `"allowlist"` — only respond in listed groups. If not set, responds in all groups |

**Telegram group access control example:**

```json
{
  "config": {
    "bot_token": "${TELEGRAM_BOT_TOKEN}",
    "groups": {
      "-1001234567890": { "requireMention": false },
      "-1009876543210": { "requireMention": true }
    },
    "groupPolicy": "allowlist"
  }
}
```

With `groupPolicy: "allowlist"`, the bot ignores messages from groups not listed. Within listed groups, `requireMention` controls whether every message triggers a response or only @mentions.

### WhatsApp config

| Field | Type | Required | Description |
|-------|------|----------|-------------|
| `session_dir` | string | no | Directory for WhatsApp session data (default: `"./sessions/whatsapp"`) |
| `adapter_path` | string | no | Path to the Node.js WhatsApp adapter script |

WhatsApp uses an external TypeScript adapter process. The session directory stores authentication state — losing it requires re-pairing with WhatsApp.

### Telegram photo vision

When a Telegram channel is enabled, incoming photos are automatically downloaded and sent to the AI as image content blocks for vision analysis. No additional configuration is needed.

**Behavior:** When a user sends a photo, Conduit downloads the highest-resolution version (up to 20 MB), detects the MIME type, and passes it inline to the AI provider. The AI can then describe or analyze the image. Captions are included as accompanying text.

- **Anthropic providers** receive native `image` content blocks (requires Claude 3+ vision models)
- **OpenAI / Ollama providers** receive `image_url` content blocks with base64 data URIs (requires vision-capable models like GPT-4o or LLaVA)
- Supported formats: JPEG, PNG, GIF, WebP
- Images are in-memory only — never stored in the database. Session history records `[Photo] caption` or `[Sent a photo]` as a text marker.
- If the AI model does not support vision, it will only see the caption text

### Interaction with tools

The `Message` tool sends messages through enabled channels. If no channels are enabled, the Message tool has no targets. Channel names in the Message tool correspond to the `name` field in the channels config.

---

## `heartbeat`

Infrastructure heartbeat — periodic system health monitoring and metrics collection. This is the low-level system heartbeat, not the agent task heartbeat.

```json
{
  "heartbeat": {
    "enabled": true,
    "interval_seconds": 30,
    "enable_metrics": true,
    "enable_events": true,
    "log_level": "info",
    "max_queue_depth": 1000
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `true` | Enable infrastructure heartbeat |
| `interval_seconds` | int | `30` | How often to collect metrics. Range: 10–3600 |
| `enable_metrics` | bool | `true` | Collect system metrics (memory, goroutines, etc.) |
| `enable_events` | bool | `true` | Track system events |
| `log_level` | string | `"info"` | Log level: `"debug"`, `"info"`, `"warn"`, `"error"` |
| `max_queue_depth` | int | `1000` | Maximum queued events before dropping. Cannot be negative |

---

## `agent_heartbeat`

Agent heartbeat — periodic task processing loop. Every N minutes, the agent reads HEARTBEAT.md for tasks, processes the alert queue, and respects quiet hours. This is distinct from the infrastructure `heartbeat` above.

```json
{
  "agent_heartbeat": {
    "enabled": true,
    "interval_minutes": 5,
    "timezone": "America/Los_Angeles",
    "quiet_enabled": true,
    "quiet_hours": {
      "start_time": "23:00",
      "end_time": "08:00"
    },
    "heartbeat_task_path": "HEARTBEAT.md",
    "enabled_task_types": ["alerts", "checks", "reports"],
    "alert_targets": [],
    "alert_retry_policy": {
      "max_retries": 3,
      "retry_interval": "5m",
      "backoff_factor": 2.0
    }
  }
}
```

### Core fields

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `true` | Enable the agent heartbeat loop |
| `interval_minutes` | int | `5` | How often the agent checks for tasks. Range: 1–60 |
| `timezone` | string | `""` (inherits top-level `timezone`; UTC if both empty) | IANA timezone for quiet hours and scheduling |
| `heartbeat_task_path` | string | `"HEARTBEAT.md"` | Path to task instructions file (relative to `workspace.context_dir`) |
| `enabled_task_types` | string array | `["alerts", "checks", "reports"]` | Which task types to process. Options: `"alerts"`, `"checks"`, `"reports"`, `"maintenance"` |
| `log_level` | string | `"info"` | Log level: `"debug"`, `"info"`, `"warn"`, `"error"` |
| `verbose_logging` | bool | `false` | Enable verbose debug logging for agent heartbeat |

### Quiet hours

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `quiet_enabled` | bool | `true` | Suppress non-critical alerts during quiet hours |
| `quiet_hours.start_time` | string | `"23:00"` | Quiet period start (HH:MM in configured timezone) |
| `quiet_hours.end_time` | string | `"08:00"` | Quiet period end (HH:MM in configured timezone) |

During quiet hours, critical/high-priority heartbeat actions are still delivered immediately. Actions marked quiet-aware are persisted to `memory/alerts/deferred.json` and delivered on the first heartbeat cycle after quiet hours end. Quiet hours can span midnight (e.g., 23:00 to 08:00).

### Alert system

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `alert_queue_path` | string | unset | **Deprecated** (warns at load). The gateway no longer processes this queue; `pending.json` belongs to `alert-flush.sh` and the HEARTBEAT.md prompt. If set, only its directory is used to place `deferred.json`. |
| `alert_targets` | array | `[]` | Validated but not currently used for routing: heartbeat messages go to the heartbeat job's target (`telegram:<chat_id>`) |
| `alert_retry_policy.max_retries` | int | `3` | Background retries after a failed live heartbeat delivery. Range: 0–10 |
| `alert_retry_policy.retry_interval` | duration | `"5m"` | Wait before the first retry |
| `alert_retry_policy.backoff_factor` | float | `2.0` | Multiplier applied to the wait after each retry. Range: 1.0–5.0 |

Heartbeat delivery goes through the gateway's channel sender (output sanitized) via a delivery registry: each destination has a circuit breaker (3 consecutive failures open it for 5 minutes, and skipped sends are not retried), and every attempt is recorded in the `alert_history` table. Retries run in the background and never block the heartbeat loop. Deferred (quiet-hours) actions are not retried in the background; they stay queued in `deferred.json` and are retried on the next cycle.

### Alert target fields

```json
{
  "alert_targets": [
    {
      "name": "admin-telegram",
      "type": "telegram",
      "config": {
        "chat_id": "123456789"
      },
      "severity": ["critical", "warning"]
    }
  ]
}
```

| Field | Type | Description |
|-------|------|-------------|
| `name` | string | Target identifier |
| `type` | string | Delivery method: `"telegram"`, `"email"`, `"slack"`, `"webhook"` |
| `config` | object | Target-specific config (e.g., `chat_id` for Telegram) |
| `severity` | string array | Which severities to route here: `"critical"`, `"warning"`, `"info"` |

### How `heartbeat` and `agent_heartbeat` differ

| | `heartbeat` | `agent_heartbeat` |
|---|---|---|
| Purpose | System health monitoring | Agent task execution |
| Frequency | Every 30 seconds | Every 5 minutes |
| What it does | Collects metrics, tracks events | Reads HEARTBEAT.md, processes alerts, runs checks |
| Requires | Nothing | `workspace.context_dir` with HEARTBEAT.md, optionally channels for alert delivery |

You typically want both enabled. The infrastructure heartbeat feeds into the monitoring system. The agent heartbeat drives the agent's autonomous task loop.

---

## `rateLimiting`

Rate limiting for the HTTP/WebSocket API. Uses a sliding window algorithm per client.

```json
{
  "rateLimiting": {
    "enabled": true,
    "anonymous": {
      "windowSeconds": 60,
      "maxRequests": 100
    },
    "authenticated": {
      "windowSeconds": 60,
      "maxRequests": 1000
    },
    "cleanupIntervalSeconds": 300
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `true` | Enable rate limiting |
| `anonymous.windowSeconds` | int | `60` | Sliding window size for unauthenticated requests |
| `anonymous.maxRequests` | int | `100` | Max requests per window for unauthenticated clients (per IP) |
| `authenticated.windowSeconds` | int | `60` | Sliding window size for authenticated requests |
| `authenticated.maxRequests` | int | `1000` | Max requests per window for authenticated clients (per token) |
| `cleanupIntervalSeconds` | int | `300` | How often to clean up expired rate limit entries |

Authenticated clients (with valid auth tokens) get a higher limit. Anonymous clients are tracked by IP address.

---

## `ssh`

Integrated SSH server that serves the BubbleTea TUI over SSH via Wish. Clients connect with any SSH client and get a full terminal chat interface.

```json
{
  "ssh": {
    "enabled": false,
    "listen_addr": ":2222",
    "host_key_path": "~/.conduit/ssh_host_key",
    "authorized_keys_path": "~/.conduit/authorized_keys"
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `false` | Enable the integrated SSH server |
| `listen_addr` | string | `":2222"` | SSH listen address (host:port) |
| `host_key_path` | string | `""` | Path to SSH host private key. Auto-generated to `~/.conduit/ssh/ssh_host_key` if empty |
| `authorized_keys_path` | string | `""` | Path to authorized_keys file for client authentication |

### SSH setup steps

1. `./bin/conduit ssh-keys init` — generates host key and creates authorized_keys file
2. `./bin/conduit ssh-keys add ~/.ssh/id_ed25519.pub` — authorize a client public key
3. Set `ssh.enabled: true` in config and restart, or run `./bin/conduit ssh-server` standalone

The SSH server uses a direct in-process client (`gateway/direct_client.go`) instead of WebSocket loopback, so it doesn't consume an API token. However, the standalone `ssh-server` command does require a `--gateway-token` flag for WebSocket connection to the gateway.

---

## `vector`

Optional vector/semantic search service for embedding-based document retrieval.

```json
{
  "vector": {
    "enabled": false,
    "path": "./gateway.vector.db",
    "chunk_size": 500,
    "embed_dims": 4096,
    "embed_provider": "tfidf",
    "openai": {
      "api_key": "${OPENAI_API_KEY}",
      "model": "text-embedding-3-small"
    }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `false` | Enable vector search |
| `path` | string | derived | Path to vector database. Defaults to `<gateway-db>.vector.db` |
| `chunk_size` | int | `500` | Maximum tokens per document chunk |
| `embed_dims` | int | `4096` | Embedding dimensions (4096 for TF-IDF, 1536 for OpenAI) |
| `embed_provider` | string | `"tfidf"` | Embedding provider: `"tfidf"` (local) or `"openai"` |

### OpenAI embeddings

| Field | Type | Description |
|-------|------|-------------|
| `openai.api_key` | string | OpenAI API key (supports `${ENV_VAR}` expansion) |
| `openai.model` | string | Embedding model (default: `"text-embedding-3-small"`) |

---

## `debug`

```json
{
  "debug": {
    "log_message_content": false,
    "verbose_logging": false
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `log_message_content` | bool | `false` | Log full message content to stdout. **Privacy risk** — do not enable in production |
| `verbose_logging` | bool | `false` | Enable verbose debug logging across all subsystems |

The `--verbose` / `-v` CLI flag also enables verbose logging and can be used instead of this config field.

---

## `stt`

Speech-to-text configuration for transcribing incoming voice messages (e.g., Telegram voice notes) into text before passing them to the AI.

```json
{
  "stt": {
    "enabled": true,
    "provider": "whisper",
    "api_key": "${OPENAI_API_KEY}",
    "model": "whisper-1"
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `false` | Enable speech-to-text transcription |
| `provider` | string | `"whisper"` | STT provider. Currently only `"whisper"` (OpenAI Whisper API) is supported |
| `api_key` | string | — | OpenAI API key (supports `${ENV_VAR}` expansion) |
| `model` | string | `"whisper-1"` | Whisper model to use for transcription |

### How it works

When a Telegram user sends a voice message:

1. The adapter downloads the OGG/OPUS audio from Telegram
2. The audio is sent to the OpenAI Whisper API for transcription
3. The transcribed text is passed to the AI as a normal message with `type=voice` metadata

If STT is not enabled, voice messages receive an automatic reply: *"Voice messages are not supported (speech-to-text not configured)."*

### Requirements

- An OpenAI API key with access to the Whisper API
- A Telegram channel configured in `channels`
- Telegram voice messages are OGG/OPUS format and up to 20 MB (within Whisper's 25 MB limit)

---

## `brain`

Tiered cognitive memory: long-term memory (SQLite-persisted), working memory (in-process per-user), and scratchpad (LIFO stack). Includes REM sleep cycle for periodic memory consolidation. See [Brain Reference](reference/brain.md) for architecture details.

```json
{
  "brain": {
    "enabled": true,
    "path": "./gateway.brain.db",
    "max_ltm_entries": 10000,
    "consolidate_threshold": 0.6,
    "evict_threshold": 0.1,
    "auto_promote": true,
    "access_weight": 0.4,
    "recency_weight": 0.4,
    "tier_weight": 0.2,
    "rem_enabled": true,
    "rem_schedule": "0 2 * * *",
    "rem_prune_age_days": 30,
    "rem_groom_with_llm": true,
    "rem_log_path": "memory/rem-log"
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `false` | Enable the brain subsystem |
| `path` | string | derived | Brain database path. Defaults to `<gateway-db>.brain.db` |
| `max_ltm_entries` | int | `10000` | Maximum long-term memory entries |
| `ltm_eviction_grace_seconds` | int | `3600` | LTM rows written/accessed this recently are never capacity-evicted (negative = only the write's own second) |
| `max_wm_entries_per_user` | int | `1000` | Per-user working-memory cap; lowest-value entries evicted, hot ones promoted to LTM first (negative = unbounded) |
| `wm_grace_period_seconds` | int | `300` | Seconds to keep working memory after session ends |
| `auto_flush_seconds` | int | `600` | Auto-flush interval for WM to LTM |
| `consolidate_threshold` | float | `0.6` | Salience threshold for auto-promoting WM to LTM |
| `evict_threshold` | float | `0.1` | Salience threshold below which LTM entries are evicted |
| `auto_promote` | bool | `true` | Auto-promote high-salience WM entries |
| `access_weight` | float | `0.4` | Salience weight for access frequency |
| `recency_weight` | float | `0.4` | Salience weight for recency |
| `tier_weight` | float | `0.2` | Salience weight for memory tier |
| `recency_decay_rate` | float | `1.0` | Decay rate for recency scoring |
| `access_count_cap` | int | `100` | Normalization cap for access counts |

### REM sleep cycle

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `rem_enabled` | bool | `true` | Enable REM sleep (requires brain `enabled`) |
| `rem_schedule` | string | `"0 2 * * *"` | Cron schedule for REM cycle |
| `rem_integration_day` | int | `0` | Day of week for deep integration (0=Sunday) |
| `rem_prune_age_days` | int | `30` | Evict memories not accessed in this many days |
| `rem_salience_decay_rate` | float | `0.1` | Salience decay per REM cycle |
| `rem_groom_with_llm` | bool | `true` | Use LLM to consolidate memories during REM |
| `rem_log_path` | string | `"memory/rem-log"` | Directory for REM cycle logs |

---

## `mqtt`

MQTT event ingest. Subscribes to topics and buffers events for the MQTT tool. See [MQTT Reference](reference/mqtt.md).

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
    "publish_allowed": false
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `false` | Enable MQTT event ingest |
| `broker_url` | string | — | MQTT broker URL. Required. Supports `${ENV_VAR}` |
| `client_id` | string | unique `conduit-<host>-<random>` per process | MQTT client identifier. Set it explicitly only if it is unique per instance; two clients with the same ID disconnect each other |
| `username` | string | `""` | MQTT username. Supports `${ENV_VAR}` |
| `password` | string | `""` | MQTT password. Supports `${ENV_VAR}` |
| `topics` | string array | — | Topic subscriptions (wildcards supported). Required |
| `qos` | int | `0` | QoS level: 0, 1, or 2 |
| `publish_allowed` | bool | `false` | Allow MQTT tool to publish messages |
| `approval.required` | bool | `true` | Each publish asks the owner for `YES <code>` in the originating chat first; non-interactive turns (cron, heartbeat, sub-agents) fail closed. `false` publishes without asking, from any origin |
| `approval.exempt` | string array | `[]` | MQTT topic filters (`+`, `#`) whose publishes skip approval while every other topic still asks, e.g. `["zigbee2mqtt/lights/#"]`. Matching is exact and case-sensitive. Exempt publishes run from any origin, cron included |
| `buffer_max_age_seconds` | int | `3600` | Max event age in buffer |
| `buffer_max_events` | int | `1000` | Max events per topic |
| `buffer_max_topics` | int | `500` | Max tracked topics |

Approval settings sit in one `approval` block per tool (`mqtt`, `pagerduty`,
`datadog`); leave it out for the default, approval on for every write:

```json
"mqtt": {"publish_allowed": true, "approval": {"exempt": ["zigbee2mqtt/lights/#"]}}
```

`update_config` can change `approval` blocks (and the Kubernetes and remote
SSH `require_approval` tiers) like any other key: the owner approves the diff,
and a change that makes a tool ask less often is marked `LOWERS HUMAN APPROVAL`
at the top of the approval prompt. See [Approval policy](reference/configuration.md#approval-policy).

---

## `home`

Home devices for rich clients: a registry of lights, switches, covers,
locks, alarm panels, thermostats, sensors and Home Assistant scenes and
scripts, shown live in `entity` nodes and switched with a tap under a
per-domain safety policy. Off by default; with `enabled` false nothing is
built. Live state and controls also need `surface.enabled` (state is sent
only for devices on a scene a client is shown) and `Canvas`/`Widget` in
`tools.enabled_tools` for the agent to draw tiles. Read at startup only (a change needs a restart). See the operator's
guide, [Home Control](reference/home.md), and the wire contract in
[docs/rich-client.md](docs/rich-client.md#home-devices).

```json
"home": {
  "enabled": true,
  "zigbee2mqtt": {"base_topic": "zigbee2mqtt"},
  "mappings": [
    {"id": "sensor.water_flow", "name": "Water flow", "topic": "acme/water/state",
     "path": "flow", "unit": "L/min", "stale_after": "10m"}
  ],
  "home_assistant": {
    "enabled": true,
    "url": "https://homeassistant.example.com:8123",
    "token": "${HA_TOKEN}",
    "read_only": true
  },
  "control": {
    "tiers": {"direct": ["light", "switch", "fan"], "confirm": ["cover", "climate", "valve"]},
    "entities": {"scene.movie_night": {"tier": "direct"}},
    "allow": ["lock.front_door"],
    "rate": {"per_entity_burst": 5, "per_entity_per_minute": 60, "global_burst": 20, "global_per_minute": 300}
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `false` | Turns home devices on. Needs `mqtt.enabled` when `zigbee2mqtt` or `mappings` is set, or when no enabled `home_assistant` source exists (startup fails otherwise). Home Assistant alone needs no MQTT |
| `zigbee2mqtt` | object | absent | The zigbee2mqtt source. Absent or `null`: none |
| `zigbee2mqtt.base_topic` | string | `zigbee2mqtt` | zigbee2mqtt's base topic; no `+` or `#`. The gateway subscribes to `<base_topic>/#` itself (feed-only) |
| `zigbee2mqtt.max_devices_bytes` | int | `0` (= 8 MiB) | Cap on the retained `bridge/devices` message; negative is an error |
| `zigbee2mqtt.name` | string | `zigbee2mqtt` | Source name |
| `zigbee2mqtt.priority` | int | `0` | When two sources report one id, the higher priority wins |
| `mappings` | array | `[]` | Plain MQTT topics turned into read-only sensors; at most 500, unique ids |
| `mappings[].id` | string | required | `sensor.*` or `binary_sensor.*` |
| `mappings[].name` | string | `""` | Display name |
| `mappings[].topic` | string | required | One exact topic, no `+`, `#` or NUL, at most 256 bytes. Subscribed by the gateway (feed-only) |
| `mappings[].path` | string | `""` (whole payload) | Dot path into a JSON payload, at most 8 segments of letters, digits, `_`, `-` |
| `mappings[].unit` | string | `""` | Unit of the state |
| `mappings[].device_class` | string | `""` | Passed to clients as an attribute |
| `mappings[].binary` | object | absent | `{"on": "...", "off": "..."}`, two different values. Required for `binary_sensor`, refused for `sensor` |
| `mappings[].area` | string | `""` | Room name shown with the entity |
| `mappings[].stale_after` | duration | `0` (never) | Go duration (`10m`); without a message for that long the sensor shows unavailable |
| `home_assistant` | object | absent | The Home Assistant source. Absent or `null`: none |
| `home_assistant.enabled` | bool | `false` | Turns the source on |
| `home_assistant.url` | string | required when enabled | `http` or `https` with a host; no user info, query or fragment. Write it literally, not as `${VAR}`: it decides where the token and every command go. `http` logs a warning and the health check warns |
| `home_assistant.token` | string | required when enabled | Long-lived access token. Write `${HA_TOKEN}` and put the value in `secrets_file` or the environment. Empty is a load error (for CLI commands that load the config too); `[redacted]` is refused |
| `home_assistant.ca_file` | string | `""` | Extra PEM CA for a private CA. Certificates are always verified |
| `home_assistant.zigbee` | string | `zigbee2mqtt` | `zigbee2mqtt`: skip devices Home Assistant discovered from zigbee2mqtt (the zigbee2mqtt source commands them). `home_assistant`: take them; refused together with `home.zigbee2mqtt` |
| `home_assistant.domains` | string[] | all | Narrows the domains taken, from: light, switch, fan, cover, lock, climate, alarm_control_panel, binary_sensor, scene, script, sensor |
| `home_assistant.exclude` | string[] | `[]` | Entity id globs (`a-z 0-9 _ . *`, 1-128 characters each, at most 100) never taken |
| `home_assistant.include_diagnostic` | bool | `false` | Also take `entity_category: diagnostic` entities |
| `home_assistant.max_entities` | int | `0` (= 2000) | At most this many entities, at most 4000; taken in the domain order above, then by id |
| `home_assistant.read_only` | bool | `false` | States only: no Home Assistant entity is controllable |
| `home_assistant.priority` | int | `0` | Registry priority; at 0 an id also reported by an MQTT source keeps the MQTT source |
| `home_assistant.name` | string | `home_assistant` | Source name; lowercase letters and `_` |
| `control.tiers.direct` | string[] | `light`, `switch`, `fan`, `media_player` | Domains a tap acts on at once. A list given replaces the default |
| `control.tiers.confirm` | string[] | `cover`, `climate`, `valve` | Domains whose every command asks first. `scene` and `script` are confirm whenever no list names them |
| `control.tiers.locked` | string[] | `lock`, `alarm_control_panel` | Ask first, and only entities on `allow` are controllable. `lock` and `alarm_control_panel` are always locked: listing them elsewhere is an error |
| `control.entities` | object | `{}` | Per-entity tier: `{"<id>": {"tier": "direct"\|"confirm"\|"locked"}}`. Locks and alarms only `locked`; sensors none |
| `control.allow` | string[] | `[]` | Locked-tier entity ids that may be controlled (still with a confirmation; disarm also asks for the code) |
| `control.rate.per_entity_burst` | int | `5` | Commands at once per entity (0 = default, negative is an error) |
| `control.rate.per_entity_per_minute` | int | `60` | Sustained commands per entity |
| `control.rate.global_burst` | int | `20` | Commands at once across all entities |
| `control.rate.global_per_minute` | int | `300` | Sustained commands across all entities |

A domain no list names is `confirm` when its source can command it.
`sensor` and `binary_sensor` take no tier. The whole section is checked at
load, so a mistake fails at startup with the key named.

**MQTT keys that interact.** `mqtt.publish_allowed` must be `true` for
zigbee2mqtt commands (without it those entities are read-only and the
`home` health check warns). `mqtt.approval.exempt` decides two things: an
`action` node's fixed MQTT publish is sent directly only for an exempt
topic, and the agent's `Home` tool skips the approval prompt for a `direct`
zigbee2mqtt device only when its `<base>/<name>/set` topic is exempt (in a
live conversation). Exempt exact topics. `mqtt.approval` does not apply to
the owner's taps on `entity` nodes: the tiers do.

**update_config.** `home.enabled`, everything under `home.control` and
everything under `home.home_assistant` are refused outright, even with the
owner's approval, like `tool_policy`. Other `home` keys can be changed with
approval and are flagged security-sensitive. Edit the refused keys in the
file and run `conduit config accept`.

---

## `cameras`

UniFi Protect cameras for rich clients: a camera list, snapshots and an
on-demand live stream the gateway relays as HLS. Needs a binary built with
the `with_unifi` tag. See [Rich client: Cameras](docs/rich-client.md#cameras).

```json
{
  "cameras": {
    "enabled": true,
    "url": "https://nvr.example.com",
    "api_key": "${UNVR_API_KEY}",
    "quality": "medium",
    "max_streams": 3
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `false` | Turn the camera relay on |
| `url` | string | — | Address of the UniFi console. Required. Supports `${ENV_VAR}` |
| `api_key` | string | — | Protect integration API key. Required. Supports `${ENV_VAR}` |
| `username` | string | — | A local, view-only user of the console, for [recorded video](docs/rich-client.md#recorded-video); without it there is none. Supports `${ENV_VAR}` |
| `password` | string | — | That user's password. Must be a `${ENV_VAR}` reference; a written-out one is refused |
| `insecure_tls` | bool | `false` | Skip certificate verification, for a console with a self-signed certificate |
| `ca_file` | string | `""` | PEM bundle that signs the console's certificate, instead of `insecure_tls` |
| `quality` | string | `"medium"` | Stream quality to relay: `high`, `medium` or `low` |
| `max_streams` | int | `3` | Live streams relayed at once, at most 8. One more viewer of a running stream costs nothing |
| `idle_timeout_seconds` | int | `30` | A relay stops this long after its last request |
| `snapshot_cache_seconds` | int | `2` | How long one snapshot is reused for every client |
| `no_audio` | bool | `false` | Relay the picture without the camera's sound. By default sound is relayed when the camera sends AAC or Opus |

---

## `push`

Apple push notifications for the owner's Aegis apps: the gateway is the
APNs provider. Nothing is sent until an app registers its device. See
[Push notifications](docs/push.md). The whole section is the owner's:
`update_config` refuses it and the config editor locks it.

```json
{
  "push": {
    "enabled": true,
    "apns": {
      "team_id": "${APNS_TEAM_ID}",
      "topics": ["com.example.aegis.ios"],
      "sandbox": {"key_id": "${APNS_KEY_ID}", "key_file": "/etc/conduit/apns/AuthKey_KEY1234567.p8"},
      "production": {"key_id": "${APNS_KEY_ID}", "key_file": "/etc/conduit/apns/AuthKey_KEY1234567.p8"}
    }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `false` | Turn the provider on |
| `apns.team_id` | string | — | The 10-character Apple Team ID. Required when enabled. Supports `${ENV_VAR}` |
| `apns.topics` | string[] | — | App bundle ids the gateway sends to; a registration for any other is refused. Supports `${ENV_VAR}` |
| `apns.sandbox` | object | — | `{key_id, key_file}` for development builds |
| `apns.production` | object | — | `{key_id, key_file}` for TestFlight and App Store builds. At least one of the two is required |
| `apns.*.key_id` | string | — | The key's 10-character Key ID. Supports `${ENV_VAR}` |
| `apns.*.key_file` | string | — | Path to the `.p8` file; must be a regular file nobody but the gateway's user can read |
| `escalate_after_seconds` | int | `20` | How long an approval waits while an app is in front before the phone is told anyway (5-300) |
| `reply_after_seconds` | int | `30` | A reply that took longer than this is pushed when no app is in front (0-3600; 0 = every reply) |
| `max_devices_per_principal` | int | `8` | Registered installs per principal (1-32) |
| `kinds` | object | all on | Turn kinds off gateway-wide: `approval`, `question`, `reply`, `notify`, `relay` |

A key that does not load leaves that environment off; the gateway still
starts and `GET /api/status` shows a `push` check.

---

## `plugins`

External programs that add tools to the agent. Each entry names an
executable that speaks the Conduit plugin protocol; its tools are
registered as `<name>_<tool>` and enabled without `tools.enabled_tools`.
Protocol, security model and authoring guide: [docs/plugins.md](docs/plugins.md).

```json
"plugins": {
  "entries": [
    {
      "name": "acme",
      "path": "~/.local/bin/acme",
      "env": { "ACME_HOME": "${HOME}/acme" },
      "timeout_seconds": 30
    }
  ]
}
```

| Key | Default | Meaning |
|-----|---------|---------|
| `entries[].name` | required | 1-24 lower-case letters and digits; must match the plugin's manifest |
| `entries[].path` | required | Absolute path (`~/` allowed); a regular file that group/others cannot write |
| `entries[].args` | `["conduit"]` | Arguments before the protocol verb |
| `entries[].env` | none | Extra environment (`${VAR}` expanded); the gateway's own environment is not passed on beyond PATH, HOME, USER, LANG, TZ, TMPDIR |
| `entries[].dir` | executable's directory | Working directory |
| `entries[].timeout_seconds` | 30 | Per-call bound, 1-300 |
| `entries[].tools` | all | Only register these tools |
| `entries[].trusted_output` | false | Skip the untrusted-content envelope around results |
| `entries[].tiles` | none | Views shown as home tiles `plugin.<name>.<view>`, at most 16, each declared by the manifest ([docs/plugins.md](docs/plugins.md), Home tiles) |
| `entries[].ingest` | none | `{"tool", "max_bytes"}`: `POST /api/plugins/<name>/ingest` (owner tokens) hands the body to that tool with no agent turn; `max_bytes` 1 MiB by default, at most 4 MiB; the plugin's answer (`data`) may be up to 1 MiB ([docs/plugins.md](docs/plugins.md), Ingest) |
| `entries[].query` | none | `{"tool", "max_bytes"}`: `POST /api/plugins/<name>/query` (owner tokens) hands the body to that read tool with no agent turn and answers its `data`; the tool must be declared `effect: "read"`; `max_bytes` 1 MiB by default, at most 4 MiB ([docs/plugins.md](docs/plugins.md), Query) |
| `entries[].device_tools` | none | Tools the owner's devices may call by name, at most 32: `POST /api/plugins/<name>/call/<tool>` (owner tokens), with no agent turn; the plugin's manifest must let `device` call each ([docs/plugins.md](docs/plugins.md), Device tools) |
| `entries[].private_data` | false | A directory `<data_dir>/plugin-data/<name>` (0700) named to the plugin as `CONDUIT_PLUGIN_DATA`; refused to the agent's file tools and Bash, left out of backups unless the entry sets `backup` or `--include-plugin-data` is given ([docs/plugins.md](docs/plugins.md), Private data) |
| `entries[].backup` | false | Keep this plugin's `plugin-data/<name>` in `conduit backup create` and the scheduled backup (databases as snapshots); only for an entry with `private_data`, otherwise the config is refused ([docs/plugins.md](docs/plugins.md), Private data) |
| `entries[].reads` | none | The owner's consent for this plugin to be given other plugins' data, as `"<plugin>.<tool>"` (at most 32): the gateway reads those shared tools for it before a call or view that needs them ([docs/plugins.md](docs/plugins.md), Reading another plugin) |
| `entries[].disabled` | false | Keep the entry, do not load it |

At most 32 entries. A plugin that cannot be loaded (missing file, bad
manifest, timeout) is logged and skipped, and the `plugins` check of
`GET /api/status` warns; the gateway still starts. `conduit plugins list`
shows each plugin's state.

**update_config.** Every `plugins` key is refused outright, even with the
owner's approval: an entry names a program the gateway runs. Edit the file
and run `conduit config accept`.

---

## `kubernetes`

Kubernetes cluster management. See [Kubernetes Reference](reference/kubernetes.md).

```json
{
  "kubernetes": {
    "enabled": true,
    "clusters": [
      {
        "name": "prod",
        "kubeconfig_path": "~/.kube/config",
        "context": "prod-context",
        "allowed_namespaces": ["default", "app"],
        "safety_level": "read"
      }
    ],
    "defaults": { "namespace": "default", "safety_level": "read" }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `false` | Enable Kubernetes tools |
| `clusters[].name` | string | required | Unique cluster identifier |
| `clusters[].kubeconfig_path` | string | required | Path to kubeconfig. Supports `~/` |
| `clusters[].context` | string | `""` | Kubeconfig context (empty = current) |
| `clusters[].allowed_namespaces` | string array | `[]` | Restrict to these namespaces (empty = all) |
| `clusters[].safety_level` | string | `"read"` | `"read"`, `"modify"`, or `"dangerous"` |
| `require_approval` | string array | `["dangerous"]` | Tiers that need a human `YES <code>` approval; `[]` disables |
| `approval_timeout` | duration | `"5m"` | How long an approval prompt stays valid (e.g. `"10m"`); capped at 1h |

---

## `pagerduty`

PagerDuty integration. See [SRE Tools Reference](reference/sre-tools.md).

```json
{
  "pagerduty": {
    "enabled": true,
    "api_token": "${PAGERDUTY_API_TOKEN}",
    "default_service_id": "PXXXXXX",
    "default_escalation_policy_id": "PXXXXXX",
    "rate_limit_rps": 5.0
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `false` | Enable PagerDuty integration |
| `api_token` | string | — | PagerDuty API token. Required. Supports `${ENV_VAR}` |
| `default_service_id` | string | `""` | Default service for creating incidents |
| `default_escalation_policy_id` | string | `""` | Default escalation policy |
| `base_url` | string | `"https://api.pagerduty.com"` | API base URL |
| `rate_limit_rps` | float | `5.0` | Max API requests per second |
| `approval.required` | bool | `true` | Write actions (`acknowledge`, `snooze`, `add_note`, `resolve`, `trigger`) ask the owner for `YES <code>` first; non-interactive turns fail closed. `false` runs them without asking |
| `approval.exempt` | string array | `[]` | Write actions that skip approval, e.g. `["acknowledge", "add_note"]`; the rest still ask. Exempt actions run from any origin |

---

## `datadog`

Datadog integration. See [SRE Tools Reference](reference/sre-tools.md).

```json
{
  "datadog": {
    "enabled": true,
    "api_key": "${DD_API_KEY}",
    "app_key": "${DD_APP_KEY}",
    "site": "datadoghq.com",
    "rate_limit_rps": 5.0
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `false` | Enable Datadog integration |
| `api_key` | string | — | Datadog API key. Required. Supports `${ENV_VAR}` |
| `app_key` | string | — | Datadog app key. Required. Supports `${ENV_VAR}` |
| `site` | string | `"datadoghq.com"` | Datadog site |
| `rate_limit_rps` | float | `5.0` | Max API requests per second |
| `approval.required` | bool | `true` | `mute_monitor` and `unmute_monitor` ask the owner for `YES <code>` first (`confirmed=true` is still required); non-interactive turns fail closed. `false` runs them without asking |
| `approval.exempt` | string array | `[]` | `mute_monitor` and/or `unmute_monitor` to skip approval; the other still asks. Exempt actions run from any origin |

---

## `remote_ssh`

Remote SSH execution with security tiers. Requires a `with_ssh` build, `"Ssh"` in `tools.enabled_tools`, and host keys in known_hosts; see [Enabling Remote Execution](reference/remote-ssh.md#enabling-remote-execution). Duration fields take strings such as `"30s"` or `"5m"` (integers are read as nanoseconds for older configs).

```json
{
  "remote_ssh": {
    "enabled": true,
    "hosts": [
      {
        "name": "web-1",
        "hostname": "10.0.1.10",
        "user": "deploy",
        "identity_file": "~/.ssh/id_ed25519",
        "groups": ["web-servers"],
        "security_tier": "modify"
      }
    ],
    "defaults": { "port": 22, "user": "deploy", "connect_timeout": "30s" },
    "security": { "default_tier": "dangerous", "allow_subshells": false },
    "audit": { "enabled": true, "log_path": "logs/ssh_audit.jsonl" }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `false` | Enable remote SSH |
| `hosts[].name` | string | required | Unique host identifier |
| `hosts[].hostname` | string | required | DNS name or IP |
| `hosts[].security_tier` | string | `""` | `"read"`, `"modify"`, `"dangerous"`, `"blocked"` |
| `security.default_tier` | string | `"dangerous"` | Tier for unclassified commands |
| `security.allow_subshells` | bool | `false` | Permit `$()` substitution |
| `audit.enabled` | bool | `true` | Enable command audit logging |

See [Remote SSH Reference](reference/remote-ssh.md) for the complete field list.

---

## `websocket`

```json
{ "websocket": { "max_message_size": 1048576 } }
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `max_message_size` | int64 | `1048576` (1 MB) | Max incoming WebSocket message size in bytes, after decompression |
| `compression` | bool | `true` | Offer permessage-deflate (RFC 7692, no context takeover) to clients that ask. Frames under 512 bytes are sent uncompressed. Restart to apply |

---

## `diagnostics`

```json
{ "diagnostics": { "require_auth": true, "health_public": true } }
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `require_auth` | bool | `true` | Require auth for `/metrics`, `/diagnostics`, `/prometheus` |
| `health_public` | bool | `true` | Allow unauthenticated `/health` access |

---

## `logging`

```json
{ "logging": { "level": "info", "format": "text" } }
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `level` | string | `"info"` | Min log level: `"debug"`, `"info"`, `"warn"`, `"error"` |
| `format` | string | `"text"` | Output format: `"text"` or `"json"` |

---

## `auth`

Token authentication. Separate from `rateLimiting.auth`.

```json
{ "auth": { "token_secret": "${CONDUIT_TOKEN_SECRET}" } }
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `token_secret` | string | random | HMAC key for hashing auth tokens. If empty, a random key is generated at startup and tokens won't survive restarts. Generate with: `openssl rand -hex 32` |

---

## `tui`

Terminal UI shell escape configuration.

```json
{
  "tui": {
    "shell_escape": {
      "enabled": true,
      "allow_ssh": false,
      "command_allowlist": ["git ", "ls", "cat "],
      "command_blocklist": [],
      "use_default_blocklist": true
    }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `shell_escape.enabled` | bool | `true` (local), `false` (SSH) | Enable `!` shell escape in TUI |
| `shell_escape.allow_ssh` | bool | `false` | Allow shell escape over SSH |
| `shell_escape.command_allowlist` | string array | `[]` | If non-empty, only matching prefixes allowed |
| `shell_escape.command_blocklist` | string array | `[]` | Blocked command prefixes |
| `shell_escape.use_default_blocklist` | bool | `true` | Include default dangerous command blocklist |

---

## `allowed_origins`

Top-level WebSocket CORS setting.

```json
{ "allowed_origins": ["https://chat.example.com"] }
```

When empty (default), only same-origin and localhost connections are permitted.

---

## `tls`

Optional HTTPS listener for rich clients (off by default). Full description in [docs/rich-client.md](docs/rich-client.md#tls).

| Field | Default | Description |
|---|---|---|
| `enabled` | `false` | Turn the listener on |
| `port` | `18790` | HTTPS port (ACME's challenge needs 443) |
| `mode` | `self_signed` | `self_signed` (kept under `<data_dir>/tls`, clients pin its fingerprint: `conduit tls show`), `files` (`cert_file`, `key_file`, reloaded) or `acme` (`acme.domains`, `acme.email`, `acme.directory_url`) |
| `hosts` | | Extra names and addresses on the self-signed certificate (localhost and the host name are always there); take effect when it is created or regenerated |
| `keep_plain` | `false` | With TLS on, the plain `port` listener binds loopback only unless this is `true` |

## `lan`

What rich clients are told about reaching the gateway on the local network instead of through the tailnet. It opens no listener. Full description in [docs/rich-client.md](docs/rich-client.md#local-network-route).

| Field | Default | Description |
|---|---|---|
| `enabled` | `true` | `false` tells clients nothing and turns `POST /api/identity` off |
| `addresses` | | Up to 8 IP addresses or host names to offer, without scheme or port. Empty: the private addresses of this machine's interfaces, without tailnet, container and virtual ones. Set it when the gateway runs in a container |

Offered are `https` addresses with `tls.enabled`, and `http` ones only while the plain listener is open to other machines. `tailnet.allowed_tags` and `tailnet.allowed_logins` do not cover these listeners: they are checked for tailnet connections only.

## `threads`

Thread sync for rich clients and retention of archived threads: `archive_retention_days` (90), `member_max_retention_days` (0 = no bound), `deletion` (`off`, the default: nothing is deleted; `verbatim`; `on`), `summary_review_days` (7), `memo_max_calls_per_run` (200), `memo_daily_usd` (1.00), `memo_model`. `deletion` and `summary_review_days` can only be changed by editing the file and running `conduit config accept`. The table with every rule is in [reference/configuration.md](reference/configuration.md#threads); the protocol in [docs/rich-client.md](docs/rich-client.md#threads).

## `maintenance`

Housekeeping: session cleanup (`retention_days` 30, `prunable_prefixes`, `batch_size`, `backup_dir`, `keep_backups` 3), the in-process scheduler (`scheduler.enabled`, off by default; `window`, `task_timeout`, `run_budget`, per-task `tasks.<name>.every/enabled/policy`), report thresholds (`warnings.*`), `housekeeping.cli_tasks`, scheduled backups (`backups.dir`, off while empty; `every`, `keep_daily/weekly/monthly`, `max_total_gb`, `no_secrets`) and retention ages (`retention.brain_archive_days` 180, `alert_history_days` 365, `dlq_days` 30, `sessions`). Every deleting task added by housekeeping starts as `report` or `off` and deletes only once its `scheduler.tasks.<name>.policy` is `on`. `update_config` refuses `backups.dir`, `backups.no_secrets`, every `retention.*` key and the retention tasks' policies. Field table: [reference/configuration.md](reference/configuration.md#maintenance); behaviour: [docs/housekeeping.md](docs/housekeeping.md).

## Use-Case Recipes

### Headless AI chatbot (no tools, no channels)

For a minimal WebSocket-only chatbot:

```json
{
  "port": 18789,
  "database": { "path": "./gateway.db" },
  "ai": {
    "default_provider": "anthropic",
    "providers": [{
      "name": "anthropic",
      "type": "anthropic",
      "api_key": "${ANTHROPIC_API_KEY}",
      "model": "claude-sonnet-4-20250514"
    }]
  },
  "tools": { "enabled_tools": [], "sandbox": { "workspace_dir": "./workspace", "allowed_paths": [] } },
  "channels": []
}
```

### AI assistant with file tools + memory

Add workspace context and file tools so the agent has a personality and can read/write files:

```json
{
  "port": 18789,
  "database": { "path": "./gateway.db" },
  "ai": {
    "default_provider": "anthropic",
    "providers": [{
      "name": "anthropic",
      "type": "anthropic",
      "api_key": "${ANTHROPIC_API_KEY}",
      "model": "claude-sonnet-4-20250514"
    }]
  },
  "agent": {
    "name": "Conduit",
    "personality": "conduit",
    "capabilities": { "memory_recall": true, "tool_chaining": true, "heartbeats": false, "skills_integration": false, "silent_replies": true }
  },
  "workspace": {
    "context_dir": "./workspace"
  },
  "tools": {
    "enabled_tools": ["Read", "Write", "Edit", "Bash", "Glob", "MemorySearch"],
    "sandbox": {
      "workspace_dir": "./workspace",
      "allowed_paths": ["./workspace", "/tmp"]
    }
  },
  "channels": []
}
```

Then create `./workspace/SOUL.md` with the agent's personality.

### Telegram bot

Add a Telegram channel to the above:

```json
{
  "channels": [
    {
      "name": "telegram",
      "type": "telegram",
      "enabled": true,
      "config": {
        "bot_token": "${TELEGRAM_BOT_TOKEN}"
      }
    }
  ]
}
```

Requires: `TELEGRAM_BOT_TOKEN` environment variable. Create a bot via @BotFather on Telegram.

To enable voice message transcription, add the [`stt`](#stt) section alongside channels:

```json
{
  "stt": {
    "enabled": true,
    "api_key": "${OPENAI_API_KEY}",
    "model": "whisper-1"
  }
}
```

To restrict which groups the bot responds in:

```json
{
  "config": {
    "bot_token": "${TELEGRAM_BOT_TOKEN}",
    "groups": {
      "-1001234567890": { "requireMention": false }
    },
    "groupPolicy": "allowlist"
  }
}
```

### Web search enabled

Add web search and fetch tools with Brave API:

```json
{
  "tools": {
    "enabled_tools": ["...", "WebSearch", "WebFetch"],
    "services": {
      "brave": {
        "api_key": "${BRAVE_API_KEY}"
      }
    }
  }
}
```

Requires a Brave Search API key (here via `BRAVE_API_KEY`). Without one, WebSearch returns an error; there is no Anthropic-search fallback.

### SSH access

Enable the integrated SSH server:

```json
{
  "ssh": {
    "enabled": true,
    "listen_addr": ":2222",
    "host_key_path": "~/.conduit/ssh_host_key",
    "authorized_keys_path": "~/.conduit/authorized_keys"
  }
}
```

Before starting, run:
```bash
./bin/conduit ssh-keys init
./bin/conduit ssh-keys add ~/.ssh/id_ed25519.pub
```

### Agent heartbeat with Telegram alerts

Enable the agent task loop with alert delivery to Telegram:

```json
{
  "agent_heartbeat": {
    "enabled": true,
    "interval_minutes": 5,
    "timezone": "America/New_York",
    "quiet_enabled": true,
    "quiet_hours": { "start_time": "22:00", "end_time": "07:00" },
    "heartbeat_task_path": "HEARTBEAT.md",
    "enabled_task_types": ["alerts", "checks", "reports"],
    "alert_targets": [
      {
        "name": "admin",
        "type": "telegram",
        "config": { "chat_id": "${TELEGRAM_ADMIN_CHAT_ID}" },
        "severity": ["critical", "warning", "info"]
      }
    ],
    "alert_retry_policy": {
      "max_retries": 3,
      "retry_interval": "5m",
      "backoff_factor": 2.0
    }
  }
}
```

Requires: Telegram channel enabled, `HEARTBEAT.md` in workspace directory.

### UniFi device management

Enable the UniFi tool for network/camera management:

```json
{
  "tools": {
    "enabled_tools": ["...", "UniFi"]
  }
}
```

Requires environment variables (not config):
```bash
export UNVR_URL="https://192.168.1.1"
export UNVR_API_KEY="your-unifi-api-key"
```

### Full production config

See [configs/examples/config.example.json](configs/examples/config.example.json) for a fuller example, [DEPLOYMENT.md](DEPLOYMENT.md) for running it in production and [UPGRADING.md](UPGRADING.md) for the switches that are off by default.

### Skills system

Enable custom skills from SKILL.md files:

```json
{
  "agent": {
    "capabilities": { "skills_integration": true }
  },
  "skills": {
    "enabled": true,
    "search_paths": ["./workspace/skills"],
    "execution": {
      "timeout_seconds": 30,
      "environment": {},
      "allowed_actions": {}
    },
    "cache": {
      "enabled": true,
      "ttl_seconds": 3600
    }
  }
}
```

Each skill directory must contain a `SKILL.md` file. The skills system discovers executable scripts (.sh, .py, .js) and reference files in each skill directory. Skills are exposed to the AI as additional tools.

#### `skills.gog` (built-in gog/email skill)

The `gog` / `email` skills build `gog gmail ...` commands in Go rather than from SKILL.md. Their settings are optional. Any field you leave unset keeps its legacy default, so existing configs behave the same. Owner-account sends need human approval in the originating channel, and `owner_aliases` decides which identities count as the owner. Changing that list changes what is gated.

```json
"skills": {
  "gog": {
    "binary": "/usr/local/bin/gog",
    "owner_account_env": "GOG_ACCOUNT",
    "agent_account_env": "AGENT_ACCOUNT",
    "owner_aliases": ["owner", "owner@example.com"],
    "agent_aliases": ["agent", "agent@example.com"],
    "env_files": ["~/.conduit-secrets.env"],
    "cleanup_script": "scripts/hygiene-junk-sweep.sh"
  }
}
```

| Field | Default | Description |
|-------|---------|-------------|
| `binary` | `gog` resolved on `PATH` at startup | gog executable |
| `owner_account_env` | `GOG_ACCOUNT` | Env var holding the owner's account. Only this expansion and the agent's are ever passed to `--account` |
| `agent_account_env` | `JULES_ACCOUNT` | Env var holding the agent's own account |
| `owner_aliases` | legacy built-in list | `account`/`from`/`inbox` values that select the owner (sends are approval-gated) |
| `agent_aliases` | legacy built-in list | Values that select the agent account. Sends default to the agent |
| `env_files` | `~/ocgo/.ocgo-secrets.env`, `~/.conduit-secrets.env` | Shell env files sourced before each command. The first one that exists wins. Relative paths resolve against `workspace.context_dir` |
| `cleanup_script` | `scripts/hygiene-junk-sweep.sh` | Script run by the `cleanup` action. Relative paths resolve against `workspace.context_dir` |

Discovered skills are registered in the tool registry as `skill_<name>` tools (`registerSkillTools`), plus per-action wrappers unless `generate_action_tools` is `false`.

### Vector/semantic search

Enable vector-based document search with TF-IDF (local, no API):

```json
{
  "vector": {
    "enabled": true,
    "embed_provider": "tfidf",
    "chunk_size": 500
  }
}
```

Or with OpenAI embeddings for higher quality:

```json
{
  "vector": {
    "enabled": true,
    "embed_provider": "openai",
    "embed_dims": 1536,
    "openai": {
      "api_key": "${OPENAI_API_KEY}",
      "model": "text-embedding-3-small"
    }
  }
}
```

### Using a secrets file

Keep API keys out of your config by using a secrets file:

```json
{
  "secrets_file": "~/.conduit/secrets",
  "ai": {
    "providers": [{
      "api_key": "${ANTHROPIC_API_KEY}"
    }]
  }
}
```

Then in `~/.conduit/secrets`:
```
ANTHROPIC_API_KEY=sk-ant-...
TELEGRAM_BOT_TOKEN=123456:ABC...
```

### Local/compatible API servers

Use a local model server (like Ollama) with the OpenAI-compatible endpoint:

```json
{
  "ai": {
    "providers": [{
      "name": "local",
      "type": "openai",
      "base_url": "http://localhost:11434/v1",
      "model": "llama3.2"
    }]
  }
}
```

Reasoning models on oMLX: [reference/omlx.md](reference/omlx.md).
