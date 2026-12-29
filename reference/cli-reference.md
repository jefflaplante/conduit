# CLI Reference

Complete reference for all `conduit` CLI commands.

## Global Flags

```bash
conduit [command] [flags]

Global Flags:
  --config string     Config file path (default: $CONDUIT_CONFIG when set, else "config.json")
  --database string   Database file path (default: database.path from --config)
  -v, --verbose       Enable verbose logging
  --pidfile string    PID file path (default: $RUNTIME_DIRECTORY/conduit.pid, else {data_dir}/conduit.pid)
  --version           Show version information
```

## Commands

### server

Start the Conduit Gateway server.

```bash
conduit server [flags]

# Examples
conduit server                           # Start with default config
conduit server --config config.live.json # Start with specific config
conduit server --verbose                 # Start with debug logging
```

### token

Manage authentication tokens for API access.

```bash
# Create a new token
conduit token create --client-name "my-app" --role automation --expires-in "1y"
conduit token create --client-name "temp" --role automation --expires-in "7d"

# List all active tokens (ID prefix, client, role, ...)
conduit token list

# Set a token's role: owner (you) or automation (scripts; own sessions only, never approves)
conduit token set-role 3f2a9c1e automation

# Revoke a token
conduit token revoke 3f2a9c1e   # ID prefix from `conduit token list`

# Show which database and token-secret source (never the secret) are used
conduit token info

# Export token for environment variable
conduit token export 3f2a9c1e --format env

# Tokens revoked (last used, else created) or expired more than 90 days ago:
# list them (default, a dry run), then delete with --yes (housekeeping task tokens_prune)
conduit token prune
conduit token prune --yes
```

Member tokens (role `member`) come only from `conduit member invite`; `set-role` never makes or unmakes one.

### tui

Launch the interactive terminal chat client.

```bash
conduit tui [flags]

Flags:
  --url string     Gateway WebSocket URL (default "ws://localhost:18789/ws")
  --token string   Authentication token (saved to ~/.conduit/tui.json)

# Examples
conduit tui                              # Connect with saved token
conduit tui --token "conduit_v1_..."        # Connect with specific token
conduit tui --url "ws://remote:18789/ws" # Connect to remote gateway
```

### ssh-server

Start standalone SSH server for TUI access.

```bash
conduit ssh-server [flags]

Flags:
  --listen string            SSH listen address (default ":2222")
  --host-key string          Path to SSH host key
  --authorized-keys string   Path to authorized_keys file
  --gateway-url string       Gateway WebSocket URL
  --gateway-token string     Gateway authentication token

# Example
conduit ssh-server --listen ":2222" --gateway-token "conduit_v1_..."
```

### ssh-keys

Manage SSH authorized keys.

```bash
# Initialize SSH key infrastructure
conduit ssh-keys init

# List authorized keys with fingerprints
conduit ssh-keys list

# Add a key from file
conduit ssh-keys add ~/.ssh/id_ed25519.pub

# Add a key inline
conduit ssh-keys add "ssh-ed25519 AAAA... user@host"

# Add a household member's key: it signs in as that member, not as you
conduit ssh-keys add --principal m_alice "ssh-ed25519 AAAA... alice@laptop"

# Remove a key by fingerprint (yours or a member's)
conduit ssh-keys remove "SHA256:abc123..."
```

### chain

Manage and execute saved tool chains (multi-step workflows).

```bash
# List all chains
conduit chain list
conduit chain list --json

# Show chain details
conduit chain show my-workflow
conduit chain show deploy-pipeline --json

# Create a new chain
conduit chain create my-workflow                    # Create scaffold
conduit chain create deploy --from=deploy.json     # Create from file

# Validate a chain
conduit chain validate my-workflow

# Execute a chain
conduit chain run my-workflow
conduit chain run deploy --var env=production --var version=1.2.3
conduit chain run build --dry-run                  # Validate without executing
```

Chains are JSON files stored in `workspace/chains/` that define tool sequences with variable substitution and dependency ordering.

### plugins

Inspect and try the plugins the config declares ([docs/plugins.md](../docs/plugins.md)). Reads the config only; does not need the gateway running.

```bash
conduit plugins list [--json]                     # each plugin: loaded, disabled or error (with the reason)
conduit plugins describe acme [--json]            # tools, arguments, views and the guide the agent sees
conduit plugins call acme list                    # run one tool (args default {})
conduit plugins call acme add '{"text":"Water plants"}' [--json]
conduit plugins view acme today                   # print a view's scene JSON
```

`call` runs the tool with origin `cli` and principal `owner`; a tool failure exits non-zero with the plugin's reason.

### briefing

Generate and manage session briefings.

```bash
# Generate a briefing for recent sessions
conduit briefing generate

# Show briefing for specific session
conduit briefing show <session-key>

# List recent briefings
conduit briefing list
```

### backup

Backup and restore gateway data. Full reference: DEPLOYMENT.md, "Backup and Restore".

```bash
# Create a backup (mode 0600; contains credentials unless --no-secrets)
conduit backup create
conduit backup create --output /path/to/backup.tar.gz
conduit backup create --no-secrets          # leave credential files out
conduit backup create --include-logs        # also <data_dir>/logs
conduit backup create --include-plugin-data # also all of <data_dir>/plugin-data (plugins' private data; an entry with "backup": true is kept without it)
conduit backup create --json                # includes contains_secrets and secret_paths

# Inspect an archive: contents, what was left out and why, warnings
conduit backup list backup.tar.gz
conduit backup list --verbose backup.tar.gz

# Restore (the plan is printed first, also with --force)
conduit backup restore backup.tar.gz --dry-run
conduit backup restore backup.tar.gz --data-dir /srv/conduit/data
conduit backup restore backup.tar.gz --restore-ssh-keys --restore-external
```

Backups include the gateway and brain databases (`VACUUM INTO` snapshots, so un-checkpointed WAL content is included), the config and its approved snapshot, workspace files, the data directory (token-signing key, OAuth store, MCP token, TLS, tailnet, media, surface state, ...) and credential files the config keeps elsewhere; skills with `--include-skills`. SSH server keys are included by default; `--include-ssh-keys` is accepted for compatibility and conflicts with `--no-secrets`.

Restore refuses to run while the gateway is live (the `--pidfile` names a running process, or the `--config` port accepts connections); `--force` only skips the confirmation prompt. SSH keys named by the config and any `authorized_keys` (it grants SSH access) are restored only with `--restore-ssh-keys`; credentials the config kept outside the data directory only with `--restore-external`. Databases are written to a temp file and renamed into place, and stale `-wal`/`-shm` files are removed. Archive entries that resolve outside their target directory (e.g. `workspace/../config.json`), link entries and system directories as restore roots are rejected.

### maintenance

Housekeeping (see [docs/housekeeping.md](../docs/housekeeping.md)): prune old automated sessions, optimise and check every database, report on every store.

```bash
# See exactly what would be deleted (changes nothing)
conduit maintenance run --dry-run

# Run all tasks: session_cleanup, thread_retention, fts_rebuild, database_maintenance,
# then the housekeeping tasks that are due (inventory, db_optimize, fts_optimize, db_integrity)
conduit maintenance run

# Run one task, due or not
conduit maintenance run-task session_cleanup
conduit maintenance run-task database_maintenance
conduit maintenance run-task db_integrity --full

# Every store: sizes, growth, last runs, plans, warnings (read-only)
conduit maintenance report
conduit maintenance report --summary --json

# Database size, sessions/messages per key prefix, what a run would prune, and backups (read-only)
conduit maintenance status

# Effective settings (config file "maintenance" section over defaults)
conduit maintenance config

# Stale config items: unknown keys, old config copies, dead or failing cron jobs,
# what the prune tasks would delete (lists only, fixes nothing)
conduit maintenance config-report [--json]

# Let a destructive housekeeping task delete (its policy must be "on")
conduit maintenance run-task dlq_retention --apply
```

The task names `run-task` accepts are listed in [docs/housekeeping.md](../docs/housekeeping.md#tasks): the four existing tasks, the Phase A tasks (`inventory`, `db_optimize`, `fts_optimize`, `db_integrity`), backups (`backup_create`, `backup_rotate`), prunes (`tokens_prune`, `pairings_prune`, `brain_expired_purge`) and retention (`brain_archive_retention`, `alert_history_retention`, `dlq_retention`, `session_retention_human`). The gateway's own tasks (`surface_sessions_prune`, `media_sweep`, `uploads_sweep`, `rem_cycle`) are listed in the report but run only inside the gateway.

| Flag | Commands | Description |
|------|----------|-------------|
| `--dry-run` | run, run-task | Report what would be deleted/optimised; change nothing |
| `--no-backup` | run, run-task | Skip the pre-delete / pre-VACUUM backup |
| `--retention-days N` | run, run-task, status | Override `maintenance.retention_days` (N >= 1) |
| `--json` | all | JSON output |
| `--verbose` | all | Task log lines |
| `--force` | run, run-task | Deprecated, no effect |
| `--offline` | run, run-task | `thread_retention`: delete from here (only with the gateway stopped); without it the task only plans |
| `--lease-wait D` | run, run-task | Wait this long (default: the larger of 15m and `task_timeout` + 5m) while another run or the gateway's housekeeping scheduler holds the lease, then fail without running anything; while waiting the run records itself and the scheduler yields |
| `--strict` | run | Exit non-zero when a housekeeping task fails, not only one of the four existing tasks |
| `--full` | run-task | `db_integrity`: full `integrity_check` instead of `quick_check` |
| `--apply` | run-task | Let a destructive housekeeping task delete; refused when its policy is not `on` and when `CONDUIT_TOOL_SHELL` is set; without it such a task is a dry run |
| `--summary` | report | Only the summary (state, headline, totals) |

**Database.** `database.path` from `--config`, or the global `--database` (same resolution as the server, `token` and `pairing`). The file must exist; the command never creates a database or runs migrations. It is opened with the server's DSN (WAL, 5 s busy timeout), so it can run while the gateway is running.

**session_cleanup** deletes a session, with its messages, only when:

- its key starts with a prunable prefix (default `cron_`, `heartbeat_`, `subagent_`, `test_`: cron jobs, HEARTBEAT.md runs, sub-agents and the `/api/test/message` HTTP endpoint). Matching is on the literal key prefix, and
- its last activity (the later of `sessions.updated_at` and its newest message) is older than the retention window (default 30 days).

Since conduit-385r, cron and heartbeat runs that give no reply delete their own session when they end (the same deletion: messages, context, `session_summaries` / `claude_code_sessions` rows, the search.db mirror; see [agent-heartbeat.md](agent-heartbeat.md#run-sessions)). gateway.db therefore no longer gains ~200 prompt-only or empty automated sessions a day. The retention prune is mainly a backstop: it removes automated sessions that hold a transcript (runs that replied, sub-agents, test requests) and anything a failed cleanup or an older binary left behind.

Telegram (`telegram_`) and TUI (`tui_`) sessions, and any key with another prefix, are never deleted. `--dry-run` and `status` print what is kept as well: the old sessions and messages that are protected. Timestamps are parsed in Go. Since gateway.db migration 10 (conduit-a636) `messages.timestamp`, `sessions.created_at` and `sessions.updated_at` are stored as canonical UTC text (`2006-01-02 15:04:05.000000000`); older databases mixed Go `time.String()` text with a zone and `m=+…` suffix, RFC 3339 and SQLite `CURRENT_TIMESTAMP`, and the migration leaves any value it cannot parse as it was. A session with an unparseable timestamp is kept.

Before deleting anything a `VACUUM INTO` backup is written next to the database (or to `maintenance.backup_dir`) as `<db>.backup.<UTC timestamp>` with mode 0600, and its path is printed; `--no-backup` skips it. After a successful backup, older backups beyond the newest `maintenance.keep_backups` (default 3; `0` keeps all) are deleted from that directory. Only files named exactly `<db>.backup.<timestamp>` are rotated; other copies next to the database (`*.bak-*`, `*.pre-*`, …) are never touched. `--dry-run` shows which backups the run would remove, and `status` lists the existing backups with the same plan. Deletes run in transactions of `maintenance.batch_size` sessions (default 500). Each session is re-checked inside its transaction and skipped if it changed since the plan. Rows keyed by the session are removed too: messages (gateway.db `messages_fts` follows through its triggers), and `session_summaries` / `claude_code_sessions` rows where those tables exist. If search is enabled and search.db exists, the pruned sessions' rows are removed from its `messages_fts` mirror as well (otherwise the gateway rebuilds the mirror at its next start, when the counts differ).

**database_maintenance** runs `ANALYZE`/`PRAGMA optimize`, and when the file exceeds the vacuum threshold (100 MB) a backup (same rules as above) followed by a WAL checkpoint and `VACUUM`. If the running gateway keeps the database busy, `VACUUM` is skipped. There is no fallback to copying the raw database file.

The four existing tasks run only when invoked: to run maintenance periodically, call `conduit maintenance run` from a system timer (cron, systemd). With `maintenance.scheduler.enabled` the gateway also runs the housekeeping tasks bound to it (the Phase A tasks, and the report-first prune and retention tasks marked "CLI and scheduler" in docs/housekeeping.md) inside its window; its own sweeps and REM run whatever that switch says; both take the same lease in gateway.db, so they never run at the same time. Every run except a dry run is recorded in `housekeeping_runs`; `report` shows the last run of each task. `run` exits non-zero when one of the four existing tasks failed or was not run (lease not obtained, budget exhausted); a failing housekeeping task prints a warning and the run exits 0 unless `--strict`. `run-task` exits non-zero when its task failed. `maintenance.housekeeping.cli_tasks: false` makes `run` run only the four existing tasks.

### install

What every file in the install is: owned by Conduit, workspace content, referenced, a leftover, or unknown. Read-only (see [docs/housekeeping.md](../docs/housekeeping.md#install-inventory)).

```bash
# Classify the install directory, data directory and workspace
conduit install inventory

# Every unknown entry, or the whole inventory as JSON
conduit install inventory --class unknown
conduit install inventory --json

# Another directory, and a unit file in an unusual place
conduit install inventory --root tools=/srv/conduit-tools --unit-file /etc/systemd/system/conduit-agent.service
```

`conduit install quarantine [--apply [--yes]] [--path P]... [--json]` moves the inventory's cruft
entries (or only the named cruft/unknown entries) into `<root>/.conduit-quarantine/<stamp>/`. Dry run
without `--apply`; nothing is deleted. `conduit install restore [stamp] [--apply]` lists the runs or
moves one back. See docs/housekeeping.md "Moving leftovers aside".

### migrate

`conduit migrate check --to host|clone|container [--install-dir D] [--data-dir D] [--workspace-dir D] [--json] [--all]`
reports what moving this install needs, and changes nothing: config paths with their value in the
target, old-layout paths still named by cron jobs, HEARTBEAT.md, skills, the unit and the crontab,
files in the install directory a backup does not carry, and collisions between two running gateways
(ports, the Telegram bot, a fixed MQTT client id, scheduled jobs). A clone needs its own install,
data and workspace directories. The container layout is fixed. See deploy/MIGRATION.md.

### tools

Discover and inspect available tools.

```bash
# List all available tools
conduit tools list

# Show tool details
conduit tools describe Chain
conduit tools describe WebSearch

# Show tool JSON schema
conduit tools schema Chain

# Show usage examples
conduit tools examples WebSearch
```

### pairing

Manage pairing codes for channel authentication.

```bash
# List pending Telegram pairing codes
conduit pairing telegram list [--include-expired]

# Approve a pairing code sent to the bot
conduit pairing telegram approve <CODE>

# Pair the chat for a household member instead of the owner
conduit pairing telegram approve <CODE> --principal m_<name>

# Unpair a Telegram user
conduit pairing telegram revoke <user-id>

# Superseded pairing codes created more than 30 days ago: list, then delete
conduit pairing prune
conduit pairing prune --yes
```

`token prune` and `pairing prune` take the housekeeping lease, are recorded in the run history and the deletion audit, and are refused from the agent's tool shell (`CONDUIT_TOOL_SHELL`).

### cron

Scheduler job maintenance for `cron_jobs.json`.

```bash
# Preview rewriting UTC-written Go jobs as CRON_TZ wall-clock jobs
conduit cron migrate-tz --from UTC --to America/New_York --file workspace/cron_jobs.json --dry-run

# Apply (timestamped backup, atomic replace; re-running is a no-op)
conduit cron migrate-tz --from UTC --to America/New_York --file workspace/cron_jobs.json --apply

# Also convert system (crontab) jobs; --apply additionally needs --update-crontab
conduit cron migrate-tz --from UTC --to America/New_York --file workspace/cron_jobs.json --include-system --dry-run
```

### policy

Review tool action policy decisions (see `tool_policy` in the configuration
reference). Shadow mode records only; this is how to review it. Taps on
home device controls (`home.<domain>.<action>`) and direct MQTT buttons
(`home.mqtt.publish`) are recorded here too, with origin `tap`.

```bash
# Counts per class and decision, then every would-ask / would-deny call (last 24h)
conduit policy report

# The whole shadow week, as JSON
conduit policy report --since 168h --json
```

### config

Approve the config file after editing it by hand. The gateway only starts
with the config the owner last approved (written by an approved
`update_config`, or accepted here).

```bash
conduit --config /path/to/config.json config accept        # shows the key diff, type yes
conduit --config /path/to/config.json config accept --yes  # for your own scripts
```

It shows each changed key as `old -> new` (secrets redacted), marks
security-sensitive keys, and refuses a config that does not load (for
example an enabled `home.home_assistant` whose `${HA_TOKEN}` is not set in
this shell or the `secrets_file`). It refuses to run from inside the
agent's tools. See [Startup check](configuration.md#startup-check-fails-closed).

### tls

The optional HTTPS listener's certificate (config `tls`, see [docs/rich-client.md](../docs/rich-client.md#tls)).

```bash
conduit tls show              # mode, port and, for self_signed, the fingerprint clients pin (creates the certificate if absent)
conduit tls regenerate --yes  # new self-signed certificate; every client must trust the new fingerprint; restart afterwards
```

### member

Household members (multi-user; see [docs/rich-client.md](../docs/rich-client.md#household-members)). The registry is `<data_dir>/members/members.json`, written only by this command; changes apply without a restart.

```bash
conduit member add alice [--name "Alice"] [--kind member|guest] [--expires-in 72h] [--no-memory] [--no-sharing]
conduit member invite alice [--valid 30m] [--expires-in 30d] [--url https://conduit.example.com] [--pin] [--tailnet] [--no-qr]
                                                 # one-use link and QR code for Aegis; --expires-in is the sign-in's
conduit member invite alice --cancel             # withdraw the links not used yet
conduit member invite alice --token              # an app token instead, shown once
conduit member list
conduit member show alice                        # switches, model, limits, and what they have spent and used so far
conduit member disable alice                     # refuse their turns, revoke their tokens, unpair their chats, remove their SSH keys
conduit member enable alice                      # tokens, pairings and SSH keys must be issued again
conduit member set alice --memory on|off --sharing on|off --home on|off --cameras on|off
conduit member set alice --plugins journal,weather               # plugins whose entry lets members in; none = no plugins (docs/plugins.md, "Household members")
conduit member set alice --model anthropic/claude-haiku-4-5      # their model; default = the gateway's default model
conduit member set alice --daily-usd 1 --monthly-usd 15 --turns-per-hour 20 --web-searches 10
conduit member set alice --models haiku,sonnet                   # models they may use at all; default = any with a price
conduit member grant alice --entity light.kitchen_ceiling --area living_room [--max-tier direct|confirm] [--deny-entity ID]
conduit member ungrant alice --entity ID | --area ID | --all | --undeny-entity ID
conduit member grants alice                      # every device granted or in a granted area, and why it is or is not covered
conduit member household [--member-names on|off] [--relay-members on|off] [--relay-owner on|off] [--owner-name NAME] [--relay-per-hour N]
conduit member household publish --file notes.md | --clear
conduit member household show
conduit member household usage
conduit member audit [alice] [--since 168h]
conduit member remove alice [--purge] [--yes]    # --purge also deletes their conversations, notes, profile, memory, shared items and home
```

Every limit flag takes `default` to go back to the built-in value. `--model` is written `provider/model`; it is refused when the config has no such provider, the provider is not routable, the model has no price (add one under `ai.pricing_overrides`) or `--models` leaves it out. An entry of `--models` matches any model whose name contains it. Days and months are UTC. A change applies to the member's next turn, a waiting one included.

A guest needs `--expires-in` and never has memory. Locks, alarm panels, scenes and scripts cannot be granted. Pair a member's Telegram chat with `conduit pairing telegram approve <CODE> --principal m_alice`.

### thread

Synced rich-client threads (see [docs/rich-client.md](../docs/rich-client.md#threads)).

```bash
conduit thread list [--json]                                 # the owner's threads, memo state, earliest deletion; members only counted
conduit thread list --principal m_alice --titles             # a member's titles
conduit thread memo list [--query TEXT] [--limit 50] [--cursor C] [--json]
conduit thread memo show <memo id> [--notes]
conduit thread memo delete <memo id> --yes [--offline]
conduit thread delete <thread id> [--principal P] --yes [--offline]
conduit thread retention status                              # wall clock, trusted time, clock anomaly, deletion mode
conduit thread retention accept-clock --yes [--offline]      # after checking the system clock
```

`memo` commands take `--principal m_<name> --private` to read or delete a member's memos. `thread delete` removes one archived thread (never Main, never one active in the last 10 minutes) with its session, messages, surface and memo in one transaction and records it by id in `<data_dir>/logs/threads.jsonl`. `thread delete`, `memo delete` and `accept-clock` refuse to run while the gateway's pidfile names a live process (`--offline` overrides when you know it is not running) and from the agent's tool shell.

### eval

Run the eval corpus (replay mode by default; no model calls).

```bash
conduit eval run [--corpus internal/eval/testdata/corpus] [--out report.md] [--baseline baseline.jsonl]
conduit eval baseline save [--out internal/eval/testdata/baseline.jsonl]
conduit eval regression check --baseline baseline.jsonl [--reg-score-drop 0.1] [--reg-cost-increase 0.5]
```

### brain

```bash
# Export the Brain LTM graph to JSON
conduit brain export [--db <brain.db>] [--out <file>]
```

### restart / stop / status

Signal a running gateway (found through its PID file) instead of going through an HTTP endpoint.

The gateway writes its PID file to `--pidfile` if given, else `$RUNTIME_DIRECTORY/conduit.pid` (systemd `RuntimeDirectory=conduit`, i.e. `/run/conduit/conduit.pid`), else `{data_dir}/conduit.pid` (`CONDUIT_DATA_DIR`, then config `data_dir`, then `~/.conduit`). These commands and `backup restore` run outside the unit's environment, so without `--pidfile` they search `$RUNTIME_DIRECTORY/conduit.pid`, `/run/conduit/conduit.pid`, `{data_dir}/conduit.pid`, then the legacy `/tmp/conduit.pid`, using the first file that names a live process. An explicit `--pidfile` disables the search.

```bash
conduit restart   # graceful restart (SIGHUP)
conduit stop      # graceful shutdown (SIGTERM)
conduit status    # report whether Conduit is running
```

A graceful restart drains in-flight work for up to 30s (SIGTERM: 15s; a SIGTERM during a SIGHUP drain shortens it), waiting for running turns and scheduler jobs. Tool calls started during the drain are capped to the remaining budget and told to wrap up. Turns still running at the deadline are cancelled; after the restart, the owner is told on the turn's channel which request was cut off (or it is resumed automatically with `restart_resume: "auto"`). See [Restart Resume](configuration.md#restart-resume).

### auth

Manage OAuth authentication for AI providers.

```bash
# Start OAuth device flow
conduit auth login

# Check authentication status
conduit auth status

# Clear stored credentials
conduit auth logout
```

### loadtest

Run load tests against the AI provider.

```bash
conduit loadtest [flags]

# Run with mock backend for testing
conduit loadtest --mock --requests 100 --concurrency 10
```

### version

Show version information.

```bash
conduit version

# Output includes:
# - Version string
# - Git commit hash
# - Build date
```

## Makefile Shortcuts

Common operations via Makefile:

```bash
make build          # Build the gateway binary
make build-prod     # Build optimized production binary
make run            # Build and run the gateway
make run-telegram   # Run with Telegram adapter enabled
make test           # Run tests
make test-coverage  # Run tests with coverage report
make lint           # Run linters
make format         # Format code
make clean          # Clean build artifacts
make deps           # Download Go dependencies
make init           # Full initialization for new setup
make health         # Check if gateway is running
make help           # Show all commands
```
