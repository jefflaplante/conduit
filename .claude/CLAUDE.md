---
# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Build & Test Commands

```bash
make build              # Build binary to bin/conduit (includes version info via ldflags)
make build-prod         # Production build with symbol stripping (-s -w)
make test               # Run all tests: go test -v ./...
make test-coverage      # Tests with HTML coverage report
make lint               # golint ./... && go vet ./...
make format             # gofmt -w . && go mod tidy
make run                # Build and run with config.json
make run-telegram       # Build and run with config.telegram.json (requires TELEGRAM_BOT_TOKEN)
make dev                # Auto-restart on changes (requires 'air')
make clean              # Remove build artifacts, coverage files, conduit.db
make init               # Full new-setup: deps, workspace dir, config from example
make install            # Build and run install.sh for service setup
make health             # Curl localhost:18789/health to check if running
make help               # Show all targets
```

Run a single test:
```bash
go test -v -run TestFunctionName ./internal/package/...
```

Run tests for a specific package:
```bash
go test -v ./internal/tools/...
```

## Architecture

Go 1.27 (`go 1.27.4` in go.mod, no toolchain line; the Containerfile builder image and `STATICCHECK_VERSION` in the Makefile must move with it), single binary gateway. Pure Go SQLite via modernc.org/sqlite (no CGO). CLI via Cobra (cmd/gateway/main.go). Default port 18789.

### Core Flow

Incoming messages flow: Channel Adapter → Channel Manager → Gateway → AI Router → Provider (Anthropic). The AI Router handles tool execution loops internally, calling tools through the Tool Registry and feeding results back to the provider until the model produces a final response. Streaming responses are supported end-to-end.

### Access Methods

- **WebSocket** — Primary client protocol for browser/app clients
- **SSH + TUI** — BubbleTea terminal UI served over SSH via Wish (internal/ssh/, internal/tui/). Uses a direct in-process client (gateway/direct_client.go) instead of WebSocket loopback. TUI also has a dedicated channel adapter (internal/channels/tui/).
- **Telegram** — Native bot adapter with pairing system (internal/channels/telegram/)

### Key Interfaces

- channels.ChannelAdapter (internal/channels/interface.go) — All channel implementations. Optional interfaces: StreamingAdapter, TypingIndicator. Factory pattern via ChannelFactory.
- ai.Provider (internal/ai/router.go) — AI model providers. Each implements GenerateResponse(ctx, *GenerateRequest) (*GenerateResponse, error).
- ai.ExecutionEngine (internal/ai/router.go) — Tool call flow handling: HandleToolCallFlow processes iterative tool execution.
- ai.AgentSystem (internal/ai/router.go) — Pluggable agent personality: BuildSystemPrompt, GetToolDefinitions, ProcessResponse.
- types.Tool (internal/tools/types/types.go) — All tools implement Name(), Description(), Parameters(), Execute(ctx, args). Optional interfaces: EnhancedSchemaProvider, ParameterValidator, ParameterDiscoverer, UsageExampleProvider, SelfTester.
- types.GatewayService (internal/tools/types/types.go) — Gateway operations exposed to tools without circular imports. Includes session, channel, config, metrics, scheduler operations, `GetContextBudget(ctx, sessionKey)`, and `GetFuelGaugeMap(topN int)`.
- types.ChannelSender (internal/tools/types/types.go) — Channel message sending exposed to tools.
- types.SearchService (internal/tools/types/types.go) — FTS5 full-text search interface over documents and messages.
- types.BrainService (internal/tools/types/types.go) — Tiered cognitive memory: Store, Get, Recall, List, Delete, Push/Pop/Peek (scratchpad), Promote, Consolidate, Status, Close.
- types.BrainFTSSearcher (internal/tools/types/types.go) — FTS5-backed search over brain LTM entries.
- types.HomeService (internal/tools/types/home.go) — The home entity registry as the Home tool sees it (status, list, get, prepare, execute, audit); implemented by the gateway, nil unless home.enabled.
- types.VisionAnalyzer (internal/tools/types/types.go) — Narrow single-method interface (`AnalyzeImage`) wiring ImageTool to a multimodal LLM backend.
- agent.AgentSystem (internal/agent/interface.go) — Concrete agent system interface with Name(), BuildSystemPrompt, SetTools, ProcessResponse.

### Dependency Injection Pattern

Tools cannot import gateway directly (circular dependency). Instead, types.ToolServices struct in internal/tools/types/types.go aggregates service interfaces (SessionStore, ConfigMgr, WebClient, SkillsManager, ChannelSender, Gateway, Searcher, VectorSearch, VectorIndexer, MQTTService, Brain, BrainFTS, REMCycle, Reflection, Vision, Surface, Home, Approvals, SchemaBuilder, DebugLog). The gateway creates services, then calls registry.SetServices() after construction.

## CLI Commands

The binary is `bin/conduit`. Default behavior (no subcommand) starts the server.

- `server` — Start the gateway (default)
- `version` — Show version, git commit, build date
- `token` — Token management (create, list, revoke, export, info)
- `pairing` — Telegram user pairing management
- `tools` — Tool discovery (list, describe, schema, examples)
- `tui` — Launch the BubbleTea terminal UI client
- `ssh-server` — Start the standalone SSH server for TUI access
- `ssh-keys` — SSH key management (list, add, remove, init)
- `auth` — OAuth authentication for AI providers (login, status, logout, refresh)
- `maintenance` — Database maintenance (run, run-task, status, config)
- `backup` — Backup/restore gateway data (create, restore, list)
- `brain` — Brain LTM graph operations (export)
- `briefing` — Generate and manage session briefings (generate, show, list)
- `chain` — Manage and execute saved tool chains (list, show, create, run, delete, validate)
- `cron` — Scheduler job maintenance for cron_jobs.json (migrate-tz)
- `policy` — Tool action policy decisions (report)
- `eval` — Run the eval corpus in replay mode (run: markdown/JSONL reports, --baseline regression check)
- `config` — `config accept`: approve the config file after a hand edit (key diff, type yes or --yes); the server refuses to start on an unapproved config (config.VerifyApproved)
- `tls` — HTTPS listener certificate: `show` (mode, port, fingerprint to pin; creates the self-signed certificate if absent), `regenerate --yes`
- `member` — Household members (multi-user phases 1-2): `add <name> [--name --kind --expires-in]`, `list`, `disable`/`enable`, `remove [--purge]` (purge: the member's sessions and messages from gateway.db in one transaction with their surfaces and dead letters, their search.db rows, and `members/<id>/`; rerun on a tombstoned id finishes an interrupted purge), `invite <name>` (member token, shown once), `audit [name]`. `pairing telegram approve <code> --principal m_<name>` pairs a member's chat (an approval supersedes the user's pairings for any other principal; approved rows that disagree drop the chat's messages), `pairing telegram revoke <user-id>` unpairs a user
- `loadtest` — Load test against the AI provider using a mock backend
- `metrics` — Start the metrics dashboard HTTP server
- `restart` / `stop` / `status` — Signal or check a running Conduit process (signals, not HTTP)

## Package Layout

- cmd/gateway/ — Entry point and CLI command definitions (main.go, auth.go, backup.go, brain.go, briefing.go, chain.go, cron.go, eval.go, loadtest.go, maintenance.go, metrics.go, pairing.go, process.go, signals.go, ssh.go, ssh_keys.go, tools.go, tui.go). Build-tagged optional_*.go files blank-import the optional tools (with_datadog, with_k8s, with_pagerduty, with_sre, with_mqtt, with_ssh, with_unifi).
- cmd/recall-events-converter/ — One-off converter for brain recall-events logs
- deploy/ — systemd unit, `conduit-maintenance.service`/`.timer` (nightly `conduit maintenance run`), compose file, `podman/` (Quadlet units), `kubernetes/` (kustomize base: single-replica StatefulSet, maintenance CronJob component, example overlay, admin pod), MIGRATION.md (systemd → container). The image (Containerfile: core default target, `toolbox` target with bash/git/ssh/python3) runs tini as PID 1 and sets `CONDUIT_CONFIG=/etc/conduit/config.json`, the `--config` default when set (cmd/gateway/main.go `defaultConfigPath`); `container_config_test.go` pins configs/container/conduit.json and deploy/kubernetes/base/conduit.json to the image layout
- internal/gateway/ — Core gateway orchestration, WebSocket handling, HTTP endpoints, context usage tracking, direct client for TUI, heartbeat integration. Includes ContextBudget (context_budget.go), FuelGauge (fuel_gauge.go), VisionAnalyzer adapter (vision_adapter.go). Mid-turn steering (turn_runner_steer.go, conduit-5uw3): a human message queued behind a running turn with the same `TurnRequest.SteerScope` (channel chat+user, one WS connection, one TUI client) is offered to it; the tool loop folds it in at the next round boundary (tools.SteeringSource) and stores it before the reply, else it runs as a normal turn. A folded WS/TUI request ends with a `steered` command_response (with request_id), never a StreamStart/StreamEnd. A turn outlives its connection; stop-on-disconnect is opt-in per session with a grace period (ws_disconnect_policy.go, `session_switch` action `policy`, `tui_` sessions only). A WS turn's frames go to the connection that started it while it lives, then to the connections that have the session open (wsTurnSink.send). `sendToClient` drops stream deltas for a full send buffer and closes the connection on any other frame (dropSlowClient). WS frame handlers run through goSafe/runControl: a panic is logged, not fatal, and session/command frames are bounded per connection
- internal/ai/ — AI provider routing, conversation management, tool execution loops, streaming, pricing (PricingResolver in pricing.go)
- internal/agent/ — Agent personality system: interface definition, Conduit agent implementation, prompt builder with section-based prompt construction
- internal/models/ — Anthropic API models: typed Messages API request/response structs and AnthropicTool (messages.go)
- internal/tools/ — Tool registry (registry*.go: registration, lookup, enable/sandbox, execute, skills bridge, optional tools, selftest), execution engine with parallel support, plus top-level tool files:
  - execution*.go, execution_adapter.go — Tool execution engine and adapter (dispatch, parallel/same-path grouping, loop, format, timeout/drain, middleware, events). HandleToolCallFlow is a for-loop over rounds with an explicit turnState (runToolLoop/roundTrip/advance); golden trace in testdata/toolloop_golden.json
  - chain_state.go, failure_tracker.go, pattern_tracker.go, watchdog.go — Per-turn chain state, failure/pattern tracking, stall watchdog
  - exec.go (Bash; bash_policy.go + shell_lexer.go denylist), fileops*.go (Read/Write/Glob/List), google_workspace.go — Top-level tool implementations
  - code_tool.go — Code tool (experimental code mode, enabled only via `"Code"` in enabled_tools): runs a Starlark (go.starlark.net) script whose `tools.<Name>(...)`/`parallel([call(...)])` calls go through ExecutionEngine.executeSingle (executeSingle puts the engine on the call context, withCodeEngine). Cannot call Code/Chain/SessionsSpawn; 50 calls, 120s/600s timeout; output enveloped as untrusted when a script used an untrustedOutputTools tool (envelopeUntrusted)
  - Tool subdirectories:
    - core/ — Context management, file editing, find, facts, gateway control, memory search, session management, chain, debug log, brain (tiered cognitive memory)
    - web/ — Web search (Brave), web fetch with HTML parsing
    - communication/ — Message sending to channels, status updates, TTS
    - scheduling/ — Cron job tool (includes heartbeat cron integration)
    - vision/ — Image analysis
    - home/ — `Home` tool (registered only with home.enabled; off unless "Home" is in enabled_tools): list/get/act/describe over `types.HomeService`; `act` refuses disarm, freezes the command with `Commander.Prepare` (numbers rounded to what the prompt shows), then by tier: direct needs approvalgate approval unless the turn is live (interactive, not a wake or restart resume) and the MQTT tool's exemption covers the compiled topic, confirm always, locked always and never from a non-interactive turn, `run` (scene/script) always approval whatever the tier and never from a non-interactive turn; the approver is told "Command sent: …"; classified `home.<domain>.<command>`; output in the untrusted envelope (a Chain result is enveloped too when a step used an untrusted-output tool, execution_untrusted.go)
    - schema/ — Static schema hints plus channel/workspace parameter discovery
    - args/ — Shared argument parsing helpers for tool implementations
    - debuglog/ — In-memory ring buffer backing the DebugLog tool
    - mqtt/ — MQTT tool with action dispatch (status, topics, recent, history, publish) (build tag with_mqtt)
    - datadog/ — Datadog metrics/logs/APM/monitors tool (with_datadog)
    - k8s/ — Kubernetes management tool with security controls (with_k8s)
    - pagerduty/ — PagerDuty incident/on-call tool (with_pagerduty)
    - sre/ — SRE incident correlation engine across tools (with_sre)
    - ssh/ — SSH remote execution tool: pool, fanout, inventory, SCP, tunnels, audit (with_ssh)
    - unifi/ — UniFi Network/Protect API tool (with_unifi)
    - Optional-tool packages have register.go / register_stub.go pairs selected by build tag.
- internal/tools/types/ — Single source of truth for tool-related types and service interfaces (Tool, ToolServices, GatewayService, ChannelSender, SearchService, MQTTService, BrainService, BrainFTSSearcher, VisionAnalyzer)
- internal/channels/ — Channel adapter interface + manager; subdirectories:
  - telegram/ — Native Telegram adapter with pairing system (pairing storage, CLI, photo support)
  - tui/ — TUI channel adapter with factory for in-process BubbleTea connections
- internal/sessions/ — SQLite session store with in-memory processing-state tracking (SessionStateTracker: idle/processing/waiting/error/canceled, metrics, stuck-session detection). The gateway TurnRunner is the only writer of turn states (turn_runner_state.go: Processing at turn start, Idle on success/cancel, Error on failure/panic); sub-agent cancel sets terminal Canceled; Waiting is currently never set (approvals are non-blocking).
- internal/mqtt/ — MQTT event ingest: paho client wrapper, per-topic ring buffers, service with background pruning, adapter to tool-layer interface. `OnEvent` observers (panic-contained, see retained messages); `AddSubscriptions` (subscriptions.go, before Start only: later it warns and does nothing) adds FEED-ONLY filters for the gateway (home entity sources) unless an owner filter covers them: a message only they match reaches only `OnAllEvents` observers (the home sources) and skips the buffer, retained store, device list and `OnEvent` observers (event rules), and `Status().SubscribedTopics` lists only mqtt.topics (`FeedSubscriptions` lists the rest); owner filters are compared without a `$share/<group>/` prefix; `InjectForTest` (tests only) feeds an event as if from the broker; a leading +/# never covers $ topics
- internal/brain/ — Tiered cognitive memory: LTM (SQLite-persisted brain.db), working memory (in-process per-user), scratchpad (LIFO stack). Salience-scored entries with configurable weights: brain_ltm stores base salience and recency is computed at query time (salience.go). Recall-events log with rotation (recall_events.go). Own migration system (migrations.go, brain_migrations table, 9 migrations; runs in brain.New after options are applied). rem/ implements the nightly REM cycle (triage, consolidate, integrate, prune, reflect). Sub-agent WM sharing via parent context.
- internal/reflection/ — SPAR Reflect subsystem: per-tool outcome capture (ReflectionMiddleware), session metrics (SessionReflector), farewell detection (FarewellDetector), ReflectionStore (brain_reflections table). See reference/spar.md.
- internal/config/ — JSON config loading with ${ENV_VAR} expansion. Config struct includes: port, database, AI, agent, workspace, skills, tools, channels, debug, rate limiting, heartbeat, agent heartbeat, SSH, MQTT, brain. `home` (home.go): home devices for rich clients (`enabled` needs mqtt.enabled when zigbee2mqtt or mappings are configured or there is no enabled Home Assistant source, `NeedsMQTT`; zigbee2mqtt, mappings, `home_assistant` (a named `*ha.Config` field, validated at load; `zigbee: "home_assistant"` with zigbee2mqtt configured is refused) and the entities `control` policy, all built at load); `IsHomeSafetyKey`/`HomeSafetyChanged`: update_config refuses home.enabled, home.control.* and home.home_assistant.* like tool_policy, and KeyRisk flags them. Config files are only ever rewritten from their text (rawdoc), never from the parsed struct (`Config.Save` refuses a config holding a home_assistant token, which ha.Config's MarshalJSON would turn into the redaction marker). `Config.Validate()` (validate.go) is called by `config.Load()` and checks port range, AI credentials, channels, workspace, rate-limit sanity, and tool constraints; AI provider credential checks are intentionally soft (warn, not fatal) to allow partial configs, while an enabled integration's own credential is a hard error: the Home Assistant token (like the Datadog and PagerDuty keys) must be set when its section is enabled, and the redaction marker as a token is refused.
- internal/database/ — Gateway DB (gateway.db) SQLite migration system (20 migrations: sessions/messages, auth tokens, telegram pairings, FTS5 search, messages_fts sync triggers, token hash versioning, ingest DLQ, alert history, indexed messages_fts delete/update triggers, canonical timestamps, topics, topic prompt profiles, telegram pairing status, topic owner, rich-client home tiles, home tile span, session surfaces, home tile dismissed, home pages, saved views). Canonical timestamp text layout, formatter and tolerant parser in timestamps.go (StoredTimeLayout, FormatStoredTime, ParseStoredTime). The brain DB has its own separate migrations in internal/brain.
- internal/fts/ — FTS5 full-text search: document chunking, indexing, and search queries (Porter stemming, unicode61 tokenizer)
- internal/ftsquery/ — Turns free-text user queries into safe FTS5 MATCH expressions
- internal/searchdb/ — Dedicated search.db with FTS5 indexes (document chunks, beads, messages, brain LTM). Includes BeadsIndexer, BrainIndexer, MessageSyncer. Migration 4 adds `document_metadata` (bd-3o6h): per-file YAML frontmatter (date, tags, people, projects, category, summary) parsed by `fts.ParseFrontmatter` and written by `fts.Indexer` in the same transaction as the body-only chunks (the gateway.db fallback has no such table and skips it). MemorySearch's `tags`/`people`/`projects`/`category`/`date_after`/`date_before` args pre-filter candidate files through it (`types.DocumentMetadataSearcher`), and `summary_only` lists frontmatter summaries without searching; no filter args = unchanged behavior
- internal/auth/ — Token auth (conduit_v1_ tokens: 128-bit entropy, Base58, HMAC-SHA256 hash storage), OAuth support, CLI token management. Token roles (roles.go) live in auth_tokens.metadata["role"]: owner (any session, may approve), automation (own sessions only, never approves, non-interactive turns) or member (plus metadata["principal"] = m_<name>, minted only by `conduit member invite`; `TokenPrincipal`; set-role never makes or unmakes one); untagged tokens are owner. WebSocket enforcement is in gateway/ws_access.go
- internal/backup/ — Backup/restore (`conduit backup`), manifest 2.0 written LAST (records exclusions, warnings, `secret_entries`, `access_entries`; readers scan for it, one only, 16 MiB cap; 1.0 archives still restore): gateway/brain DBs as VACUUM INTO snapshots (`file:` URI path escaped), config + its `.approved` snapshot, workspace, optional skills, SSH keys the config places outside the data dir (`ssh/`), the data directory (`datadir/`) and credentials the config keeps outside it (`external/<name>`, names fixed by `externalKinds`: oauth, mcp_token, tailnet, secrets_file). The data directory is include-by-default: statedir/ (stdlib only) walks it and lists exclusions with a reason (pidfile, restart breadcrumb, logs/ unless --include-logs, SQLite sidecars, search/vector indexes, `<db>.backup.*`, archives and `.conduit-backup-*.partial`, files archived in their own section, symlinks); other SQLite files there are snapshotted (failure = warning, not abort). Secrets: `statedir.IsSecret` (case-insensitive: auth/, tls/, tailnet/, ssh/, auth.json, .env, tui.json, ssh_host_key, authorized_keys) plus every credential path the config names (`credentialPaths`: secrets_file, mcp token, tailnet state, ssh keys, TLS files, remote_ssh identities, kubeconfigs, MQTT client certs), wherever they lie; --no-secrets drops them (DBs and config stay). Files are opened O_NOFOLLOW and must be the scanned inode; workspace/skills symlinks leading out of their tree are never followed; unreadable files are skipped with a warning. Archive written 0600 via temp+rename. Restore builds one `RestorePlan` (restore_plan.go) that --dry-run prints, that is printed before every real restore (also --force) and then followed entry by entry (archive must be unchanged): WRITE/MKDIR/CHMOD/KEEP/SKIP/REJECT, destinations outside --data-dir/--workspace-path, sidecar deletions; external/ only with --restore-external, authorized_keys (anywhere) and ssh/ only with --restore-ssh-keys, --skip-config also keeps the config's approval records; existing section roots are never chmodded; modes via `statedir.FileMode/DirMode` (secrets 0600/0700, group/other write masked); system directories/home/"/" refused as roots (`checkRoots`); entry count and total size bounded (--max-entries, --max-total-size)
- internal/middleware/ — HTTP auth, WebSocket auth, rate limiting. RequestID middleware (request_id.go) injects a `request_id` into every request context; slog-based structured logging uses it for correlation throughout auth and rate-limit handlers.
- internal/ratelimit/ — Sliding window rate limiter implementation, plus TokenBuckets (token_bucket.go: per-key token buckets with a pluggable clock, Refund for two-limiter checks, idle full buckets pruned, a new key beyond the cap refused; stdlib only)
- internal/monitoring/ — Gateway metrics, event tracking, metric aggregation, heartbeat metrics. TokenWindowTracker (token_usage.go) records API token usage in rolling hour/day windows.
- internal/heartbeat/ — HEARTBEAT.md task execution, result processing, task types, quiet-hours deferral (deferred.go, SharedAlertQueue-backed deferred.json). All delivery goes through DeliveryRegistry (delivery.go: CircuitBreaker + AlertAuditor → alert_history) with a ChannelSenderDeliverer (delivery_channel.go) and bounded background retries per alert_retry_policy (delivery_dispatch.go).
- internal/skills/ — Skill discovery from SKILL.md files, loading, validation, tool adaptation, manager
- internal/maintenance/ — On-demand database cleanup/optimization tasks behind `conduit maintenance` (no background schedule or maintenance window). Session cleanup prunes only automated sessions (key prefixes cron_/heartbeat_/subagent_/test_, config `maintenance` section; telegram_/tui_ are never prunable), plan/execute share one selection (retention.go), VACUUM INTO backups are 0600 (backup.go) and rotated to the newest `maintenance.keep_backups` (default 3, 0 = all; exact `<db>.backup.<ts>` names only, backup_rotation.go). fts_rebuild (fts.go) repairs gateway.db messages_fts drift; `run` order is session_cleanup, fts_rebuild, database_maintenance
- internal/scheduler/ — Cron job scheduling with interfaces
- internal/ssh/ — SSH server via Wish with key management (server.go, keys.go)
- internal/tui/ — BubbleTea terminal UI: chat view, sidebar, tab bar, status bar, tool activity display, Lipgloss styling, client interface
- internal/version/ — Version info injected via ldflags at build time
- internal/protocol/ — Message type definitions (messages.go) shared across packages. messages_entities.go: `entity_state`/`entity_command`/`entity_result` and capability `entities`; `EntityCommand.Validate` bounds the frame; `code` and `confirm_token` are `entities.Secret` (every fmt verb, slog, JSON and text encoding print `[redacted]`; `Reveal` reads them). awaiting.go: the `[[awaiting-user]]` marker the model ends a reply with when it waits on the user (asked for in the Display note only); the turn pipeline strips it (`TurnResult.AwaitingUser`), the WS sink keeps it out of deltas and reports `stream_end.awaiting_user`
- internal/tokens/ — Token generation (generator.go) and formatting (format.go) utilities
- internal/approval/ — Generic human-in-the-loop approval primitive (manager, request origin)
- internal/principal/ — Who a turn acts for (multi-user design phase 0; stdlib only): `owner`, `system` or a member `m_<slug>`; `With`/`From` on the context (missing or invalid = system, never owner), `IsOwner` is the only owner test. Resolved at ingress only: channel messages by `channelPrincipal` (Telegram adapter sets `IncomingMessage.Principal`, `json:"-"`, from the pairing's metadata `principal`; none = owner, so existing pairings stay owner; `pairing telegram list --include-expired` shows a PRINCIPAL column), WS/HTTP from the token role (`auth.RolePrincipal`: owner/untagged = owner, automation = system; `Client.TurnPrincipal`), TUI owner, cron/heartbeat owner, sub-agents the spawner's ctx, MCP system, wakes the session's. `TurnRequest.Principal`; `TurnRunner.turnPrincipal` (turn_runner_principal.go) records it once on the session (`sessions.ContextPrincipal`, `Store.StampSessionPrincipal` json_insert, never overwritten; the generic context setters refuse the key) and a turn without one takes the session's. Owner gates need the owner principal AND what they needed before: `isOwnerTurn` (session access, sub-agent cancel, topic tool scope, Find), `homeWriteAllowed`, channel `/topic` owner scope; steering folds only same-principal messages. Policy records, approval audit lines/tickets and home audit lines carry `principal`
- internal/members/ — Household members (multi-user design phase 1; stdlib only): registry `<data_dir>/members/members.json` (0600 in a 0700 dir, written only by `conduit member`, never created on read; `Store` re-reads it on mtime/size change, so a disable in the CLI applies at the next check; unreadable = every member refused and `Any` true; removed members leave tombstones and their ids are never reused), `Limits` (daily/monthly USD, per-turn reserve, models, turns/hour, max tool rounds, web searches/day; defaults filled by `Effective`), per-member ledger `members/<id>/usage.json` (spend plus the turn-rate and tool-quota counters, so restarts reset nothing; fail closed: a corrupt file, a missing file for a member the audit shows turns for, or a failed write refuses the member's turns until fixed; spend from a failed write is kept in memory), one running turn per member (`AdmitTurn` returns the slot's release), audit `<data_dir>/logs/principals.jsonl` (metadata only, 5 rotated generations of 10 MiB, refusal lines limited to 30/min per member with a `refusals_suppressed` count). Enforcement: `principal.MemberTools` (internal/principal/tools.go: WebSearch, WebFetch, StatusUpdate, Canvas, Widget, Notes, Brain, MemorySearch; default deny, golden test; `principal.MemberOnly` = Notes, hidden from owner/system catalogs, prompt Tooling and MCP, refused at ExecuteTool) is applied at the catalog (ai/router_principal.go `memberCatalog`, by `principal.Effective`: the turn's principal, or the session's when it is a member's) and at `Registry.ExecuteTool` (tools/registry_principal.go, before enable/validate/policy; `MemberToolGate` = quotas + audit); at most 3 WebFetch calls per member round (tools/execution_rounds.go), `tools.WithMaxToolRounds`, `tools.WithRoundGuard` (ends the loop between rounds when the turn's own cost reaches the cap). Spend: `ai.WithCallLedger` collects every metered provider call of the turn (meterCall, failed calls that reported usage included), charged by `memberTurnSink.settle` on every exit (reply, error, /stop, panic via defer). Member prompt: agent/prompt_member.go section allowlist (neutral member Identity, Runtime without host/repo, Member Context, Wake, Display, SOUL.md only, member Tooling, Tool Strategy/Integrity, Error Recovery, Safety, Reply Tags, Silent Replies, Time), golden testdata/prompt_member_golden.txt, cache key `:p=<id>`; members' Display note never lists client tools/nodes or the home screen (`memberDisplayPromptFor`). Gateway: gateway_members.go (registry, gate, audit, member slash commands and help, `resolveChatSessionFor`: a member's chat ignores topics and uses `Store.GetOrCreatePrincipalSession`, a chat moved between principals starts a fresh session), turn_runner_members.go (`admitPrincipal`), ws_members.go (member tokens: connect check, `principal:<id>` user (no one else may name it, `wsUserID`), closed when disabled, `gateway_info.principal`/`features`); members' turns skip SPAR reflection, state distill, compaction (requests are trimmed to the window instead), DebugLog and reflection capture; steered member messages count against the turn rate; owner tools never see members' sessions (`ownerSearcher` and `Store.SearchMessages`/`ListOwnerSessions` filter in SQL before LIMIT, and only once `Store.SetHasMembers` says the install has or had members, SessionStatus, CanAccessSession, WS access and session list, the TUI's switch/chat/commands/list, channel commands on another principal's session); member tokens are refused on `/metrics`, `/prometheus`, `/api/channels/status`, `/api/test/message`, and read only `/api/media` ids shown on their own sessions' surfaces (a member's scene cannot reuse a stored media id); member fetches (WebFetch, canvas image URLs) block private ranges, this host's interface networks (`httpsafe.HostPrefixes`, IPv6 widened to /64) and `tools.web.member_deny` (CIDRs/IPs/host names, for hairpin NAT); approval replies must come from the ticket's principal (`approval.Inbound.Principal`); token client names starting `principal:` are refused
- Member memory (multi-user phase 2): `<data_dir>/members/<id>/` holds `notes/*.md` and `profile.md` (members/notes.go: names not paths, symlinks refused, 0700/0600, nothing created on read, caps from `Limits` MaxNotes/MaxNoteBytes/MaxProfileBytes/MaxStoreBytes) and `brain.db` (the member's own Brain: gateway/member_stores.go opens it lazily with `brainConfigOptions` (configured recency weight) minus the recall-events log, no auto-promotion, at most 8 idle open, closed on disable/remove (checked every call, swept at turn admission) and at shutdown; gateway/member_brain.go applies MaxBrainEntries, key/value sizes and MaxStoreBytes before writes, no consolidate/graph). Tools reach them only via `types.ToolServices.For(principal)` (tools/types/members.go: a member's view holds only its own Brain/Notes/MemberMessages plus WebClient and Surface; owner/system get the services unchanged); Brain and MemorySearch branch to member implementations (tools/core/brain_member.go, memory_member.go: notes, own Brain, own sessions via `sessions.Store.SearchPrincipalMessages`, SQL-scoped before ranking) and carry member descriptions (`types.MemberToolDefinition` → `ai.Tool.MemberDescription/MemberParameters`, used by `memberCatalog`). Memory writes are audited as `memory_write` (tool, action, bytes; never content). Member prompt: Member Memory, dynamic Member Profile and Member Recall (agent/prompt_member_memory.go via `agent.MemberMemory`, implemented by the member stores). No per-member state file or SPAR reflection yet
- internal/policy/ — Tool action policy (conduit-25lt.2): tools implement policy.Classifier (Message, email skill, google_workspace) to map a call to dotted action classes; one allow/ask/deny table (config `tool_policy`, refused by update_config) plus the origin rule (non-interactive: ask→deny). Shadow mode for tools: Registry.ExecuteTool records every decision to <data_dir>/logs/policy-decisions.jsonl and never blocks; `conduit policy report` reviews it. Enforced (even in shadow mode) only on the two tap paths: `home.mqtt.publish` for direct publishes from surface action taps (gateway/rich_client_action_mqtt.go) and `home.<domain>.<action>` for entity_command taps (gateway/rich_client_entities_command.go); deny refuses, ask refuses an entity tap and turns an MQTT action tap into a turn
- internal/topics/ — Topic switcher store (conduit-43vk): topics + per-chat pointers (gateway DB, migration 11). The gateway's `resolveSessionForChat` (gateway/topics.go) is the channel-ingress choke point: no pointer = `GetOrCreateSession` unchanged, active topic = its `topic_`-prefixed session (excluded from `GetLatestSession`). `/topic`/`/home` (topics_commands.go) and the topic_* tools (tools/core/topics.go, via `core.TopicManager` on the Gateway) share topics_ops.go. Topic prefix/persona reach prompt build via `types.WithTopicPrompt` → agent "Topic" dynamic section; outbound from a topic session is tagged `[slug] `. Per-topic prompt profiles (conduit-331g, `topics.prompt_profile`, migration 12, `topic_profile` tool): `Gateway.topicProfileSession` stamps the profile into a per-turn copy of the session context (`sessions.ContextSkillFilter`, `sessions.ContextSkip`) and the agent narrows Skills/Project Context from those keys; SOUL.md is never skipped; no profile = byte-identical prompt (testdata/topic_profile_noprofile_golden.txt). See reference/topics.md
- internal/briefing/ — Session briefing generation (used by the `briefing` CLI; stored in brain LTM)
- internal/chain/ — Saved multi-tool chain definitions (variables, steps) behind the `chain` CLI and Chain tool
- internal/constants/ — Shared constant values
- internal/datadir/ — Single source of truth for data-directory paths (env overrides)
- internal/hoststat/ — Host readings for `GET /api/status` (stdlib only): load, memory, data-disk space, kernel from /proc and statfs on Linux (other systems: runtime facts only), plus rule-of-thumb health checks (`Checks`, ok/warn/crit). The handler is gateway/status_api.go (owner tokens)
- internal/httpsafe/ — Outbound-HTTP safety helpers: bounded body reads, SSRF checks
- internal/entities/ — Home entity registry (stdlib only; package doc has a "for the wiring code" section; wired by gateway/rich_client_entities*.go): normalized `Entity` (JSON = the entity_state entry of the home contract; optional `area` and snapshot-only `history`, both omitted when empty; `Identity` names the physical device, never sent; `History` is set only by the gateway pusher and dropped by sanitize), `History` (history.go: in-memory numeric state readings for sparks bound to state: 120 points per entity, appended only on change and never older than the last, at most 256 entities with least-recently-referenced eviction outside the current reference set, 15 min grace, Reference/Record/Points, concurrent-safe), `Registry` (bounded, cleans broker text, per-source views with priority, change-only `Subscribe(func(Change))` delivered by one dispatcher goroutine with per-entity coalescing bounded at 2×MaxEntities (overflow → one `Resync` change with the full list), panic recovery, `Close` safe from inside a subscriber), sources `Z2M` (zigbee2mqtt bridge/devices streamed and capped by `max_devices_bytes`, unsafe friendly names skipped, light/switch/fan/cover/lock + sensors, ids stable by ieee|domain|endpoint|property, `<base>/<name>/set` via an injected `Publisher`, refuses when the id now names another device) and `Mappings` (config topic → read-only sensor), `Policy` (direct/confirm/locked tiers; lock/alarm always locked, allow list, sensors never controllable; scene/script (home contract v1.5, action `run` with no value, capability `run`) are confirm whenever no tier list or override names them (`confirmByDefault`, not in DefaultTiers), prompts `Activate “…” (scene.x)?` / `Run “…” (script.x)?`) and `Commander.Do` (shown checked before lookup, generic client errors, confirm tokens bound to conn+identity+action+value with per-connection caps, issuing rate-limited per connection, command limits charged on execution, disarm tap-only with a wrong-code lockout, an arm the source refuses with `ErrCodeRequired` asks a tap for the code (needs "code", fresh token, command_code.go) and is refused to the agent, tokens record their step (confirm/code) and a code is used only with a code-step token, wrong codes of disarm and arm share one per-entity lockout of coded commands (one coded execution per entity in flight, attempts reserved before execution and refunded unless wrong, only a successful disarm resets the count), audit callback with the connection key, `ForgetConn` on close, `Confirmations(conn)`; for the agent `Prepare` freezes a command (toggle resolved, numbers rounded to the shown precision with 0<x<1 → 1 for brightness/percentage/position, gateway-written text, identity) and `Request.Identity` (required for OriginAgent) refuses a device that took over the id, `Request.Caller` is copied to the audit event; `Registry.SourceOf`, `Registry.Counts` (no copies), `Z2M.CheckRawPublish` (typed `RawPublishError` reasons), `Z2M.ClassifyTopic`/`DevicesReceived` (z2m_topics.go) for the gateway's guard and health check); `Secret` (secret.go: value in a closure, so even reflection prints no value) holds the alarm code and confirm token in `Request` and on the execution context (`CodeFromContext` returns a Secret); `ValidateMappings`/`Z2MConfig.Validate` for load-time checks; a Publisher's `*Error` code (unavailable) is kept by Z2M.Execute; `CleanName`/`CleanState`/`Number` (export.go) give outside sources the registry's own bounds; `ErrCodeRequired` (a device needs a code)
- internal/entities/ha/ — Home Assistant entity source (stdlib only; wired by gateway/rich_client_entities_ha*.go; package doc has a "for the wiring code" section): `Config` (`home_assistant` section: url/token with cfg:"env", token redacted by String/LogValue/MarshalJSON and a placeholder token refused by Validate, `zigbee` zigbee2mqtt|home_assistant, domains, exclude globs, max_entities, `read_only` (the wiring passes a nil Caller)), `Source` fed by a transport (`SetRegistries(Registries)` with incompleteness flags and a generation, `SetStates` full dump, `HandleStates` batches, `RegistryChanged`/`DeviceChanged` immediately on entity/device registry events: those ids stop taking commands until a later refresh, stale marks reported, `SetConnected`: commands need the WebSocket, the REST fallback is read-only, `SetUnitSystem`): normalizes HA states to the home contract v1.2 on arrival (scenes and scripts per v1.5: scene always idle, script running/idle, `last_run` RFC 3339 UTC from the scene's state or the script's last_triggered; `run` is scene.turn_on/script.turn_on with entity_id only; take order device domains, binary_sensor, scene, script, sensor; `CallClassOf` (timeouts.go) is the one per-domain call-budget table haclient and the gateway read: 20 s lock/cover/alarm/climate, 9 s scene, 5 s else), skips disabled/hidden/config/diagnostic/excluded entities and (default) every zigbee2mqtt-discovered device, fails closed on incomplete registries, caps states (never registry entries) deterministically, identity `ha:<platform>:<unique_id>`, `Execute` compiles commands to service calls through an injected `Caller` and maps `*CallError` kinds (a disarm failure other than transport/not found/token is `entities.ErrWrongCode`; code required → `entities.ErrCodeRequired`); climate mode + temperature is set_hvac_mode then set_temperature; `Stats`, `ZigbeeIEEE`, `Live`, `LastEvent`
- internal/haclient/ — Home Assistant transport for internal/entities/ha (gorilla/websocket; run by gateway/rich_client_entities_ha.go): `Run` keeps a WebSocket session (auth, get_config, subscriptions, registries, get_states; auth_invalid stops it with `ErrAuthInvalid`), entity/device registry events to `RegistryChanged`/`DeviceChanged` at once (area events mark nothing), stale-mark warning, bounded coalescing event queue delivered as `HandleStates` batches with resync on overflow, debounced registry refresh, dropped registry elements counted (registry marked incomplete), ping keepalive, backoff reconnect with full resync, `GET /api/states` poll while down; `CallService` (ha.Caller) over the socket only (wrong/missing code from structured translation keys only; socket down = KindNetwork), 20 s for lock/cover/alarm/climate, 9 s for scene, else 5 s (`ha.CallClassOf`), no redirects, no proxy, TLS verified (`ca_file`), one warning for http://; never logs bodies or the token; `Health()`
- internal/logging/ — slog-based structured logging with request-context fields; stderr goes through redact.NewWriter
- internal/mcp/ — MCP server exposing Conduit's tools to external MCP clients (bearer auth, calls via the ExecutionEngine)
- internal/procutil/ — Process-execution helpers shared by the Bash tool and others (process groups, platform splits)
- internal/redact/ — Scrubs credentials (e.g. Telegram bot tokens) from strings, errors and log output; NewWriter wraps stderr
- internal/sandbox/ — Single file-path containment check shared by file tools, plus the protected-file set (protected.go: the gateway's config.json, its .bak and approved snapshot, registered by Gateway.SetConfigPath). Write/Edit/scp_download call `sandbox.CheckWrite`; Bash runs the best-effort `protectedPathDenial` (tools/bash_protect.go). The config changes only via update_config (classifier `config.KeyRisk`, approval-weakening warnings, `config_file` full-file mode); startup refuses a config that differs from `.<config>.approved` (hash recorded in <data_dir>/config) until `conduit config accept` (config/approved.go, cmd/gateway/config_accept.go); Bash commands carry CONDUIT_TOOL_SHELL=1 and accept refuses to run there
- internal/tlscert/ — Certificate sources for the optional HTTPS listener (config `tls`, gateway/tls_listener.go): self-signed kept under <data_dir>/tls and pinned by clients, operator files with reload, or ACME (autocert, TLS-ALPN-01). With TLS on, the plain listener is loopback-only unless `tls.keep_plain`. See docs/rich-client.md
- internal/surface/ — Scene graph for rich clients (stdlib only): node schema and validator (schema.go, `specs`; property kinds in schema_props.go), store, hub, home tiles. The agent learns the vocabulary in two steps: `SchemaIndex()` (one line per node type) is in the Canvas tool description, and the Canvas/Widget `describe` action returns properties, notes and guides (doc.go). Owner clients can add presentational leaf node types in `client_hello.nodes` (client_nodes.go: plain-data props only, never a built-in type; saved in <data_dir>/surface/client-nodes.json and loaded before any saved scene). Owner clients can also declare tools the agent may run through them (`client_hello.tools`, client_tools.go); the `Device` tool (tools/display/device.go) lists, describes and calls them, the hub validates and routes a call (client_call.go, `client_call`/`client_result` frames, gateway/rich_client_calls.go) and fails with no_device when no client that offers the tool is connected; a call is checked against each target client's own declaration, a closed connection fails its waiting calls (`Hub.FailClientCalls`), and every call is a policy action `device.call.<tool>`. A tool declared `queue` is kept for a client that is away and sent when it next connects (client_queue.go: 20 calls and 7 days per client name, <data_dir>/surface/client-queue.json, `Hub.DeliverQueued` from the hello; also kept when a connected client does not answer, re-sent under the same call id, so delivery is at least once). Home pages (home_pages.go model and reference rules: id, then number, then case-insensitive name; home_pages_hub.go `PlaceHome`/`SetHomePage`/`RemoveHomePage`; home_forms.go): 1-9 pages, tiles carry `Widget.Page` ("" = first page), a scene-less widget is a placement-only entry for a built-in tile (`Widget.PlacementOnly`, never validated, refreshed or indexed); every home op is delivered as a `HomeChange` with a paged form (snapshot `pages`, widget `page`, `home.pages` op) for clients with `surface.home.pages.v1` and a legacy form byte-identical to the pre-pages frames for the others, both on one rev sequence (an op an older client must not see becomes a home snapshot at that rev); a removal sends the moved tiles' `widget.put` before `home.pages`; "end of a page" and every move sort by `Widget.HomeOrder` (stored order, else the client default: built-ins 10..50, others 1000; home_order.go) and renumber the page 10, 20, … instead of tying at the 1000 cap; a first-page change pins unplaced built-ins to the old first page; a home put without order keeps the order; a root-less row whose id is not built-in is dropped at load (`SetHomeLoadWarner`). gateway/rich_client_home.go: `HomePagesCapable`, `deliverHomeOp`, `handleSurfacePlace` (`surface_place`, owner home connections, runControl-bounded, unknown tile/page → snapshot), `homeStore.LoadHomePages`/`SaveHomePages` (one transaction); the Display note adds `- Home pages: 1 Home, 2 …` only with more than one page. Saved views (views.go model, fields and rules; views_data.go merge; views_hub.go state, persistence, canvas views; views_home.go tile/page views, home tile fields, `PatchHomeData`): canvas/tile/page views, at most 64, gateway-wide and owner-only, names unique across kinds; `Canvas save/show/views/forget` and `Widget save/show/save_page/show_page` (tools/display/views.go; owner/scheduled turns only; under 1 MiB per view; show_page checks everything under the home lock, puts the view's tiles, then removes the page's others, `PartialShowError` after a change; write-back skipped when the view's version changed; only pictures the data touches are imported; a tile view shown under another id gets no schedule unless `refresh_every`; `Widget patch data` needs slot home and merges under the home lock; a node patch drops fields whose node is gone and reschedules); `show` merges `data` into the named field nodes (shallow, null removes, id/type fixed, unknown field refused with the field list), re-validates, goes through Apply/ApplyHome/SetHomePage and writes the merged data back; views are re-validated at load (`SetViewLoadWarner`); `Widget.Fields` (json:"-", never on the wire) on home tiles from views or `put fields`, refreshed by `Widget patch data` (fields prompt in gateway/rich_client_home.go). gateway/rich_client_views.go: `viewStore` (surface_views), `surface.views.v1` (owner surface clients) gets `surface_views` after hello and on list change, `surface_view_show` (runControl; `session_key` required, never the active session; access checked by `surfaceSessionAllowed`; the requester is made to watch the session, refused at the watch cap via `Client.watchIfRoom`) sets a session canvas from the view's saved data, never starts a turn, and is answered by `surface_view_shown` (after the canvas.set) or an `error_response` with `request_id` echoed and code views_not_allowed/invalid_request/no_session/forbidden/view_not_found/view_not_shown (`surface.ErrViewNotFound`); views dropped at load are deleted from surface_views. Node and tool declarations share one registry (decl_registry.go: per client name, saved, at most eight names, connected clients never evicted via `SetClientLiveness`). An `action` node may carry `mqtt` {topic, payload} (action_mqtt.go: validated at put/patch, exact topic without control characters or surrounding spaces, payload 1-4096 bytes; `Store.ActionMQTT`/`Hub.HomeActionMQTT` return the binding from visible nodes only (hidden/dismissed widgets ignored; `HasAction` unchanged), none when nodes sharing an id disagree). gateway/rich_client_action_mqtt.go: an owner's tap is a direct publish (no turn) only when the MQTT service exists, publish_allowed is on, the topic is approval-exempt and the tool policy table does not say ask for `home.mqtt.publish` (else a turn as before); deny refuses. It goes through the same MQTT service as the tool (`actionMQTT.svc`, set in gateway.go), QoS from config raised to at least 1 by the MQTT client, never retained, 3 s timeout, rate-limited per topic and globally (ratelimit.TokenBuckets with Refund: 5 then 1/s per topic, 20 then 5/s overall; a per-topic refusal costs no global token), answered by `surface_ack` or an error frame (`mqtt_unavailable` for a disconnected broker, `rate_limited`, `mqtt_refused`, `mqtt_failed`), audited as policy class `home.mqtt.publish` origin `tap` (`purpose` = gateway fields first, then `client=%q topic=%q` last); `actionMQTT.guard` (nil unless home devices with a zigbee2mqtt source: gateway/rich_client_entities_guard.go is `actionMQTT.guard(topic, payload)` → `Z2M.CheckRawPublish` (entities/z2m_raw.go), failing closed under the one configured base topic: only `<base>/<device>/set` (JSON object) or `/set/<property>` of a device in the current list, every derived entity in the registry and direct, at least one commandable entity and all of them controllable, keys limited to the properties those entities govern plus `transition`; everything else under the base, and everything before the first device list, is refused; the audit result= is the typed reason `guard_*`). The built-in leaf `entity` node (entity_node.go: `entity` id per the home contract, `label`, `show`) names a home device; `Store.ShownEntities`/`Hub.HomeShownEntities` return the entity ids on visible nodes (hidden/dismissed widgets ignored, templates and nesting included) with a generation that changes exactly when the set does; guide `home` says entity vs action. metric/gauge/spark take an optional `source` {entity, attribute?} (source_binding.go: attribute 1-40 of [a-z0-9_]; the node's value prop becomes optional; reserved for client-declared nodes); `Store.SourceRefs`/`Hub.HomeSourceRefs` return them (IDs, and SparkState = sparks bound to state) separately from ShownEntities, since a source is display only; `CachedSourceRefs`/`HomeCachedSourceRefs` answer from memory only (never load, insert or evict) for periodic callers. `UnusableClientNodes` lists saved client node declarations that no longer validate (e.g. a now-reserved `source` prop); the gateway logs one Warn each at startup. gateway/rich_client_entities*.go (home.enabled): builds the registry, Z2M and Mappings sources and Commander, feeds them from the MQTT service's OnAllEvents, pushes `entity_state` to owner surface clients that declared `entities` (shown set = visible home tiles + the connection's ACTIVE session only; rich_client_entities_shown.go keeps two typed answers: `commandableEntities` (entity nodes only, decides entity_command) and `stateEntities` (entity nodes + `source` references, decides pushes); snapshot entries of state-bound sparks carry `history` from the pusher's `entities.History` (rich_client_entities_history.go: references refreshed at most 1/s or before a snapshot from in-memory scenes only, home sparks recorded with no client connected; a snapshot is also sent when the client's state-bound spark set gains a member; an entry whose history does not fit the frame is sent without it; `fit` (rich_client_entities_push_fit.go) skips an entry that cannot be encoded with one Warn, so a sequence always advances); `commandSet` is a struct only `commandableEntities` builds; one pusher goroutine, 250 ms tick, latest state per id, snapshot after hello/surface_sync/resync/active-session or shown-set change, a client over half its send buffer skipped, catch-up snapshots at most 1/s, frames capped at 512 KiB with a larger snapshot sent as a snapshot plus deltas (home entities first), never blocks or drops a client), answers `entity_command` (limit 20 then 5/s in a bucket on the Client; owner+capable else denied without audit; validation; draining; shown set; tool policy table enforced for `home.<domain>.<action>`: deny and ask refuse; Commander.Do with 3 s; audited like direct publishes, tool `entity_command`). The gateway implements `types.HomeService` for the `Home` tool (rich_client_entities_agent.go: HomePrepare compiles a zigbee2mqtt command and judges its topic with `MQTTServiceStatus.PublishNeedsApproval`; HomeExecute runs `Commander.Do` as OriginAgent with the frozen `Identity`; agent outcomes audited by `auditAgentEntity`, tool `Home`, the turn's origin/session in the record's own fields), adds one fixed "Home devices" line to the Display note when an `entities` client is attached (naming the Home tool only when `Registry.IsToolEnabled("Home")`), and a `home` check to `GET /api/status` (rich_client_entities_health.go: crit broker down (only when an MQTT source is configured) or dispatcher stopped, warn read-only or no zigbee2mqtt device list 60 s after start; counts only). Home Assistant (rich_client_entities_ha.go, `home.home_assistant`): `haclient.Client` as the `ha.Source`'s Caller (nil with `read_only`), Run on its own goroutine for the gateway's lifetime through `haSink` (notes connection changes), stopped before `Registry.Close` with a bounded wait; `auth_invalid` is terminal; priority below the MQTT sources unless configured; commands to its lock/cover/alarm/climate entities get 20 s (40 s for a climate mode+temperature change: two calls), its scenes 9 s, its other entities 5 s (budgets from `ha.CallClassOf`), `HomeExecute` refuses `run` unless the caller is approved and interactive, zigbee2mqtt 3 s (`commandTimeout`, taps and HomeExecute); slow taps (scenes included) have their own per-connection bound of 4 (`trySlowControl`, `Client.slowControl`), over it `rate_limited`, never inline on the read loop; no answer in time is `unavailable` with `no_answer` on the entity_result (contract v1.6; `entityResultFrame` sends it only with ok false and code unavailable), audited `timeout_unknown` (`entities.ErrTimeout`); its health facts (rich_client_entities_ha_health.go): crit auth invalid/stopped/failed to start/not connected 60 s after start/down over 60 s, warn REST fallback/stale registry mark/dropped registry elements/plain http, counts only; `HomeStatus.MQTTUnused`/`HomeAssistant` for the Home tool's SelfTest. See docs/rich-client.md
- internal/media/ — Image store for rich clients (stdlib only): files under <data_dir>/media named by content hash, type sniffed from the bytes (PNG, JPEG, GIF, WebP, TIFF, SVG), dimensions, prune. The gateway (gateway/rich_client_media.go) serves `GET /api/media/<id>`, accepts `POST /api/media` uploads (owner tokens; also copied to `uploads/` in the workspace), resolves canvas `image` nodes through `surface.ImageImporter` (`path` via the sandbox, `url` via httpsafe) and turns a chat frame's `attachments` into turn attachments like a Telegram photo. See docs/rich-client.md
- internal/stt/ — Speech-to-text (Transcriber interface, Whisper backend)
- internal/vecgo/ — Optional VecGo vector/semantic search service and indexer (module replaced from ./vecgo)
- internal/workspace/ — Workspace context loading and caching (core files, daily memory, beads, security, summaries)
- internal/eval/ — Eval harness behind the `eval` CLI (bd-18u): corpus loader (YAML frontmatter rubric + JSONL turns), replay runner, deterministic checks (turn budget, tool allowlist, deny classes, expected fragments, cost), markdown/JSONL reports. Replay only, no model calls; llm_judge items are reported as not judged. Corpus data is synthetic (testdata/, corpus-real-v1/)
- internal/testing/loadtest/ — Load-test harness behind the `loadtest` CLI

## Config Files

JSON config in configs/ directory with ${ENV_VAR} expansion. Key files:
- configs/config.telegram.json — Telegram channel enabled
- configs/config.tools.json — Tools-focused config
- configs/config.skills.json — Skills-focused config
- configs/config-oauth-test.json — OAuth testing config
- configs/examples/ — Example configs for new setups
- config.live.json — Production (gitignored)
- Database path is `database.path` from the loaded config (default `gateway.db`), NOT derived from the config filename. Server, `token`, `pairing` and TUI all use `auth.ResolveDatabasePath(cfg)`; the global `--database` flag overrides it everywhere. `conduit token info` shows the resolved DB and token-secret source (conduit-31jg.48).

Config struct covers: port, database path, AI providers (Anthropic with OAuth or API key), agent personality/identity/capabilities, workspace context (core files, memory, security, caching), skills, tools (enabled list, max chains, sandbox, services), channels, debug logging, rate limiting (anonymous/authenticated tiers), heartbeat loop, agent heartbeat (quiet hours, alert targets, retry policy), SSH server, brain (tiered memory with configurable salience weights).

## Database

SQLite with WAL mode, 5s busy timeout, NORMAL synchronous, foreign keys enabled, 10000 page cache. Connection pool: max 4 open, 2 idle, no lifetime expiry. There are two independent migration systems.

Gateway DB (internal/database, `schema_migrations`), twenty migrations (a `Migration` has `SQL` and/or a Go `Func(tx)`, both run in the migration transaction):

1. Sessions and messages tables
2. Auth tokens table (+ schema_migrations table)
3. Telegram pairings table
4. FTS5 virtual tables for document chunks and messages (with sync triggers, backfill)
5. Messages FTS sync triggers
6. Token hash version column (SHA256 v1 → HMAC-SHA256 v2)
7. Ingest dead-letter queue (ingest_dlq) for dropped messages
8. Alert history table (alert_history) for SRE audit trail
9. messages_fts delete/update triggers find the row with a phrase MATCH on message_id (FTS index) instead of a full-table scan; ids with no ASCII letter/digit fall back to the scan via complementary `_scan` triggers (conduit-3dad). Triggers only, no data change.
10. Data migration (Go func, migration_timestamps.go): rewrites messages.timestamp and sessions.created_at from legacy text (Go `time.String()` with zone + `m=+…`, RFC 3339, CURRENT_TIMESTAMP) into the canonical UTC `2006-01-02 15:04:05.000000000` layout that sessions.updated_at uses (conduit-a636). Idempotent; unparseable/non-text values are left untouched and logged; the messages UPDATE triggers are dropped and restored verbatim around the rewrite so messages_fts is not touched. The sessions store binds `FormatStoredTime` strings for these columns (never a raw time.Time, which the driver stores as `t.String()`).
11. Topic switcher tables `topics` (slug UNIQUE, status active/parked/archived, persona, summary, session_key) and `topic_pointers` (chat_id → topic_slug) (conduit-43vk).
12. Nullable `topics.prompt_profile` JSON column (Go func; skips the ALTER when the column exists, so replays are no-ops) (conduit-331g).
13. `telegram_pairings.status` (pending/approved/superseded; Go func). `IsUserPaired` counts only `approved`; legacy `is_active=0` rows become `superseded` because nothing proves they were approved, so previously paired users re-pair once. Also rewrites pairing timestamps to the canonical layout.
14. Nullable `topics.owner_channel`/`owner_user` (Go func, replay-safe). Set only for topics created by a restricted caller (non-owner WS token, non-interactive turn); such callers see and change only their own topics. NULL = owner topic.
15. `surface_home_widgets`: the rich-client home screen, one row per tile (scene JSON, order, hidden, refresh schedule). Gateway-wide, not per session; see docs/rich-client.md.
16. `surface_home_widgets.span` (Go func, replay-safe): a home tile's width in columns of the client's home grid, 0 = the client's default.
17. `surface_sessions`: a session's surface (canvas and pinned widgets) as one JSON snapshot, written after every applied op and read when a session the in-memory store does not hold is first asked for (surface/persist.go, gateway/rich_client_surface_store.go). Rows unchanged for 30 days are pruned at start and daily.
18. `surface_home_widgets.dismissed` (Go func, replay-safe): a home tile the user closed in a client (`surface_dismiss`) while it has a refresh schedule. The tile and its job are kept, clients do not show it, and its next put or patch clears the flag. A tile without a schedule is removed instead (`surface.Hub.DismissHome`).
19. Home pages (Go func, replay-safe): `surface_home_pages` (id, name, pos; no rows = the one default page `main`/"Home", nothing written until the list changes) and nullable `surface_home_widgets.page` (NULL = the first page). A tile row whose root is JSON `null` is a placement-only entry for a client's built-in tile.
20. Saved views (Go func, replay-safe): `surface_views` (name PRIMARY KEY, kind, description, body = the whole view as JSON, updated_at) and nullable `surface_home_widgets.fields` (JSON list of a home tile's data fields, NULL = none).

messages_fts is a standalone FTS5 table (own content, `message_id` column), so FTS5 'rebuild' cannot resync it with messages; `conduit maintenance run-task fts_rebuild [--dry-run]` (internal/maintenance/fts.go) deletes stale/outdated/duplicate index rows and indexes missing messages in one transaction, and `maintenance status` reports the drift.

Brain DB (internal/brain/migrations.go, `brain_migrations`), nine migrations: 1 brain_ltm; 2 REM support (source_hash, brain_archive, brain_relationships); 3 staleness + source indexes; 4 SPAR brain_reflections; 5 expires_at TTL; 6 warmth; 7 edge last_traversed_at; 8 edge access_count; 9 data migration converting stored salience to base salience by subtracting the configured `recency_weight` (conduit-31jg.53). Because migration 9 depends on configuration, brain migrations run in `brain.New()` after options are applied, and every opener of brain.db (gateway, `briefing`, `brain export`) must pass the configured recency weight.

## Test Patterns

Tests use testing.T with t.TempDir() for isolation. testify assertions available. Integration tests use _integration_test.go suffix. Helper functions like setupTestRegistry() create configured instances with temp directories. No test tags are required: test/integration/ carries none and runs with `go test ./...`. test/scripts/ helpers use the `manual` tag. Mock provider available at internal/ai/mock_provider.go. Test fixtures in test/fixtures/. Test scripts in test/scripts/.

## Tool SelfTest

Tools can implement the optional `SelfTester` interface to provide diagnostic information about their health and capabilities. This allows AI models to verify a tool is functional before relying on it.

### Interface

```go
// internal/tools/types/types.go
type SelfTester interface {
    SelfTest(ctx context.Context, opts *SelfTestOptions) *SelfTestResult
}

type SelfTestOptions struct {
    Verbose           bool  // Include additional diagnostic detail
    IncludeExamples   bool  // Include usage examples in result
    CheckDependencies bool  // Verify dependencies explicitly
}

type SelfTestResult struct {
    Status                  SelfTestStatus          // "ok", "degraded", "failed"
    Message                 string                  // Human-readable summary
    Dependencies            []DependencyStatus      // Required/optional service status
    Capabilities            []string                // Available features
    UnavailableCapabilities []string                // Features currently non-functional
    Examples                []ToolExample           // Usage examples when functional
    Suggestions             []string                // Actionable hints for issues
    TestDuration            time.Duration           // How long the test took
    Details                 map[string]interface{}  // Verbose diagnostic data
}
```

### Status Levels

- **ok** — Tool is fully functional, all dependencies available
- **degraded** — Partial functionality (e.g., MQTTTool connected but publish disabled, SSHTool configured but not connected)
- **failed** — Tool cannot function (missing required dependencies)

### Registry Methods

```go
// Test a single tool by name
result := registry.SelfTestTool(ctx, "Brain", nil)

// Test all enabled tools (5s timeout per tool)
allResults := registry.SelfTestAll(ctx, &types.SelfTestOptions{Verbose: true})
fmt.Println(allResults.Summary()) // "24 tools tested: 22 healthy, 2 degraded, 0 failed"
```

### Example Implementation (BrainTool)

```go
func (t *BrainTool) SelfTest(ctx context.Context, opts *SelfTestOptions) *SelfTestResult {
    result := &SelfTestResult{Status: SelfTestStatusOK, Capabilities: []string{}}

    // Check required dependency
    if t.services.Brain == nil {
        return &SelfTestResult{
            Status:      SelfTestStatusFailed,
            Message:     "Brain service is not enabled",
            Suggestions: []string{"Enable brain in config.json"},
        }
    }

    // Report capabilities
    result.Capabilities = []string{"store", "get", "recall", "list", "delete", "push", "pop", "peek"}

    // Check optional enhancement
    if t.services.REMCycle != nil {
        result.Capabilities = append(result.Capabilities, "rem_cycle")
    } else {
        result.UnavailableCapabilities = []string{"rem_cycle"}
    }

    // Verbose mode: include runtime stats
    if opts.Verbose {
        status, _ := t.services.Brain.Status(ctx)
        result.Details = map[string]interface{}{"brain_status": status}
    }

    return result
}
```

### Tools with SelfTest

All ~30 tools implement SelfTest: ExecTool (Bash), ReadFileTool, WriteFileTool, ListFilesTool (Glob), EditTool, FindTool, FactsTool, MemorySearchTool, BrainTool, GatewayTool, ContextTool, ChainTool, DebugLogTool, SessionsListTool, SessionsSendTool, SessionsSpawnTool, SessionStatusTool, MessageTool, StatusUpdateTool, TTSTool, CronTool, WebFetchTool, WebSearchTool, ImageTool, MQTTTool, DatadogTool, PagerDutyTool, K8sTool, SSHTool, SRETool, UniFiTool, GoogleWorkspaceTool, Home (tools/home; failed when home devices are off, degraded when read-only or the broker or Home Assistant is disconnected; act unavailable only when no source can command).

## Agent Gotchas

### This repo is PUBLIC — never commit private deployment data

github.com/jefflaplante/conduit is public. The live deployment's config, secrets and data live outside the repo (`~/ocgo/config.json`, `~/ocgo/.secrets`, `~/ocgo/.ocgo-secrets.env`, `~/ocgo/*.db`, `~/.conduit/`) and must stay there. In 2026-09 a leaked OAuth token and the owner's e-mails/Telegram IDs had to be purged from history.

- Never copy real values into code, tests, docs, fixtures or beads: API keys/tokens, e-mail addresses, Telegram chat/user IDs, hostnames/IPs of the owner's network, names. Use placeholders (`owner@example.com`, `123456789`, `${ENV_VAR}`) and put real values in `~/ocgo/config.json`.
- Don't build test fixtures from the live DB (session keys embed real Telegram user IDs and usernames).
- **Personal facts count too.** Never copy anything you learned from the live Brain, workspace (USER.md, MEMORY.md, reference/), cron jobs or conversations into the repo: family/pet names, employer, birthdays, travel, home address, solar/home hardware or utility, finances/tickers, private project names, live cron job IDs or names, the live port or client IDs. Tests and docs that need realistic data use obviously synthetic values: `Acme`, `Rex`, `January 1`, `projects.alpha`, `Job A`, port 19999. In 2026-09 these had to be purged from all history a second time.
- `.githooks/` (enabled via `git config core.hooksPath .githooks`) runs `scripts/leak-guard.py` on every commit (staged changes) and push (every pushed commit). It checks credential patterns plus a private denylist at `~/.config/conduit/leak-denylist` (rebuild with `scripts/leak-denylist-build.py` after rotating secrets). Personal terms go in `~/.config/conduit/leak-denylist.extra` as `word:VALUE` lines, which match whole words in any case. `make build`/`make test` enable the hooks automatically (`make hooks`), `make leak-check` scans the work tree, and `.github/workflows/leak-guard.yml` re-checks every push and PR (the private denylist runs there when the `LEAK_DENYLIST` repo secret is set). **Never bypass it with `--no-verify`**; fix the content instead. A genuine placeholder that trips a pattern can carry `leak-guard:allow` on the same line.
- Beads text is exported from `.beads/beads.db` by `br sync` and committed as `.beads/issues.jsonl` — bead descriptions are public too.

### "File was modified" system-reminder is NOT a revert (conduit-358j)

When you `Edit` or `Write` a file, you may later see a system-reminder like:

> `Note: /path/to/file.go was modified, either by the user or by a linter. This change was intentional...`

**This is NOT your edit being reverted.** This is Claude Code's built-in file-change-detection telling you the on-disk content differs from the version you last `Read`. It commonly fires when:

- Another process (another subagent in a sibling worktree, a `make build` run, a git operation) touched the file.
- The Wave orchestrator merged a feature branch into `main` while your subagent was running in a different worktree.
- You ran `go build` / `go mod tidy` which touched generated files.

**It does NOT mean a format-on-save hook rewrote your change.** This project has no `PostToolUse` format hook. The pre-commit hook (`.git/hooks/pre-commit`) only runs `br sync --flush-only` at commit time — it never touches `.go` files. There is no `.pre-commit-config.yaml`, no `.air.toml` in the worktree, no `.editorconfig`, no `.vscode/settings.json`.

**Correct response** when you see the reminder:

1. Run `git diff <path>` (or `Read` the file) — compare actual on-disk content to what you intended.
2. If your edit is present: ignore the reminder, keep going.
3. If it is genuinely missing: don't blindly re-Edit. First check `git log -p -- <path>` or look at sibling worktrees (`git worktree list`) to see who else touched the file. Re-applying a half-applied change on top of a concurrent merge is how bad merge states happen.

**Do NOT:**

- Assume a format hook is eating your edits — there isn't one.
- Switch to `Bash` + `cat <<EOF` or `python -c` atomic writes as a workaround; they have the same observation semantics and just hide the real problem.
- Run `go build` "to settle the hook"; the build doesn't touch source files, it just happens to not re-trigger the reminder because no further reads occur.

### Parallel subagents share the repo but not worktrees

During orchestrated swarms, each subagent runs in its own git worktree under `.claude/worktrees/agent-*/`. The worktrees share the same `.git/` object store but have independent working trees. Files like `internal/tools/types/types.go`, `internal/gateway/gateway.go`, and `internal/config/validate.go` are frequently edited by multiple Wave agents — if your ticket touches one of these, expect system-reminders when other agents merge.

### File organization convention (conduit-2clx)

Large files are split within the same package into focused domain files named `<primary>_<aspect>.go` (e.g. `router_turn_lock.go`, `store_messages.go`, `tool_session.go`), with the primary type and constructor kept in the original file. Aim for ~150–500 LOC per file; nothing exceeds ~750. Split files keep the source file's `//go:build` line. When splitting, prove it's a pure move by comparing per-declaration normalized-source fingerprints before/after (the refactor used a small go/ast `declsig` tool); keep structural changes in separate commits. The full system prompt is pinned by `internal/agent/prompt_golden_test.go` (regenerate with `-update-prompt-golden` only for intentional prompt changes).
