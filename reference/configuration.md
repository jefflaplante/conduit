# Configuration Reference

Complete reference for Conduit Go Gateway configuration.

## Overview

Configuration is loaded from JSON files with support for:
- Environment variable expansion: `${ENV_VAR}` (braced form only — bare `$name` and `$$` are kept literally; write `$${ENV_VAR}` for a literal `${ENV_VAR}`). See [guides/ENV_AND_SECRETS.md](guides/ENV_AND_SECRETS.md).
- Default values: `${ENV_VAR:-default}`
- Multiple config files for different environments

## Full Configuration Example

```json
{
  "port": 18789,
  "database": "./gateway.db",
  "allowed_origins": [],

  "ai": {
    "default_provider": "anthropic",
    "providers": [
      {
        "name": "anthropic",
        "type": "anthropic",
        "api_key": "${ANTHROPIC_API_KEY}",
        "model": "claude-3-5-sonnet-20241022"
      },
      {
        "name": "opus46",
        "type": "anthropic",
        "api_key": "${ANTHROPIC_API_KEY}",
        "model": "claude-opus-4-6"
      }
    ]
  },

  "agent": {
    "name": "Conduit",
    "personality": "helpful assistant",
    "email": {
      "address": "agent@example.com",
      "aliases": ["assistant@example.com"],
      "display_name": "Conduit Assistant"
    },
    "capabilities": ["code", "research", "analysis"]
  },

  "workspace": {
    "context_dir": "./workspace",
    "memory_file": "MEMORY.md",
    "core_files": ["MEMORY.md", "PREFERENCES.md"],
    "cache_ttl_seconds": 300
  },

  "tools": {
    "enabled_tools": [
      "Read", "Write", "Edit", "Bash", "Glob",
      "MemorySearch", "WebSearch", "WebFetch",
      "Message", "Cron", "Chain", "Gateway", "Brain"
    ],
    "max_chain_depth": 10,
    "sandbox": {
      "enabled": true,
      "workspace_dir": "./workspace",
      "allowed_paths": ["./workspace", "/tmp"]
    }
  },

  "search": {
    "default_strategy": "anthropic",
    "brave_api_key": "${BRAVE_API_KEY}",
    "cache_ttl_minutes": 15,
    "max_results": 5
  },

  "channels": [
    {
      "name": "telegram",
      "type": "telegram",
      "enabled": true,
      "config": {
        "bot_token": "${TELEGRAM_BOT_TOKEN}",
        "webhook_mode": false
      }
    }
  ],

  "ssh": {
    "enabled": true,
    "listen_addr": ":2222",
    "host_key_path": "~/.conduit/ssh_host_key",
    "authorized_keys_path": "~/.conduit/authorized_keys"
  },

  "auth": {
    "rate_limits": {
      "anonymous": {
        "requests_per_minute": 100,
        "endpoints": ["/health"]
      },
      "authenticated": {
        "requests_per_minute": 1000,
        "applies_to_all": true
      }
    }
  },

  "heartbeat": {
    "enabled": true,
    "interval_seconds": 30,
    "timeout_seconds": 5
  },

  "agent_heartbeat": {
    "enabled": true,
    "interval_minutes": 5,
    "quiet_hours": {
      "start": "23:00",
      "end": "08:00",
      "timezone": "America/Los_Angeles"
    }
  },

  "brain": {
    "enabled": true,
    "max_ltm_entries": 10000,
    "auto_promote": true
  },

  "skills": {
    "enabled": true,
    "search_paths": [
      "/home/user/.npm-global/lib/node_modules/conduit/skills",
      "/home/user/conduit/skills"
    ],
    "execution": {
      "timeout_seconds": 300
    },
    "cache": {
      "enabled": true,
      "ttl_seconds": 1800
    }
  },

  "debug": {
    "enabled": false,
    "log_level": "info"
  }
}
```

## Configuration Sections

### Server

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `port` | int | 18789 | HTTP/WebSocket server port |
| `database` | string | "./gateway.db" | SQLite database path |
| `allowed_origins` | string[] | `[]` | WebSocket allowed origins. Empty = localhost only. |
| `restart_resume` | string | `"notice"` | What to do after a restart about interactive turns the shutdown drain cut off: `"notice"`, `"auto"` or `"off"`. See [Restart Resume](#restart-resume). |

### Restart Resume

A graceful restart (`conduit restart` / SIGHUP, 30s drain; SIGTERM, 15s) waits for in-flight turns, then writes `{data_dir}/.conduit-restart.json` (mode 0600, atomic) listing every TurnRunner turn the drain saw — Telegram/channel, WebSocket, TUI, session wakes, sub-agents, cron/heartbeat — with its outcome: `completed` (finished within the budget), `force_cancelled` (still running at the deadline) or `dropped` (queued behind the drain). The next process consumes (deletes) the file before acting on it, so a crash loop never repeats a notice.

For interrupted **interactive** turns (Telegram/channel, WebSocket, TUI), `restart_resume` selects:

| Value | Behavior |
|-------|----------|
| `notice` (default) | One notice per session on its channel — e.g. `⚠️ I was restarted while working on: "<first line>". Reply "continue" to resume, or resend.` (dropped: `⚠️ I restarted before I got to: "<first line>". Please resend it.`) — plus the same text as an assistant note in the transcript. The channel notice is sent only when a channel adapter can deliver it (Telegram); WebSocket/TUI clients see the transcript note when they reconnect. |
| `auto` | As `notice`, and a force-cancelled turn is continued by a session wake with the system note "The previous turn was interrupted by a gateway restart; continue where you left off", keeping the turn's interactive origin (approval prompts go to the same channel). Dropped turns were never stored, so they still ask for a resend. |
| `off` | No per-turn notices or transcript notes. |

Cron and heartbeat jobs get no notice (an interrupted heartbeat re-runs by itself). Sub-agents get no notice either: the parent session receives the sub-agent's "interrupted by gateway restart" failure through the usual sub-agent failure path. WebSocket sessions connected at shutdown still get the generic "Gateway restarted successfully" transcript note. Breadcrumbs written by older versions (no `version`/`turns`) are still read.

While the drain runs, every new tool call's timeout is capped to the remaining drain budget minus 3s (at least 1s), and its result carries a `[System: the gateway is restarting; wrap up now ...]` hint so the model replies instead of starting long work. Tool calls are never refused.

### Allowed Origins (WebSocket Security)

Controls which browser origins can establish WebSocket connections. Prevents cross-site WebSocket hijacking (CSWSH).

```json
{
  "allowed_origins": [
    "https://myapp.example.com",
    "https://admin.corp.net:8443"
  ]
}
```

| Behavior | When |
|----------|------|
| Localhost only | `allowed_origins` is empty or omitted (default) |
| Explicit allowlist | `allowed_origins` has entries — only those origins accepted |
| Always allowed | Requests with no `Origin` header (curl, SDKs, non-browser clients) |

Origins are compared case-insensitively. Include scheme and port (if non-standard), no trailing slash.

### AI Providers

```json
{
  "ai": {
    "default_provider": "anthropic",
    "providers": [
      {
        "name": "anthropic",
        "type": "anthropic",
        "api_key": "${ANTHROPIC_API_KEY}",
        "model": "claude-3-5-sonnet-20241022",
        "max_tokens": 4096,
        "temperature": 0.7
      }
    ]
  }
}
```

Supported provider types:
- `anthropic` - Claude models
- `openai` - GPT models and OpenAI-compatible APIs (z.ai, vLLM, Ollama, etc.)

Model aliases (for `/model` command):
- `haiku` - claude-haiku-4-5-20251001
- `sonnet` - claude-sonnet-4-6
- `opus` - claude-opus-4-6
- `glm` - z-ai/glm-4-flash (requires [z.ai setup](z-ai.md))

#### Non-routable providers (`routable`)

`"routable": false` on a provider entry keeps the provider in the config but
stops the router from ever sending it a call. Use it for a provider whose
credentials were revoked, or that you want to keep for pricing and history
without it serving traffic.

```json
{
  "ai": {
    "default_provider": "z-ai",
    "providers": [
      { "name": "z-ai", "type": "openai", "base_url": "https://api.z.ai/api/coding/paas/v4", "api_key": "${ZAI_API_KEY}", "model": "glm-5.3-flash" },
      { "name": "anthropic", "type": "anthropic", "model": "claude-sonnet-4-6", "routable": false }
    ]
  }
}
```

- Omitted or `true` means routable (the default).
- The provider is still built and listed: `/provider`, the `Gateway` tool's
  status (`providers[].routable`, `non_routable_providers`), `/status`
  ("Not routed"), pricing and the fuel gauge all show it.
- The router refuses it wherever the provider comes from: the default
  provider, a session pinned with `/provider`, a model alias, a bare model
  name inferred to it (`claude-sonnet-4-6` → the anthropic-type provider), an
  explicit `anthropic/...` model string, a sub-agent's model or
  `subagent_default_model`, a cron job model, side calls and vision. The error
  reads `provider "anthropic" is configured with routable=false (requested
  model "..."): Conduit never routes calls to it ...`. `/provider` and `/model`
  switches to it, and sub-agent spawns whose model resolves to it, fail right
  away.
- Fallback chains **skip** it without an error. That covers the quota
  fallback, timeout handoff, empty-response failover and the tool loop's
  sticky switch: if a provider's `fallback_model` resolves to a non-routable
  provider, there is simply no fallback and the original error stands.
- Model-name inference prefers a routable provider when several match (for
  example a second, routable anthropic-type provider serves `claude-*`). When
  only non-routable providers match, the request is refused. It is never
  quietly sent to another backend.
- Validation: `ai.default_provider` or `ai.vision.provider` naming a
  non-routable provider is a fatal config error. `ai.model_aliases` (or the
  built-in `haiku`/`sonnet`/`opus`/`default` aliases when none are
  configured), `ai.subagent_default_model` and `fallback_model` values that
  resolve to a non-routable provider only log a `[Config] WARNING`, so the
  config still loads and the problem shows at startup.
- Live update: changing `routable` on an existing provider (any type,
  including `claude-code`) applies live. Only the router's metadata is
  swapped and the provider instance is kept (see
  [live config updates](#what-applies-live-and-what-needs-a-restart)).

#### Vision provider (`ai.vision`)

Picks the provider, and optionally the model, that the Image tool uses for
image analysis:

```json
{
  "ai": {
    "vision": { "provider": "z-ai", "model": "glm-5.3-flash" }
  }
}
```

- `provider` (required when the section is present) must be one of
  `ai.providers`, must be routable, and must not be of type `claude-code`
  (the Claude Code CLI provider only sends text).
- `model` is optional. Empty means the provider's configured `model`. A
  `provider/` prefix, if you use one, must name the same provider. The model
  is sent with the request and is what the call is metered and priced as (fuel
  gauge, call log `side-call` lines, turn cost).
- Anthropic providers get native image blocks. OpenAI-compatible providers
  (z.ai, OpenAI, vLLM, Ollama) get `image_url` blocks carrying a base64
  `data:` URI. z.ai's `glm-5.3-flash` accepts these.
- When `ai.vision` is unset, a fallback rule picks the provider: the default
  provider if it is `anthropic`/`claude-code` and routable, otherwise the
  first routable anthropic-type provider, otherwise the default provider.
  Non-routable providers are never picked.
- Restart required: `ai.vision` is read when the gateway starts. The
  `Gateway` tool's status shows the active choice under `vision`
  (`provider`, `model`, `source`: `ai.vision` or `heuristic`).

#### Concurrency limits (`max_concurrent`, `model_max_concurrent`)

Caps how many calls to a provider (or one of its models) are in flight at
once, so a burst of sub-agents or a quota/timeout fallback storm cannot push
a backend past its concurrency limit and into a 429 cascade (conduit-38cz).

```json
{
  "name": "z-ai",
  "type": "openai",
  "model": "glm-5.3-flash",
  "max_concurrent": 20,
  "model_max_concurrent": { "glm-5.3": 5, "glm-5.3-flash": 50 }
}
```

- `max_concurrent` — one pool shared by all of the provider's models. `0` or
  omitted = unlimited.
- `model_max_concurrent` — per-model pools, keyed by model name (matched
  case-insensitively, with or without a `provider/` prefix, so `glm-5.3` and
  `z-ai/glm-5.3` share one pool). A listed model uses its own pool **instead
  of** `max_concurrent`. `0` = explicitly unlimited (use it to switch off a
  built-in default).
- Built-in defaults: providers named `z-ai`/`zai`/`z.ai`, or whose `base_url`
  host is `z.ai` or a subdomain of it, get z.ai's documented limits
  `glm-5.3` = 5 and `glm-5.3-flash` = 50 unless configured otherwise.
  Precedence: `model_max_concurrent` entry, then built-in model default, then
  `max_concurrent`, then unlimited.
- `max_per_person` — optional: at most this many calls of one person at
  once in a limited pool, even when slots are free.
- Negative values are rejected at config load.

A call over the cap waits for a slot. It holds the slot only while the
provider call runs: tool execution in between doesn't hold it, and a streaming
call releases it at stream end. The wait uses the call's own context, so
`/stop` ends it. Waiting stops the clock of the turn's time limit for up to
10 minutes (30 for a job), so a busy server does not make a turn fail.
Calls somebody waits for go before jobs, and people take turns; see
[Sharing one model server](../docs/household-setup.md#sharing-one-model-server).
A same-model timeout retry that
is still queued gives up in time to leave the fallback handoff its reserved
slice, because the handoff goes to a different pool. A wait that is given up
makes no provider call, so it isn't metered (no usage or cost). It still gets one line in the [LLM call log](#llm-call-log), with `error_class` `queue_timeout` (the deadline ran out) or `queue_cancel` (`/stop`, a sub-agent cancel or shutdown), the wait in `queue_wait_ms` and `latency_ms` 0. A call that did wait records the wait as `queue_wait_ms` in the call log, separate from its `latency_ms`.

The fuel gauge (`Gateway` tool status, `SessionStatus` → `fuel_gauge`) lists
every pool under `provider_slots`: `limit`, `source`
(`model_config`/`builtin`/`provider_config`/`unlimited`), `in_flight`,
`waiting`, and totals `acquired_total`, `queued_total`, `abandoned_total`,
`max_wait_ms`, plus `waiting_background` (jobs giving way),
`longest_wait_ms` (the longest wait now) and `long_wait_ago_s`.

### Pricing Overrides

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

### LLM Call Log

A persistent JSONL record of every LLM provider call (conduit-2lzv): one line per call, including each recovery retry, fallback handoff, EmptyGuard retry, length auto-continue, tool-loop depth and side call (vision). An attempt that gave up waiting for a [concurrency slot](#concurrency-limits-max_concurrent-model_max_concurrent) also gets a line (`error_class` `queue_timeout` or `queue_cancel`), even though no provider call was made (conduit-3j08). It's there so you can diagnose provider incidents (timeouts, fallbacks, stalled sub-agents) after the fact without digging through journalctl.

```json
{
  "ai": {
    "call_log": {
      "enabled": true,
      "path": "",
      "max_size_mb": 20,
      "max_files": 5
    }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `true` | The log holds metadata only, so it's on by default. Set `false` to turn it off. |
| `path` | string | `{data_dir}/logs/llm-calls.jsonl` | Path of the active file. Supports `~` and `${ENV}`. |
| `max_size_mb` | int | `20` | The active file rotates before it would exceed this size. |
| `max_files` | int | `5` | Total files kept, active file included: `llm-calls.jsonl`, `.1` … `.4`. The oldest file is deleted. |

The default location is the data dir (`CONDUIT_DATA_DIR`, then `data_dir`, then `~/.conduit`) rather than the workspace. The data dir is gateway-private state (`0700`) that sits next to the auth and restart files, and the agent's file tools don't browse it. Log files are created with mode `0600`.

**Metadata only.** A line never contains prompt text, response text, tool-call arguments or credentials. The record type has no field that could hold them. The error message is scrubbed with `internal/redact` (Telegram tokens and registered secrets), flattened to one line and truncated to 240 characters.

**Non-blocking.** Records go through a 1024-entry buffer to a single writer goroutine. When the buffer is full, the record is dropped and counted. Write and open failures are also counted, and the log retries opening the file every 30s. A provider call is never blocked or failed by the log. On shutdown the log is flushed and closed last in the stop sequence, with at most 2s of the stop budget.

Example line:

```json
{"ts":"2026-09-28T14:03:11.482Z","session_key":"telegram_42","session_label":"main-chat","agent_kind":"main","channel":"telegram","turn_id":"9f2c41d07a3e","provider":"fallbackprov","model":"fallbackprov/fb-model-x","phase":"depth1","attempt":3,"handed_off":true,"fallback_from":"glm-5.3","streaming":false,"finish_reason":"stop","tool_calls":1,"prompt_tokens":18234,"completion_tokens":412,"total_tokens":18646,"cache_creation_tokens":0,"cache_read_tokens":16000,"cost_usd":0.0071,"priced":true,"latency_ms":8123,"error_class":"none"}
```

| Field | Meaning |
|-------|---------|
| `ts` | Time the call completed (UTC, RFC3339 with milliseconds). |
| `session_key`, `session_label`, `agent_kind`, `channel` | The turn's session. `agent_kind` is `main` or `subagent`. `channel` is the channel kind (`telegram`, `tui`, `cron`, `subagent`, …). Empty for a side call made outside a turn. |
| `turn_id`, `request_id` | `turn_id` is one ID per router turn and is shared by every call of that turn. `request_id` is the HTTP/logging request ID, when there is one. |
| `provider`, `model` | The route that served this call. An empty model resolves to the provider default. |
| `phase` | Where the call came from: `depth0` is the turn's first call, `depthN` is the Nth tool-loop round, `continue` is a length auto-continue, `empty-guard` is an EmptyGuard retry or failover, and `side-call[:vision]` is a side call. |
| `attempt` | 1…n within one logical call: the first attempt, then the timeout retry, then quota or timeout handoffs. |
| `handed_off`, `fallback_from` | `handed_off` is true when the call ran on a route other than the turn's first route. `fallback_from` is that first route's model. |
| `streaming`, `ttft_ms` | Whether the attempt streamed. `ttft_ms` is the time to the first text delta, present only for streamed attempts that emitted text. |
| `stop_reason`, `finish_reason`, `tool_calls`, `empty` | Provider stop condition, the number of tool calls (count only) and a flag for a raw-empty response. |
| `prompt_tokens`, `completion_tokens`, `total_tokens`, `cache_creation_tokens`, `cache_read_tokens` | Token usage. |
| `cost_usd`, `priced` | Per-call cost. `priced` is false when the model has no known price, and absent on errors. |
| `latency_ms` | Wall time of the provider call. It excludes any wait for a concurrency slot, and is 0 on a `queue_timeout`/`queue_cancel` line (no provider call ran). |
| `queue_wait_ms` | Time spent waiting for a provider concurrency slot before the call (see [Concurrency limits](#concurrency-limits-max_concurrent-model_max_concurrent)). Omitted when there was no measurable wait. |
| `error_class`, `http_status`, `error` | `error_class` is one of `none`, `timeout`, `rate_limit`, `quota`, `auth`, `server`, `context_cancel`, `context_length`, `queue_timeout`, `queue_cancel` or `other`. `queue_timeout` and `queue_cancel` mark an attempt whose wait for a concurrency slot ended on its deadline or on a cancel before any provider call: zero tokens and cost, no `priced`/`ttft_ms`, the wait in `queue_wait_ms`. A wait that got its slot is logged once, as a normal line for the call. `error` is the redacted, truncated message. |

Diagnosis recipes:

```bash
LOG=~/.conduit/logs/llm-calls.jsonl
# Today's timeouts: count, latency distribution and affected sessions
jq -c 'select(.error_class=="timeout" and (.ts|startswith("2026-09-28")))' $LOG | jq -s '{count:length, latency_ms:(map(.latency_ms)|sort), sessions:(map(.session_key)|unique)}'
# Error rate by class
jq -r .error_class $LOG | sort | uniq -c
# Every call of one turn, in order
jq -c 'select(.turn_id=="9f2c41d07a3e") | [.phase,.attempt,.provider,.model,.error_class,.latency_ms]' $LOG
# Attempts that gave up in the concurrency queue, by route
jq -r 'select(.error_class|startswith("queue_")) | [.provider,.model,.error_class,.queue_wait_ms] | @tsv' $LOG
```

### Context Compaction

Automatic summarization of long sessions when context usage exceeds a threshold.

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
| `enabled` | bool | `false` | Enable auto-compaction |
| `threshold` | float | `0.70` | Context usage ratio that triggers compaction |
| `model` | string | `"claude-haiku-4-5-20251001"` | Model for summarization |
| `recent_messages_to_keep` | int | `10` | Messages to preserve verbatim |

When triggered, older messages are summarized and replaced with a compact summary, preserving key decisions, context, and recent exchanges. Use `/compact` to trigger manually.

### Agent Email

Optional email identity configuration for the agent. When configured, the agent's email address is automatically included in the system prompt and available to tools. See the [Agent Email Guide](guides/agent-email.md) for detailed documentation.

```json
{
  "agent": {
    "email": {
      "address": "agent@example.com",
      "aliases": ["assistant@example.com", "bot@example.com"],
      "display_name": "Conduit"
    }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `address` | string | `""` | Primary email address for the agent |
| `aliases` | array | `[]` | Additional email addresses the agent recognizes as its own |
| `display_name` | string | Agent name | Display name for outgoing emails |

**Behavior:**
- When `address` is empty, the email section is omitted from the system prompt
- When `display_name` is empty, falls back to the agent's `name` field
- Tools like `google_workspace` use this config for sending emails and validating aliases

### Workspace

```json
{
  "workspace": {
    "context_dir": "./workspace",
    "memory_file": "MEMORY.md",
    "core_files": ["MEMORY.md", "PREFERENCES.md"],
    "cache_ttl_seconds": 300,
    "security": {
      "max_file_size_bytes": 1048576,
      "allowed_extensions": [".md", ".txt", ".json"]
    }
  }
}
```

### Tools

```json
{
  "tools": {
    "enabled_tools": ["Read", "Write", "Bash", "WebSearch"],
    "max_chain_depth": 10,
    "sandbox": {
      "enabled": true,
      "workspace_dir": "./workspace",
      "allowed_paths": ["./workspace", "/tmp", "/home/user/projects"]
    },
    "services": {
      "brave_api_key": "${BRAVE_API_KEY}"
    }
  }
}
```

Available tools: Read, Write, Edit, Bash, Glob, MemorySearch, Find, Facts, WebSearch, WebFetch, Message, Tts, Cron, Chain, Gateway, Context, Image, Brain, SessionsList, SessionsSend, SessionsSpawn, SessionsCancel (auto-enabled with SessionsSpawn), SessionStatus, google_workspace, Canvas, Widget and Device (rich clients, need `surface.enabled`), Home (registered only with `home.enabled`; see [Home Devices](#home-devices)), Code (experimental code mode, off unless listed; see [CONFIG.md](../CONFIG.md#code-mode))

#### Bash Command Denylist

The Bash tool checks each command against a denylist before it runs. These keys live under `tools.sandbox`:

| Key | Default | Meaning |
|---|---|---|
| `command_denylist` | built-in list (`DefaultCommandDenylist` in `internal/tools/exec.go`) | Entries to block. A non-empty list **replaces** the built-in list; it does not add to it. |
| `denylist_mode` | `"legacy"` | `"legacy"` matches each entry as a case-insensitive substring anywhere in the command. `"command_position"` matches entries only against commands the shell would actually run, so quoted text, heredoc bodies and ordinary arguments no longer cause false positives. An unknown value falls back to `"legacy"` and logs a warning. |
| `strict_autonomous` | `true` | Only used with `"command_position"`. When true, sessions with no human in the loop (heartbeat, cron, sub-agents, wakes, non-interactive turns) also get the legacy substring check. |

To opt in:

```json
{ "tools": { "sandbox": { "denylist_mode": "command_position", "strict_autonomous": true } } }
```

The config is read at startup, so restart the gateway after changing it. For the matching rules and their limits, see [security.md](security.md#bash-command-policy-conduit-23hg).

#### Google Workspace Tool

Optional integration with Gmail and Calendar via the `gws` CLI. See [Google Workspace Setup Guide](guides/google-workspace-setup.md) for detailed instructions.

```json
{
  "tools": {
    "enabled_tools": ["google_workspace"],
    "services": {
      "google_workspace": {
        "gws_path": "gws",
        "user_id": "me"
      }
    }
  }
}
```

| Field | Default | Description |
|-------|---------|-------------|
| `gws_path` | `"gws"` | Path to gws CLI binary |
| `user_id` | `"me"` | Gmail/Calendar user ID |

The tool requires `gws` to be installed separately (`npm install -g @googleworkspace/cli`) and authenticated (`gws auth login`). Without gws, the tool returns a helpful error message and Conduit continues to function normally

### Channels

```json
{
  "channels": [
    {
      "name": "telegram",
      "type": "telegram",
      "enabled": true,
      "config": {
        "bot_token": "${TELEGRAM_BOT_TOKEN}",
        "webhook_mode": false,
        "webhook_url": "https://example.com/webhook",
        "debug": false
      }
    }
  ]
}
```

#### Telegram Photo Vision

When a Telegram channel is enabled, incoming photos are automatically downloaded and sent to the AI as image content blocks for vision analysis. No additional configuration is required — the feature works out of the box with any vision-capable model.

**How it works:**
- User sends a photo in Telegram (with or without a caption)
- Conduit downloads the highest-resolution version from Telegram's servers
- The image is base64-encoded and sent inline to the AI provider as an image content block
- The AI describes or analyzes what it sees in the image

**Supported providers:**
- **Anthropic** — Native `image` content blocks (Claude 3+ models with vision)
- **OpenAI / Ollama / compatible** — `image_url` content blocks with base64 data URIs (GPT-4o, LLaVA, etc.)

**Constraints:**
- Maximum photo size: 20 MB (Telegram's file size limit)
- Supported formats: JPEG, PNG, GIF, WebP
- Images are carried in-memory only and are **never persisted** to the database. Session history stores a text marker (`[Photo] caption` or `[Sent a photo]`) so the AI knows an image was shared earlier in conversation, even though it can no longer see it.
- Unsupported formats or download failures result in a user-facing error message in Telegram

**Prerequisites:**
- A Telegram channel must be enabled (see above)
- The configured AI provider/model must support vision (e.g., `claude-sonnet-4-20250514`, `gpt-4o`, `llava`)
- Text-only models will receive the caption but not the image data

### SSH Server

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

### Authentication

```json
{
  "auth": {
    "rate_limits": {
      "anonymous": {
        "requests_per_minute": 100,
        "endpoints": ["/health"]
      },
      "authenticated": {
        "requests_per_minute": 1000,
        "applies_to_all": true
      }
    }
  }
}
```

### Heartbeat

Gateway health monitoring:

```json
{
  "heartbeat": {
    "enabled": true,
    "interval_seconds": 30,
    "timeout_seconds": 5,
    "stuck_threshold_seconds": 120
  }
}
```

Agent heartbeat for automated tasks. See [agent-heartbeat.md](agent-heartbeat.md) for full documentation.

```json
{
  "agent_heartbeat": {
    "enabled": true,
    "interval_minutes": 5,
    "timezone": "America/Los_Angeles",
    "quiet_enabled": true,
    "quiet_hours": {
      "start_time": "22:00",
      "end_time": "07:00"
    },
    "heartbeat_task_path": "HEARTBEAT.md",
    "enabled_task_types": ["alerts", "checks", "reports", "maintenance"],
    "alert_targets": [
      {
        "name": "telegram_primary",
        "type": "telegram",
        "config": { "chat_id": "123456789" },
        "severity": ["critical", "warning", "info"]
      }
    ],
    "alert_retry_policy": {
      "max_retries": 3,
      "retry_interval": "5m",
      "backoff_factor": 2.0
    },
    "job_failure_alert_threshold": 3
  }
}
```

`alert_queue_path` is deprecated (still accepted, warns at load; see [agent-heartbeat.md](agent-heartbeat.md)). `alert_targets[].type` accepts `telegram`, `webhook` and `mqtt`; `email` and `slack` were removed because no deliverer exists for them (email/SMTP is tracked separately) — existing configs that use them still load, with a one-time warning, and those targets are ignored. `alert_retry_policy` drives background retries of failed heartbeat deliveries.

`job_failure_alert_threshold` (default `0`, which means 3; negative disables) is the number of consecutive failed runs of any scheduled Go job that triggers one alert to `alert_targets[0]`. The alert is delivered through the heartbeat DeliveryRegistry and recorded in `alert_history`, and it is deferred during quiet hours. A "recovered" notice follows on the next success. Runs interrupted by a shutdown drain don't count; timeouts do, and the alert labels them. Every failed run is also appended to `memory/cron-log.jsonl`. See [agent-heartbeat.md](agent-heartbeat.md#scheduled-job-failure-alerts).

### Skills

```json
{
  "skills": {
    "enabled": true,
    "search_paths": [
      "/home/user/.npm-global/lib/node_modules/conduit/skills",
      "/home/user/conduit/skills",
      "/opt/conduit/skills"
    ],
    "execution": {
      "timeout_seconds": 300,
      "environment": {
        "PATH": "/usr/bin:/bin"
      },
      "allowed_actions": {
        "*": ["read", "write", "exec"]
      }
    },
    "cache": {
      "enabled": true,
      "ttl_seconds": 1800
    }
  }
}
```

### Search

```json
{
  "search": {
    "path": "./gateway.search.db",
    "beads_dir": ".beads",
    "enabled": true,
    "default_strategy": "anthropic",
    "brave_api_key": "${BRAVE_API_KEY}",
    "cache_ttl_minutes": 15,
    "max_results": 5,
    "timeout_seconds": 10
  }
}
```

### MQTT

Optional MQTT event ingest for IoT/home automation. See [MQTT Integration](mqtt.md) for full documentation.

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
    "publish_allowed": false,
    "tls": {
      "ca_cert": "/path/to/ca.pem",
      "insecure": false
    }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `false` | Enable MQTT event ingest |
| `broker_url` | string | required | Broker address (`tcp://` or `ssl://`) |
| `client_id` | string | unique `conduit-<host>-<random>` per process | MQTT client ID (must be unique per instance) |
| `username` | string | `""` | Broker username (supports `${ENV_VAR}`) |
| `password` | string | `""` | Broker password (supports `${ENV_VAR}`) |
| `topics` | string[] | required | Topic subscriptions (wildcards: `#`, `+`) |
| `qos` | int | `0` | QoS level (0, 1, or 2) |
| `buffer_max_age_seconds` | int | `3600` | Max event age before pruning |
| `buffer_max_events` | int | `1000` | Max events per topic |
| `buffer_max_topics` | int | `500` | Max tracked topics |
| `publish_allowed` | bool | `false` | Allow AI to publish messages |
| `approval.required` | bool | `true` | Each publish asks the owner for `YES <code>` in the originating chat first; non-interactive turns (cron, heartbeat, sub-agents) fail closed. `false` publishes without asking, from any origin |
| `approval.exempt` | string array | `[]` | MQTT topic filters (`+`, `#`) whose publishes skip approval while every other topic still asks, e.g. `["zigbee2mqtt/lights/#"]`. Matching is exact and case-sensitive. Exempt publishes run from any origin, cron included |

Approval settings sit in one `approval` block per tool (`mqtt`, `pagerduty`,
`datadog`); leave it out for the default, approval on for every write:

```json
"mqtt": {"publish_allowed": true, "approval": {"exempt": ["zigbee2mqtt/lights/#"]}}
```

`update_config` can change `approval` blocks (and the Kubernetes and remote
SSH `require_approval` tiers) like any other key: the owner approves the diff,
and a change that makes a tool ask less often is marked `LOWERS HUMAN APPROVAL`
at the top of the approval prompt. See [Approval policy](#approval-policy).

### Home Devices

Home devices for rich clients: a registry of lights, switches, covers,
locks, alarm panels, thermostats, sensors and Home Assistant scenes and
scripts, shown live in `entity` nodes and switched with a tap under a
per-domain safety policy. Off by default; with `enabled` false nothing is
built. Live state and controls also need `surface.enabled` (state is sent
only for devices on a scene a client is shown) and `Canvas`/`Widget` in
`tools.enabled_tools` for the agent to draw tiles. Read at startup only (a change needs a restart). See the operator's
guide, [Home Control](home.md), and the wire contract in
[docs/rich-client.md](../docs/rich-client.md#home-devices).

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

### Vector Search (Vecgo)

Semantic search over workspace memory files using real embedding models. **Batteries-included**: auto-detects Ollama at localhost and enables with zero config. See [Vecgo Reference](vecgo.md) for full documentation.

#### Zero Config (Recommended)

Just run Ollama on localhost with `nomic-embed-text` pulled. Vecgo auto-enables at startup.

#### Explicit Configuration

```json
{
  "vector": {
    "enabled": true,
    "embed_provider": "ollama",
    "ollama": {
      "host": "http://localhost:11434",
      "model": "nomic-embed-text"
    }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | auto | Explicit enable/disable. Omit to auto-detect from environment |
| `path` | string | `""` | Vector DB path. Empty = derived from gateway DB |
| `chunk_size` | int | `500` | Max tokens per Markdown chunk |
| `embed_dims` | int | `0` | Embedding dimensions. 0 = use embedder default |
| `embed_provider` | string | `"auto"` | `"auto"`, `"ollama"`, `"openai"` |
| `ollama.host` | string | localhost | Ollama API endpoint (`$OLLAMA_HOST` overrides) |
| `ollama.model` | string | `nomic-embed-text` | Embedding model name |
| `openai.api_key` | string | `""` | OpenAI API key (supports `${ENV_VAR}`) |
| `openai.model` | string | `text-embedding-3-small` | OpenAI embedding model |

### Brain (Cognitive Memory)

Tiered cognitive memory system that gives the AI agent persistent memory across interactions. Stores facts in three tiers: long-term memory (SQLite-persisted), working memory (in-process per session), and a scratchpad stack (temporary LIFO).

#### Minimal Setup

```json
{
  "brain": {
    "enabled": true
  },
  "tools": {
    "enabled_tools": ["Brain"]
  }
}
```

That's all you need. The database path auto-derives from your gateway DB (e.g., `gateway.db` → `gateway.brain.db`), and all other settings have sensible defaults.

#### Full Configuration

```json
{
  "brain": {
    "enabled": true,
    "path": "",
    "max_ltm_entries": 10000,
    "wm_grace_period_seconds": 300,
    "auto_flush_seconds": 600,
    "consolidate_threshold": 0.6,
    "evict_threshold": 0.1,
    "auto_promote": true,
    "access_weight": 0.4,
    "recency_weight": 0.4,
    "tier_weight": 0.2,
    "recency_decay_rate": 1.0,
    "access_count_cap": 100
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `false` | Enable the Brain subsystem |
| `path` | string | `""` | Path to brain.db file. Empty = derived from gateway DB path |
| `max_ltm_entries` | int | `10000` | Maximum long-term memory entries. Lowest-salience entries evicted when exceeded |
| `ltm_eviction_grace_seconds` | int | `3600` | LTM rows written/accessed this recently are never capacity-evicted (negative = only the write's own second) |
| `max_wm_entries_per_user` | int | `1000` | Per-user working-memory cap; lowest-value entries evicted, hot ones promoted to LTM first (negative = unbounded) |
| `wm_grace_period_seconds` | int | `300` | Seconds to keep working memory entries after session ends |
| `auto_flush_seconds` | int | `600` | Interval for background working memory cleanup |
| `consolidate_threshold` | float | `0.6` | Salience score above which working memory entries are auto-promoted to LTM |
| `evict_threshold` | float | `0.1` | Salience score below which working memory entries are evicted |
| `auto_promote` | bool | `true` | Automatically promote high-salience working memory to LTM during consolidation |

**Salience Formula Tuning:**

Salience determines which facts are important. The formula is: `(access_score × access_weight) + (recency_score × recency_weight) + (tier_score × tier_weight)`.

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `access_weight` | float | `0.4` | Weight for access frequency (how often a fact is read/written) |
| `recency_weight` | float | `0.4` | Weight for recency (how recently a fact was accessed) |
| `tier_weight` | float | `0.2` | Weight for storage tier (LTM=0.8, working=0.5, scratch=0.1) |
| `recency_decay_rate` | float | `1.0` | How fast recency decays. Formula: `1/(1 + hours × rate)`. Higher = faster decay |
| `access_count_cap` | int | `100` | Access count at which access score saturates to 1.0 |

> **Note:** `access_weight + recency_weight + tier_weight` must sum to 1.0.

**How It Works:**
1. The agent stores facts in working memory during a session (e.g., `solar.production = 5000W`)
2. Facts accessed frequently get higher salience scores
3. On consolidation (session end), high-salience facts are promoted to LTM (persisted in SQLite)
4. Low-salience facts are evicted from working memory
5. On next session, the agent can recall persisted facts from LTM without re-querying tools
6. Sub-agents can read the parent session's working memory (read-only sharing)

**Integration with Skills:**

Skills can declare brain keys they produce via the `produces` field in their SKILL.md metadata:

```yaml
conduit:
  produces:
    - solar.production
    - solar.panel_count
```

After a skill executes successfully, matching keys from the result data are auto-stored in working memory.

**Integration with Search:**

When both Brain and SearchDB are enabled, brain LTM entries are indexed into an FTS5 virtual table (`brain_ltm_fts` in search.db) for BM25-ranked full-text search via MemorySearch. This provides better recall quality than the default LIKE-based search.

#### REM Sleep Cycle

The REM (Replay, Evaluate, Maintain) Sleep cycle runs offline to consolidate, prune, and groom memory. See [Brain & REM Sleep Reference](brain.md#rem-sleep-cycle) for full architecture details.

```json
{
  "brain": {
    "rem_enabled": true,
    "rem_schedule": "0 2 * * *",
    "rem_integration_day": 0,
    "rem_prune_age_days": 30,
    "rem_salience_decay_rate": 0.1,
    "rem_groom_with_llm": true,
    "rem_log_path": "memory/rem-log"
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `rem_enabled` | bool | `true` | Enable REM sleep cycle scheduling |
| `rem_schedule` | string | `"0 2 * * *"` | Cron schedule (default: 2 AM daily) |
| `rem_integration_day` | int | `0` | Day of week for integration phase (0=Sunday) |
| `rem_prune_age_days` | int | `30` | Days without access before entry becomes prune candidate |
| `rem_salience_decay_rate` | float | `0.1` | Salience subtracted during consolidation decay |
| `rem_groom_with_llm` | bool | `true` | Use LLM for re-extraction during grooming (reserved) |
| `rem_log_path` | string | `"memory/rem-log"` | Directory for REM cycle report logs |

### Kubernetes

Multi-cluster Kubernetes configuration for the K8s tool. Kubeconfig paths support environment variable expansion.

```json
{
  "kubernetes": {
    "enabled": true,
    "clusters": [
      {
        "name": "production",
        "kubeconfig_path": "${HOME}/.kube/config",
        "context": "prod-cluster",
        "default_namespace": "default",
        "allowed_namespaces": ["default", "app", "monitoring"],
        "safety_level": "read"
      },
      {
        "name": "staging",
        "kubeconfig_path": "${HOME}/.kube/staging.yaml",
        "context": "staging-cluster",
        "safety_level": "modify"
      }
    ],
    "defaults": {
      "namespace": "default",
      "safety_level": "read"
    }
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `false` | Enable Kubernetes integration |
| `clusters` | array | `[]` | Cluster configurations |
| `defaults.namespace` | string | `"default"` | Default namespace |
| `defaults.safety_level` | string | `"read"` | Default safety level |
| `require_approval` | array | `["dangerous"]` | Tiers whose operations need a human `YES <code>` reply in the originating chat before running; non-interactive turns fail closed. `[]` disables |
| `approval_timeout` | duration | `"5m"` | How long an approval prompt stays valid, e.g. `"10m"`; capped at 1h |

**Safety Levels:**
- `read` — get, list, describe, logs, watch, events, top, clusters, namespaces
- `modify` — scale, rollout, label, annotate, cordon, uncordon
- `dangerous` — delete, apply, create, edit, drain, exec, patch (requires approval by default)

See [Kubernetes Integration](kubernetes.md) for full tool documentation.

### PagerDuty

PagerDuty REST API v2 integration for incident management.

```json
{
  "pagerduty": {
    "enabled": true,
    "api_token": "${PAGERDUTY_API_TOKEN}",
    "default_service_id": "PXXXXXX",
    "default_escalation_policy_id": "PXXXXXX",
    "base_url": "https://api.pagerduty.com",
    "rate_limit_rps": 5.0
  }
}
```

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `enabled` | bool | `false` | Enable PagerDuty integration |
| `api_token` | string | required | API token (supports `${ENV_VAR}`) |
| `default_service_id` | string | `""` | Default service for new incidents |
| `default_escalation_policy_id` | string | `""` | Default escalation policy |
| `base_url` | string | `"https://api.pagerduty.com"` | API base URL |
| `rate_limit_rps` | float | `5.0` | Requests per second limit |
| `approval.required` | bool | `true` | Write actions (`acknowledge`, `snooze`, `add_note`, `resolve`, `trigger`) ask the owner for `YES <code>` first; non-interactive turns fail closed. `false` runs them without asking |
| `approval.exempt` | string array | `[]` | Write actions that skip approval, e.g. `["acknowledge", "add_note"]`; the rest still ask. Exempt actions run from any origin |

### Datadog

Datadog API integration for metrics, logs, and monitors.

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
| `api_key` | string | required | API key (supports `${ENV_VAR}`) |
| `app_key` | string | required | Application key (supports `${ENV_VAR}`) |
| `site` | string | `"datadoghq.com"` | Datadog site (e.g., `us5.datadoghq.com`, `datadoghq.eu`) |
| `rate_limit_rps` | float | `5.0` | Requests per second limit |
| `approval.required` | bool | `true` | `mute_monitor` and `unmute_monitor` ask the owner for `YES <code>` first (`confirmed=true` is still required); non-interactive turns fail closed. `false` runs them without asking |
| `approval.exempt` | string array | `[]` | `mute_monitor` and/or `unmute_monitor` to skip approval; the other still asks. Exempt actions run from any origin |

### MCP Server Auth

Bearer-token policy for the MCP endpoint the claude-code provider exposes on `127.0.0.1:<claude_code.mcp_port>` (conduit-31jg.8). See [docs/claude-code-provider.md](../docs/claude-code-provider.md#authentication) for client setup.

```json
{
  "mcp": {
    "require_auth": true,
    "token_file": "~/.conduit/auth/mcp_token"
  }
}
```

| Field | Default | Description |
|-------|---------|-------------|
| `require_auth` | unset = warn | unset: serve unauthenticated requests but log them, reject wrong tokens (transition mode, becomes enforce in a future release); `true`: 401 without a valid token; `false`: no auth |
| `token_file` | `{data_dir}/auth/mcp_token` | 0600 token file, generated on first start. Exported to the gateway's environment as `CONDUIT_MCP_TOKEN` |

### Maintenance

Settings for housekeeping: the `conduit maintenance` CLI (conduit-2cxu) and, with `scheduler.enabled`, the gateway's in-process scheduler. The four existing tasks (session cleanup, thread retention, FTS repair, VACUUM) run only from the CLI; the gateway always runs its own sweeps and REM through the housekeeping runner. See [docs/housekeeping.md](../docs/housekeeping.md) and [cli-reference.md](cli-reference.md#maintenance). Cron and heartbeat runs that give no reply delete their own session when they end (conduit-385r, [agent-heartbeat.md](agent-heartbeat.md#run-sessions)), so session cleanup mostly removes automated sessions that do hold a transcript (runs that replied, sub-agents, test requests), plus any a failed cleanup left behind.

```json
{
  "maintenance": {
    "retention_days": 30,
    "prunable_prefixes": ["cron", "heartbeat", "subagent", "test"],
    "batch_size": 500,
    "backup_dir": "",
    "keep_backups": 3
  }
}
```

| Field | Default | Description |
|-------|---------|-------------|
| `retention_days` | `30` | Automated sessions whose last activity is older than this are deleted by `maintenance run` |
| `prunable_prefixes` | `cron`, `heartbeat`, `subagent`, `test` | Session-key prefixes that may be deleted. Default-deny: nothing else is ever deleted. A trailing `_` is implied (`cron` matches `cron_…`, not `cronjob_…`); values are literal, no wildcards. A prefix that could match `telegram_` or `tui_` keys is a config error |
| `batch_size` | `500` | Sessions deleted per transaction (keeps each write lock short while the gateway runs) |
| `backup_dir` | next to the database | Where the pre-delete / pre-VACUUM `VACUUM INTO` backup (mode 0600) is written |
| `scheduler.enabled` | `false` | Run the housekeeping tasks bound to the gateway when due: the Phase A tasks (`inventory`, `db_optimize`, `fts_optimize`, `db_integrity`) and the report-first `brain_expired_purge`, `brain_archive_retention` and `session_retention_human`. It does not govern the gateway's own sweeps and REM, which always run. See [docs/housekeeping.md](../docs/housekeeping.md) |
| `scheduler.window` | quiet hours, else `02:00-05:00` | `HH:MM-HH:MM` in the config's timezone; the scheduler runs only inside it, never while a turn is processing |
| `scheduler.task_timeout` / `scheduler.run_budget` | `10m` / `30m` | Bounds of one task and one scheduled run |
| `scheduler.tasks.<name>.every` / `.enabled` / `.policy` | per task | Interval override (at least `1h`), `false` to turn a housekeeping task off, policy `on`/`report`/`off` (the only switch that lets a destructive task delete); applies to `maintenance run` too |
| `warnings.*` | see docs | Report thresholds: `wal_mb` 64, `wal_crit_mb` 512, `free_pct` 25, `backup_age_days` 7, `disk_free_pct` 15, `disk_free_crit_pct` 5, `stale_run_days` 3, `cli_stale_days` 3 (-1 off: no successful `maintenance run`), `media_gb` 5 (-1 off: image store size) |
| `backups.dir` | empty (off) | Absolute directory for scheduled backup archives (`backup_create`, `backup_rotate`; run by `conduit maintenance run`). Must lie outside the workspace, skills and data directories. Refused by `update_config` |
| `backups.every` | `24h` | Interval of `backup_create` |
| `backups.keep_daily` / `keep_weekly` / `keep_monthly` | `7` / `4` / `6` | Verified archives `backup_rotate` keeps (it deletes only with policy `on`) |
| `backups.max_total_gb` | `0` (no cap) | Drop the oldest kept verified archives above this total |
| `backups.no_secrets` | `false` | Leave credentials out of scheduled archives (as `backup create --no-secrets`). Refused by `update_config` |
| `retention.brain_archive_days` / `alert_history_days` / `dlq_days` | `180` / `365` / `30` | Ages for the report-first retention tasks; `0` keeps forever. Refused by `update_config` |
| `retention.sessions` | none | Map of session-key prefix to days for `session_retention_human` (policy `off` by default; the owner's sessions only). Automated prefixes and `topic_` are refused. Refused by `update_config` |
| `housekeeping.cli_tasks` | `true` | `false`: `maintenance run` runs only the four existing tasks |
| `keep_backups` | `3` | After each successful backup, only the newest this many `<db>.backup.<UTC timestamp>` files in the backup directory are kept; older ones are deleted. Only files with exactly that name (as maintenance writes them) are ever deleted: hand-made copies such as `gateway.db.bak-…` or `gateway.db.pre-…` are never touched. `0` keeps all backups. `maintenance status` lists the backups and which the next rotation would remove |

### Threads

Thread sync for rich clients and the retention of archived threads (see [docs/rich-client.md](../docs/rich-client.md#threads)). Every field is optional.

```json
{
  "threads": {
    "archive_retention_days": 90,
    "member_max_retention_days": 0,
    "deletion": "off",
    "summary_review_days": 7,
    "memo_max_calls_per_run": 200,
    "memo_daily_usd": 1.0,
    "memo_model": ""
  }
}
```

| Field | Default | Description |
|-------|---------|-------------|
| `archive_retention_days` | `90` | How long an archived thread is kept for a principal who has not chosen a value in a client: 7, 30, 90, 180, 365, or 0 (forever). A thread is deleted only once a memo of it exists |
| `member_max_retention_days` | `0` (no bound) | Bound on the retention household members may choose (same values) |
| `deletion` | `off` | `off`: nothing is deleted (verbatim memos may still be prepared, no model calls); `verbatim`: only threads whose whole transcript is their memo; `on`: summarised threads too. After a change from off nothing is deleted for 14 days; after a change to on, no summarised thread for 14 days. Refused by `update_config` |
| `summary_review_days` | `7` | How long a summary memo is ready before its thread may be deleted (1 to 365). Refused by `update_config` |
| `memo_max_calls_per_run` | `200` | Summariser model calls per retention run (at most 10000) |
| `memo_daily_usd` | `1.00` | Cap on the owner's memo model spend per UTC day; `0` turns the owner's model memos off |
| `memo_model` | default model (a member's own model, if set, for their threads) | Model for memos: priced, on a text-only provider (not claude-code) |

`update_config` also refuses shortening `archive_retention_days` (raising it is allowed). Retention measures time on a trusted clock; a wall clock found far ahead of it suspends deletion until `conduit thread retention accept-clock` ([cli-reference.md](cli-reference.md#thread)).

### Tool Policy

`tool_policy` classifies outward tool calls into action classes and records
what the policy says about each (conduit-25lt.2). Phase 1 is **shadow mode**:
decisions go to `<data_dir>/logs/policy-decisions.jsonl` and nothing is
blocked; review them with `conduit policy report`. Read at startup only, and
the agent cannot change it (`update_config` refuses `tool_policy` keys).

```json
"tool_policy": {
  "mode": "shadow",
  "default": "allow",
  "classes": { "message.group": "ask" },
  "recipients": { "email.send.agent": ["owner@example.com"] },
  "owner_targets": ["telegram:123456789"]
}
```

| Field | Default | Meaning |
|-------|---------|---------|
| `mode` | `shadow` | `shadow` records decisions; `off` disables the policy |
| `default` | `allow` | Decision for classes no entry matches |
| `classes` | see below | Class or class prefix to `allow`, `ask` or `deny`; the most specific entry wins; merged over the defaults |
| `recipients` | none | Targets an ask-class action may reach without asking, per class or prefix |
| `owner_targets` | Telegram `chat_id`s of `agent_heartbeat.alert_targets` | The owner's own chats; a message to one is `message.self` |

Classes and defaults:

| Class | Raised by | Default |
|-------|-----------|---------|
| `message.self` | Message to the owner's own chat (or a TUI) | allow |
| `message.dm` | Message to any other person | ask |
| `message.group` | Message to a group chat (negative Telegram ID) | ask |
| `email.send.agent` | Email from the agent's account (email skill, `google_workspace`) | ask; listed recipients allow |
| `email.send.owner` | Email from the owner's account (email skill) | ask |

A turn nobody can answer (cron, heartbeat, sub-agent, MCP, an automation
token) turns `ask` into `deny`.

Enforced classes. Two paths enforce the table even in shadow mode, because
they have no earlier behaviour to keep: a tap on an `entity` node (class
`home.<domain>.<action>`, for example `home.lock.unlock`) and a tap on an
`action` node with a fixed MQTT publish (`home.mqtt.publish`). There `deny`
refuses the tap. `ask` also refuses an `entity` tap (a tap has no turn to ask
in) and turns an MQTT action tap into an ordinary agent turn. `allow`, the
default when nothing matches, lets the tap reach the device's tier,
confirmation and code checks. With `mode: off` neither path consults the
table. The gateway logs one warning at startup when the table refuses a home
class; `"home": "allow"` in `classes` fixes it. The agent's `Home` tool and
the `Device` tool (`device.call.<tool>`) are classified and recorded like
other tools (shadow mode). Message and `google_workspace` accept an
optional `purpose` argument, recorded with the decision and shown in approval
prompts next to the message that started the turn.

### Debug

```json
{
  "debug": {
    "enabled": false,
    "log_level": "info",
    "log_requests": false,
    "log_responses": false
  }
}
```

### Speech-to-Text (STT)

Enables transcription of incoming voice messages (e.g., Telegram voice notes) via OpenAI Whisper API. Transcribed text is passed to the AI as a normal message with voice metadata.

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
| `provider` | string | `"whisper"` | STT provider (`"whisper"` is currently the only option) |
| `api_key` | string | — | OpenAI API key (supports `${ENV_VAR}` expansion) |
| `model` | string | `"whisper-1"` | Whisper model to use |

## Live Config Updates (`Gateway` tool, `update_config`)

The `Gateway` tool's `update_config` action changes the config file the
gateway was started from (`--config`) and applies what it can without a
restart (conduit-rmho). Everything else is saved and reported as needing a
restart; nothing is silently ignored.

### Request format

`config` is a merge patch (RFC 7396 style): nested objects merge into the
existing ones, any other value (string, number, bool, array) replaces the
value at its path, and `null` deletes the key. Top-level keys may be
dot-paths. A path segment that meets an array selects the element whose
`name` equals it (providers, channels) or a numeric index. Names that
contain dots (`glm-5.3`) must be given as nested keys, not in a dot-path.

```json
{"action": "update_config",
 "config": {
   "ai.providers.z-ai.timeout_seconds": 600,
   "ai.providers.z-ai.max_concurrent": 4,
   "ai": {"pricing_overrides": {"glm-5.3": {"input_per_m_token": 0.6, "output_per_m_token": 2.2}}}
 }}
```

Secret-named keys (`api_key`, `*_token`, `password`, `secret`, ...) and URL
passwords only accept a `${ENV_VAR}` reference; a literal credential is
rejected, and so is the `[redacted]` marker from the `config` action.

Instead of `config`, the agent can pass `config_file`: the whole proposed
file. It reads the file first with `{"action": "config", "raw": true}`, which
returns the config file itself (not the effective config) with every secret
shown as `"[redacted]"`, edits it, and proposes it back. The proposal is
diffed against the file on disk into the equivalent patch (objects key by
key, arrays whole, missing keys deleted), which then goes through exactly the
same validation, classification and approval. A `"[redacted]"` value left
unchanged keeps the current secret; one inside a changed value (an edited
array element, a new key) is refused, since it would overwrite the secret.
Either way the file is edited in place (see Persistence), so a full-file
proposal changes only the lines of the keys that differ.

### What applies live and what needs a restart

| Key | Mode | How it is applied |
|-----|------|-------------------|
| `ai.providers.<name>.*` of an existing provider that is not `claude-code` (model, `timeout_seconds`, `fallback_model`, `max_concurrent`, `model_max_concurrent`, `context_window`, `thinking`, `prompt_caching`, `base_url`, `api_key` ref, `auth`, ...) | live | The provider instance is rebuilt from its new config; throttle limits and pricing are rebuilt. Unchanged providers keep their instance. |
| `ai.providers.<name>.routable` of any existing provider, `claude-code` included | live | Only the router's metadata for that provider is swapped; the instance (and e.g. a refreshed OAuth token) is kept. The next routing decision sees it; a turn already running on the provider finishes there. Setting it to `false` on `ai.default_provider` or `ai.vision.provider` is rejected by validation. |
| `ai.pricing_overrides`, deprecated `ai.smart_routing.pricing_overrides` | live | New pricing resolver for the router, the usage tracker and the package default. |
| `ai.call_log.*` | live | A new call log is opened; the old one is flushed and closed. |
| `ai.subagent_default_model` | live | Read by the next sub-agent spawn. |
| `ai.providers` itself, a whole provider entry, a provider's `name`/`type`/`claude_code`, any `claude-code` provider | restart | Adding, removing, renaming or retyping providers changes wiring built at startup (MCP server, session mapper). |
| Everything else: `port`, `ssh`, `database`, `data_dir`, `channels` (tokens and enable flags), `tools` (enabled list, sandbox `allowed_paths`, denylist), `auth`, `mcp`, `agent`, `heartbeat`/`agent_heartbeat` (quiet hours), `restart_resume`, `ai.default_provider`, `ai.vision`, `ai.model_aliases`, `ai.max_tokens`, `ai.prompt_caching`, `ai.compaction`, ... | restart | Saved to the file; the result lists these keys under "REQUIRES A RESTART". `restart_resume` is only read at startup, so it is restart-only by nature. |

In-flight turns keep the provider instance they started with; new turns use
the new one. Lookups by name that happen later in a turn (quota fallback,
empty-response failover, vision side calls) see the new instance. When a
provider's `max_concurrent`/`model_max_concurrent` changes, its throttle pools
are rebuilt: calls already holding a slot finish in the old pool, so for a
moment a provider can run up to (old in-flight + new limit) calls, and the
dropped pools' counters restart from zero.

`Gateway` `config` (and every other reader of the effective config) shows the
live values. Restart-only values appear there only after a restart.

### Validation and atomicity

The patch is applied to the raw JSON document, and the result goes through
the same pipeline as startup (`config.Parse`: `secrets_file`, `${ENV_VAR}`
expansion, deprecated-key folding, derived defaults, `Validate`). If it fails,
or a new provider instance cannot be built, the update is rejected and neither
the file nor the running gateway changes. Setting a key to the value it
already has is reported as unchanged.

### Persistence

The config file is edited as a document, not re-marshalled from the loaded
struct: `${ENV_VAR}` placeholders, unknown keys, deprecated keys, key order,
indentation and every untouched value are written back byte for byte, and
expanded secrets never reach the disk. The write is atomic (temp file in the
same directory, fsync, rename; symlinks are followed so the target is
replaced) and keeps the file's permission bits (0600 for a new file). The
previous content is saved to `<config>.bak` first. If the file was edited on
disk between reading and writing, the update is refused and must be re-run.
Updates are serialized.

### Approval policy

Every `update_config` call is model-originated and config controls the
sandbox, credentials, provider endpoints and remote access, so **every**
change needs the owner's approval through the human approval system (the same
mechanism as gated Kubernetes and SSH operations):

1. The patch is validated and classified first. An invalid patch is rejected
   immediately, with nothing changed and no prompt.
2. A valid plan is frozen (the exact patch bytes are fingerprinted) and the
   owner is prompted on the originating channel with each key as
   `old -> new` (redacted), whether it applies live or needs a restart, and
   whether it is security-sensitive and why. Sensitivity comes from a fixed
   table (`config.KeyRisk`), not a model, so nothing the agent read can talk
   a key into the benign bucket: whole sections (`tools`, `tool_policy`,
   `auth`, `mcp`, `ssh`, `remote_ssh`, `kubernetes`, `channels`, `skills`,
   `workspace`, heartbeats, ...), credentials, URLs and `site`, enabling an
   integration that can act, and any key about approval, exemptions,
   sandbox, allow/deny/block lists, pairing or owners.
3. Only after a `YES <code>` reply is the update applied, re-validated
   against the file as it is at that moment. The model never sees the code.
4. Non-interactive turns (cron, heartbeat, sub-agents, wakes, MCP) and a
   gateway without an approval channel fail closed: nothing is applied.
5. A change that makes a tool ask a human less often (an `approval` block
   turned off or given new `exempt` entries, a tier dropped from
   `kubernetes.require_approval` or `remote_ssh.security.require_approval`)
   is allowed, but the prompt opens with a `WARNING: LOWERS HUMAN APPROVAL`
   line naming each one and the title says so. The check compares the parsed
   configs, so no key spelling, nesting or deletion of a parent section hides
   it.
6. `tool_policy` keys, `home.enabled`, `home.control.*` and
   `home.home_assistant.*` are refused outright, even with approval (see
   [Home Devices](#home-devices)).

### Protected config file

`update_config` is the only way the agent can change the config. The config
file, its `.bak` and its approved snapshot are protected: the `Write` and
`Edit` tools and SSH `scp_download` refuse them by any name (relative path,
symlink, hard link), and `Bash` refuses a command that could write them:
output redirection, `tee`, `cp`/`mv`/`install`/`ln`, `sed -i`, `dd of=`,
`rm`, interpreters given the path (`python3 -c`, `sh -c`, `eval`,
`env -S`, sudo-style wrappers), `cd` into the directory followed by a
relative name, globs that match the file, `~`/`$HOME`/`$PWD` spellings,
variables assigned the path, and commands that touch the directory itself.
Read-only programs (`cat`, `jq`, `grep`, `diff`, ...) may still read it. A
shell is not a sandbox, so this is a tripwire, not a guarantee: a path
assembled at run time (pieces in variables, `base64`/`printf` encodings,
`$(...)` output without the file name in the command), a script file the
command runs, or a program that reads the path from a file or the
environment gets past it. The startup check catches what it misses.

### Startup check (fails closed)

The gateway only starts with the config file the owner last approved. Each
approved `update_config` write is copied to `.<config name>.approved` (0600,
next to the config) and its SHA-256 is recorded in the data directory
(`<data_dir>/config/approved-config-<id>.sha256`). When the config's
directory is not writable (a container's read-only `/etc`), the snapshot
lives in the data directory too, as `<data_dir>/config/approved-config-<id>.json`,
and is looked for in both places. At startup:

| State | Result |
|-------|--------|
| No snapshot and no record (first start) | The current file is recorded; the gateway starts |
| Snapshot equals the config | Starts |
| Snapshot differs from the config | Refuses, naming the changed keys, the security-sensitive ones and any lowered approval (never values), and the command to run |
| Snapshot missing but a record exists | Refuses (the snapshot was deleted) |
| Snapshot is not JSON, or does not match its recorded hash | Refuses (corrupt, or edited together with the config) |

After a hand edit, review and approve it:

```bash
conduit --config /path/to/config.json config accept        # shows the key diff, type yes
conduit --config /path/to/config.json config accept --yes  # for your own scripts
```

`config accept` shows each changed key as `old -> new` with secrets
redacted, refuses a config that does not load, and repairs a missing or
corrupt snapshot by recording the current file. It refuses to run inside
the agent's tools: every Bash tool command carries `CONDUIT_TOOL_SHELL=1`,
and on Linux it also refuses when a parent process is the gateway binary.
The Bash tool and system cron jobs refuse `config accept` and any command
naming `CONDUIT_TOOL_SHELL`.

### Audit

Each planned and applied update is logged (`component=config_reload`) with
the changed key paths split into live, restart and security-sensitive keys,
the rebuilt providers, the config path and the backup path, never values.
The approval system logs its own request/approve/deny events with the same
key lists. The tool result shows the redacted value of each changed key as
saved.

### Metrics

Plans and applies are also counted by outcome (conduit-2qes). The counters
hold counts only: no key paths, values or secrets, and the only Prometheus
label is the fixed `outcome` set below. They are in-memory and reset on
restart.

| Outcome | Counted when |
|---------|--------------|
| `planned` | A valid plan with changes was built and sent for approval (not terminal: the apply after approval is counted separately) |
| `applied_live` | Saved, and every changed key was applied to the running gateway |
| `applied_restart_required` | Saved; at least one changed key only takes effect after a restart |
| `unchanged` | Every requested key already had the requested value (plan or apply) |
| `rejected_invalid` | Malformed patch, literal secret, unknown path, or `config.Parse`/`Validate` failure (plan or apply); nothing changed |
| `rejected_conflict` | The file changed on disk between read and write; nothing changed |
| `failed` | No config file known, the file could not be read/parsed, a provider or the call log could not be built, or the write failed; nothing changed |
| `approval_denied` | The owner denied the approval prompt (or it was revoked after too many wrong codes) |
| `approval_expired` | The approval prompt expired, or was answered after expiry |

An approved update counts once as `planned` and then once as its apply
outcome. Requests refused before a prompt is sent (non-interactive turn, no
approval channel) are not counted here; they only appear in the approval log.
The counters also include `providers_rebuilt_total` (provider instances rebuilt
by live applies) and `last_applied` (time of the last successful apply).

They are exposed in three places:

- `GET /metrics`: `config_updates` object (`planned_total`,
  `applied_live_total`, `applied_restart_required_total`, `unchanged_total`,
  `rejected_invalid_total`, `rejected_conflict_total`, `failed_total`,
  `approval_denied_total`, `approval_expired_total`,
  `providers_rebuilt_total`, `last_applied`).
- `GET /prometheus`: `conduit_config_updates_total{outcome="..."}` (one series
  per outcome, always present), `conduit_config_update_providers_rebuilt_total`
  and `conduit_config_update_last_applied_timestamp_seconds` (0 = none yet).
- `Gateway` tool `status`: `config_updates` map with the same keys as
  `/metrics`.

## Environment Variables

Common environment variables:

| Variable | Description |
|----------|-------------|
| `ANTHROPIC_API_KEY` | Anthropic API key |
| `ANTHROPIC_OAUTH_TOKEN` | OAuth token for Claude Code compatibility |
| `TELEGRAM_BOT_TOKEN` | Telegram bot token |
| `OPENAI_API_KEY` | OpenAI API key (used for STT/Whisper and vector embeddings) |
| `OLLAMA_HOST` | Ollama API endpoint for vector embeddings (e.g., `http://gpu-server:11434`) |
| `BRAVE_API_KEY` | Brave Search API key |
| `MQTT_USERNAME` | MQTT broker username |
| `MQTT_PASSWORD` | MQTT broker password |
| `PAGERDUTY_API_TOKEN` | PagerDuty REST API token |
| `DD_API_KEY` | Datadog API key |
| `DD_APP_KEY` | Datadog application key |
| `CONDUIT_CONFIG` | Default for `--config` when set (the container image sets `/etc/conduit/config.json`) |
| `CONDUIT_DATA_DIR` | Data directory (overrides `data_dir`; default `~/.conduit`) |
| `CONDUIT_TOKEN_SECRET` | Token-signing secret instead of `<data_dir>/auth/token_secret` |

## Config File Locations

The config file is:
1. the `--config` flag value, else
2. the `CONDUIT_CONFIG` environment variable, else
3. `config.json` in the current directory.

## Database Path

The database is `database.path` from the loaded config (default `gateway.db`,
relative to the working directory). It is **not** derived from the config file
name. The server, `conduit token ...`, `conduit pairing ...` and the TUI all
resolve it the same way (`auth.ResolveDatabasePath`), so they always open the
same file. The global `--database` flag overrides it for all of them
(conduit-31jg.48). `conduit token info` prints the resolved database and the
token-secret source.

## Example Configs

The `configs/` directory contains example configurations:
- `configs/examples/config.example.json` - Full example
- `configs/config.telegram.json` - Telegram-focused
- `configs/config.tools.json` - Tools-focused
- `configs/config.skills.json` - Skills-focused

Copy and customize:
```bash
cp configs/examples/config.example.json config.json
# Edit config.json with your settings
```

## See Also

- [z.ai / GLM](z-ai.md) — Setup guide for z.ai's GLM models
- [oMLX](omlx.md) — Self-hosted models on a Mac: provider entry, thinking, prefix cache
- [Brain & REM Sleep](brain.md) — Full architecture reference for cognitive memory
- [Vecgo (Semantic Search)](vecgo.md) — Vector search setup, Ollama/OpenAI embeddings
- [SRE Tools](sre-tools.md) — PagerDuty, Datadog, and incident correlation
- [Google Workspace](google-workspace.md) — Gmail and Calendar integration
- [Remote SSH](remote-ssh.md) — Multi-host SSH execution
- [Advanced Features](advanced-features.md) — SearchDB, prompt caching, context compaction
- [Tools Reference](tools-reference.md) — All built-in tool documentation
