# Conduit Go Gateway

A rewrite of the Conduit gateway core in Go (single static binary, pure-Go SQLite), with native channel adapters, vector database integration, and a pluggable tool/skill architecture.

## Architecture

```
                  ┌────────────┐  ┌────────────┐  ┌────────────┐
                  │  Telegram  │  │  TUI Chat  │  │ SSH (Wish) │
                  │   Client   │  │   Client   │  │   Client   │
                  └─────┬──────┘  └─────┬──────┘  └─────┬──────┘
                        │               │               │
┌───────────────────────┼───────────────┼───────────────┼───────┐
│                         Conduit Go Gateway                    │
│                       │               │               │       │
│  ┌────────────────────┴───────────────┴───────────────┴────┐  │
│  │              Channel Manager / WebSocket API            │  │
│  │           Unified adapter lifecycle management          │  │
│  └─────────────────────────────────────────────────────────┘  │
│                               │                               │
│               ┌───────────────┴───────────────┐               │
│               ▼                               ▼               │
│  ┌─────────────────────────────────────────────────────────┐  │
│  │                   Native Go Adapters                    │  │
│  │                                                         │  │
│  │  • Telegram (go-telegram/bot)                           │  │
│  │  • Discord (planned)    • Slack (planned)               │  │
│  └─────────────────────────────────────────────────────────┘  │
│                                                               │
│  ┌─────────────────────────────────────────────────────────┐  │
│  │  Core Services                                          │  │
│  │  • Session Store (SQLite)   • AI Router (Anthropic/OAI) │  │
│  │  • Tool Registry            • WebSocket API             │  │
│  │  • Config Management        • HTTP Endpoints            │  │
│  │  • Authentication System    • Web Search Integration    │  │
│  │  • Heartbeat Monitoring     • Alert Processing          │  │
│  │  • SSH Server (Wish)        • TUI (BubbleTea)           │  │
│  │  • MQTT Event Ingest        • Kubernetes (client-go)    │  │
│  │  • Home Devices (entities)  • Rich-Client Surface       │  │
│  └─────────────────────────────────────────────────────────┘  │
└───────────────────────────────────────────────────────────────┘
```

## Quick Start

```bash
# Build
make build

# Create auth token
./bin/conduit token create --client-name "my-client" --role owner

# Start server
./bin/conduit server

# Launch terminal UI. The first run needs the token; read it into a variable
# so it stays out of shell history. It is saved to ~/.conduit/tui.json (0600)
# and reused, so later runs are just `./bin/conduit tui`.
read -rsp 'Token: ' CONDUIT_TOKEN; echo
./bin/conduit tui --token "$CONDUIT_TOKEN"
```

See [Getting Started](reference/getting-started.md) for detailed setup instructions.

## Features

### Core Infrastructure
- **Gateway Architecture** — Channel manager with unified lifecycle management
- **Session Management** — SQLite-based persistent session storage
- **AI Provider Routing** — Anthropic and OpenAI with automatic fallback
- **Context Compaction** — Automatic summarization of long sessions to free context space
- **Tool Registry** — 34 built-in tools (24 core + 10 optional) with sandbox execution
- **Tool SelfTest** — All built-in tools expose a `SelfTest` capability, allowing the gateway to programmatically verify tool health at startup or on demand

### Access Methods
- **Terminal UI (TUI)** — Full-featured chat client with streaming responses
- **SSH Access** — Remote TUI access via Wish library
- **Telegram Bot** — Native Go adapter with full Bot API support
- **WebSocket API** — Real-time bidirectional communication

### Search & Memory
- **[Brain (Cognitive Memory)](reference/brain.md)** — Tiered memory system: long-term (SQLite), working (in-process, per user), and scratchpad (LIFO stack). Salience-scored with configurable weights, auto-promotion, and sub-agent working memory sharing. **Eliminates context window poisoning** — instead of dumping entire files into the prompt to retrieve a single fact, Brain returns just the fact (30 bytes vs. 12KB+). This dramatically reduces token waste, lowers cost, and keeps the context window clear for actual reasoning — especially critical for smaller models (Haiku, local quantized) where every token counts
- **[REM Sleep Cycle](reference/brain.md#rem-sleep-cycle)** — A 5-phase memory consolidation process inspired by biological sleep. Phases: **Triage** (identify valuable working memory), **Consolidation** (promote high-value entries to LTM), **Pruning** (evict stale/low-value entries), **Integration** (cross-reference with workspace files), and **Grooming** (staleness tracking across all sources). Runs on a configurable schedule to keep long-term memory lean and relevant
- **[SPAR Reflect](reference/spar.md)** — Cross-session learning loop. Tool outcomes are captured automatically on every execution, session summaries are written on idle/farewell/context budget, and the nightly REM Reflect phase clusters patterns (e.g., "WebFetch fails frequently") and feeds them back into the agent's Situation Awareness prompt section
- **FTS5 Full-Text Search** — SQLite-based document, message, and brain LTM search
- **[Vecgo (Semantic Search)](reference/vecgo.md)** — Hybrid vector+keyword search via MemorySearch. **Batteries-included**: auto-detects Ollama at localhost and enables semantic embeddings with zero config. Searches like "power setup" find "solar inverter" even without exact keyword match. Supports Ollama (local) and OpenAI embedders. Results merged with FTS5 via Reciprocal Rank Fusion
- **Web Search** — Brave Search API via the WebSearch tool

### Communication & Vision
- **Telegram Photo Vision** — Send photos to the Telegram bot for LLM image analysis (JPEG, PNG, GIF, WebP up to 20MB)
- **[Google Workspace](reference/google-workspace.md)** — Gmail search/send and Calendar management via gws CLI
- **Text-to-Speech** — TTS synthesis for voice responses
- **[Remote SSH](reference/remote-ssh.md)** — Multi-host SSH execution with security tiers, persistent sessions, tunnels, and SCP

### Automation
- **Chain Workflows** — Multi-tool sequences with dependencies and variables
- **[Code Mode](reference/tools-reference.md#code)** (experimental, off by default) — The model writes one Starlark script that calls other tools and returns only the result; enable with `"Code"` in `tools.enabled_tools`
- **Cron Scheduling** — Recurring task execution
- **[Agent Heartbeat](reference/agent-heartbeat.md)** — Automated HEARTBEAT.md task processing with quiet-hours deferral and audited, circuit-broken alert delivery
- **Skills System** — Extensible AI capabilities via SKILL.md files
- **[Plugins](docs/plugins.md)** — Standalone programs, in any language, that add agent tools over a small JSON protocol, declared only in the owner-approved config. A plugin's views can be home tiles with swipe actions that call its tools without a model turn. Example: the [bujo bullet journal](docs/plugin-bujo.md)

### IoT & Home Automation
- **[MQTT Integration](reference/mqtt.md)** — Subscribe to MQTT topics (zigbee2mqtt, Home Assistant) for real-time device data
- **Event Buffering** — In-memory per-topic ring buffers with age-based pruning
- **Heartbeat Monitoring** — Natural language rules in HEARTBEAT.md to check sensors and alert on anomalies
- **[Home Control](reference/home.md)** (off by default) — A registry of home devices built from zigbee2mqtt, plain MQTT topics and Home Assistant. Rich clients draw live `entity` controls and the owner switches devices with a tap, without an agent turn, under a per-domain safety policy (direct, confirm, locked; locks and alarms only when allow-listed; alarm disarm needs a code). Home Assistant scenes and scripts run from a tile, confirmed by default. `metric`, `gauge` and `spark` nodes can show live device readings. The `Home` tool lets the agent list devices and, with the owner's approval, operate them
- **Direct MQTT Buttons** — An `action` node can carry a fixed MQTT publish that a tap sends straight to the broker (approval-exempt topics only, rate-limited, audited)

### Rich Clients
- **[Surface and Home Screen](docs/rich-client.md)** — Native clients render a declarative scene graph (`Canvas`, `Widget`), pin home tiles on up to 16 home pages, keep saved views, and offer device tools the agent calls through the `Device` tool (calls queued for an away client, delivered at least once)
- **[Thread Sync](docs/rich-client.md#threads)** — One thread list across a principal's devices (`threads.v1`): paged history, archive, memos of archived threads, live mirroring of a running turn to other devices with cross-device steering, Stop/interrupt and shared approval prompts (`threads.live.v1`). Archived threads are deleted only when `threads.deletion` allows it (off by default)
- **[Household Members](docs/rich-client.md#household-members)** — `conduit member` adds members and guests with their own tokens, sessions, spend limits and, opt-in, memory, a shared household space and relay, and a home screen with granted devices. Nothing changes until the first member exists. Step by step: [Your first family member](docs/household-setup.md)

### Operations
- **[Live Monitor](docs/top.md)** — `conduit top` is htop for the gateway: turns in flight with tokens a second, processes, memory, models and their servers, plugins and services, in the terminal or as a page of tiles in Aegis
- **[Housekeeping](docs/housekeeping.md)** — `conduit maintenance` keeps databases and files in check: session cleanup, database optimization and integrity checks, a report (`conduit maintenance report`, `GET /api/housekeeping`), an optional in-process scheduler, scheduled verified backups and retention tasks that only report until you turn them on
- **[Backups](BACKUPS.md)** — `conduit backup create|restore|list` (portable archives, credentials included unless `--no-secrets`, a printed restore plan) and `scripts/pre-upgrade-backup.sh` for a cold copy before an upgrade
- **[Deployment](DEPLOYMENT.md)** — systemd units, container images (`latest`, `full`, `sre`, `iot`, `toolbox`), Compose, Podman Quadlet and a Kubernetes kustomize base ([deploy/README.md](deploy/README.md)). Upgrading an existing install: [UPGRADING.md](UPGRADING.md)

### SRE & Infrastructure
- **[Kubernetes Tool](reference/kubernetes.md)** — Native client-go integration with multi-cluster support, security tiers, pod exec, port forwarding, resource watch
- **[PagerDuty](reference/sre-tools.md#pagerduty-tool)** — REST API v2 tool for incident management, services, and on-call queries
- **[Datadog](reference/sre-tools.md#datadog-tool)** — Metrics, logs, and monitors tool with separate monitor management
- **[SRE Incident Correlation](reference/sre-tools.md#sre-correlation-tool)** — Cross-references PagerDuty incidents with Datadog metrics for root-cause analysis

## Providers

Conduit supports multiple AI providers. Configure them in the `ai.providers` array in your config JSON.

### Anthropic (default)

```json
{
  "name": "anthropic",
  "type": "anthropic",
  "model": "claude-sonnet-4-6",
  "auth": {
    "type": "oauth",
    "oauth_token": "${ANTHROPIC_OAUTH_TOKEN}"
  }
}
```

Or with an API key:

```json
{
  "name": "anthropic",
  "type": "anthropic",
  "model": "claude-sonnet-4-6",
  "auth": {
    "type": "api_key",
    "oauth_token": "${ANTHROPIC_API_KEY}"
  }
}
```

### Ollama

```json
{
  "name": "ollama",
  "type": "ollama",
  "base_url": "http://localhost:11434/v1",
  "model": "llama3.1"
}
```

> **Important:** The `base_url` must include `/v1`. Ollama's OpenAI-compatible endpoint is at `/v1/chat/completions`, and Conduit appends `/chat/completions` to the base URL automatically.

No authentication is needed for local Ollama instances.

### OpenAI-compatible

Any OpenAI-compatible API can be used with `type: "openai"`:

```json
{
  "name": "my-provider",
  "type": "openai",
  "base_url": "https://api.example.com/v1",
  "api_key": "${MY_API_KEY}",
  "model": "my-model"
}
```

### Switching providers at runtime

Use `/provider` to list available providers and `/provider <name>` to switch. The model automatically updates to the new provider's default when switching.

### Model aliases

Map short names to full model IDs across providers:

```json
"model_aliases": {
  "haiku": "claude-haiku-4-5-20251001",
  "sonnet": "claude-sonnet-4-6",
  "opus": "claude-opus-4-6",
  "default": "claude-haiku-4-5-20251001"
}
```

Use `/model <alias>` to switch models. The provider auto-resolves based on the model name.

## Documentation

| Document | Description |
|----------|-------------|
| [Getting Started](reference/getting-started.md) | Installation and first-time setup |
| [Deployment](DEPLOYMENT.md) | systemd, containers, ports, housekeeping, backup and restore |
| [Upgrading](UPGRADING.md) | Behaviour changes and new off-by-default switches for an existing install |
| [Backups](BACKUPS.md) | The three backup methods; the pre-upgrade script |
| [Housekeeping](docs/housekeeping.md) | `conduit maintenance`: tasks, scheduler, lease, report, scheduled backups, retention |
| [CONFIG.md](CONFIG.md) | Configuration options by section, with recipes |
| [CLI Reference](reference/cli-reference.md) | All CLI commands and options |
| [Tools Reference](reference/tools-reference.md) | Built-in AI tools documentation |
| [Configuration](reference/configuration.md) | Full configuration reference |
| [TUI & SSH](reference/tui-ssh.md) | Terminal UI and SSH access |
| [Channels](reference/channels.md) | Channel system and adapters |
| [Topics](reference/topics.md) | Per-project sessions in one chat: `/topic`, `/home`, topic_* tools |
| [API & Protocol](reference/api-protocol.md) | HTTP endpoints and WebSocket protocol |
| [Your House in the House View](docs/house-plan.md) | `houseplan`: from Polycam floor plan scans to the plan the house view draws |
| [Rich Clients & Tailnet](docs/rich-client.md) | Surface, voice, TLS and the embedded Tailscale listener. Step-by-step tailnet setup for the gateway and the Mac client: [Aegis README](https://github.com/jefflaplante/aegis#over-the-tailnet) |
| [Skills System](reference/skills.md) | Creating and using skills |
| [Conduit top](docs/top.md) | The live monitor: keys, what the numbers mean, stopping a turn, the System page of Aegis |
| [Plugins](docs/plugins.md) | Standalone programs that add tools: config, security model, the JSON protocol, home tiles and swipe actions |
| [A trainer's clients](docs/trainer.md) | The people the owner trains, kept apart from everything of the owner's: stores, conversations, endpoints |
| [The bujo plugin](docs/plugin-bujo.md) | A bullet journal for the agent and the home screen: install, tools, tiles, policy |
| [The vitals plugin](docs/plugin-vitals.md) | Health figures uploaded by the iPhone: install, uploads, the Health page, what the agent may read, policy |
| [Authentication](reference/authentication.md) | Token and OAuth setup |
| [Brain & REM Sleep](reference/brain.md) | Cognitive memory system with tiered storage and offline consolidation |
| [Vecgo (Semantic Search)](reference/vecgo.md) | Vector search with Ollama/OpenAI embeddings — batteries-included setup |
| [SPAR Reflect](reference/spar.md) | Cross-session learning loop: tool outcome capture, session reflection, pattern clustering |
| [SRE Tools](reference/sre-tools.md) | PagerDuty, Datadog, and incident correlation tools |
| [Google Workspace](reference/google-workspace.md) | Gmail and Calendar integration via gws CLI |
| [Remote SSH](reference/remote-ssh.md) | Multi-host SSH execution with security tiers |
| [Kubernetes](reference/kubernetes.md) | Multi-cluster K8s tool with security tiers |
| [MQTT Integration](reference/mqtt.md) | MQTT event ingest for IoT/home automation |
| [Home Control](reference/home.md) | Operator's guide: home devices, zigbee2mqtt, Home Assistant, scenes and scripts, live dashboards, the safety model |
| [Advanced Features](reference/advanced-features.md) | SearchDB, prompt caching, and context compaction |
| [Internal Subsystems](reference/internals.md) | Briefing (session summarization) |
| [Security](reference/security.md) | Security considerations |

### Guides
- [Environment & Secrets](reference/guides/ENV_AND_SECRETS.md) — Environment configuration
- [OAuth Setup](reference/guides/OAUTH_SETUP_GUIDE.md) — OAuth device flow setup
- [Telegram Adapter](reference/TELEGRAM_ADAPTER.md) — Telegram bot configuration

### Development
- [Tool Execution Integration](reference/development/TOOL_EXECUTION_INTEGRATION.md) — Tool execution system details
- [Sandbox installs](docs/sandbox.md) — Test a branch as a second, isolated install on the same machine (`scripts/sandbox/new-sandbox.sh`)

## Project Structure

```
conduit/
├── cmd/gateway/           # CLI entry point and commands
├── internal/
│   ├── gateway/           # Core gateway orchestration
│   ├── ai/                # AI provider routing
│   ├── tools/             # Tool registry and implementations
│   │   ├── k8s/           # Kubernetes tool (client-go)
│   │   ├── ssh/           # SSH remote execution tool
│   │   ├── home/          # Home tool (home devices for the agent)
│   │   └── mqtt/          # MQTT tool
│   ├── channels/          # Channel adapters (Telegram, TUI)
│   ├── mqtt/              # MQTT event ingest (zigbee2mqtt, HA)
│   ├── entities/          # Home device registry, sources, safety policy
│   │   └── ha/            # Home Assistant entity source
│   ├── haclient/          # Home Assistant WebSocket/REST transport
│   ├── surface/           # Rich-client scene graph and home screen
│   ├── threads/           # Synced thread registry, memos, retention
│   ├── members/           # Household members registry and limits
│   ├── principal/         # Who a turn acts for (owner, system, member)
│   ├── housekeeping/      # Housekeeping tasks, lease, scheduler, report
│   ├── maintenance/       # `conduit maintenance` tasks and glue
│   ├── backup/            # Backup and restore
│   ├── sessions/          # SQLite session storage
│   ├── tui/               # BubbleTea terminal UI
│   ├── ssh/               # Wish SSH server
│   ├── auth/              # Token authentication
│   ├── config/            # Configuration management
│   └── ...
├── vecgo/                 # Vector database library (standalone)
├── reference/             # Documentation
├── docs/                  # Rich clients, housekeeping and other guides
├── deploy/                # systemd, Compose, Quadlet, Kubernetes
├── configs/               # Example configurations
└── Makefile
```

## Development

```bash
make build          # Build binary
make test           # Run tests
make lint           # Run linters
make dev            # Auto-restart on changes (requires 'air')
make health         # Check if running
```

Run specific tests:
```bash
go test -v -run TestFunctionName ./internal/package/...
go test -v ./internal/tools/...
```

## Task Management

Uses [beads-rust](https://github.com/yourorg/beads-rust) (`br` command) for task tracking:

```bash
br ready                    # Show actionable tasks
br create "task title"      # Create task
br close br-abc123          # Complete task
br sync --flush-only        # Export to git
```

## License

MIT License - see [LICENSE](LICENSE) for details.
