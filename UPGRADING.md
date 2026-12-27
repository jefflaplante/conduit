# Upgrading

What an operator notices when an install from before the December 2026
merges (home pages and saved views, household members, containers, the
backup rework, thread sync, housekeeping phases A to C) starts this
version, and every new switch, which is off by default. Each item names
where the full description lives.

With an unchanged config this version deletes nothing it did not delete
before, except old generations of the log files that now rotate (below).

## Before you upgrade

1. Take a cold copy with the old binary: `scripts/pre-upgrade-backup.sh
   --dry-run`, then `scripts/pre-upgrade-backup.sh` ([BACKUPS.md](BACKUPS.md)).
   Database migrations only go forward; that copy is the way back.
2. Build with Go 1.27.5 or later (`go 1.27.5` in go.mod, no toolchain
   line). The container builder image is `golang:1.27-alpine`.
3. If you run the claude-code provider together with your own Claude Code
   configuration, read "Ports" below first.

## Changes you will notice

### Databases

- gateway.db gains migrations 19 to 24 (home pages, saved views, member
  home and media ownership, thread registry, thread memos, housekeeping).
  All are additive. Migration 22 builds the index
  `idx_messages_session_ts` on `messages(session_key, timestamp)` once;
  on a large database the first start takes longer and logs
  `migration 22: building index idx_messages_session_ts over N messages`.
  Gateway migration list: `.claude/CLAUDE.md`, "Database".
- Databases created from this version (a fresh install, a new member's
  brain, a rebuilt search.db, the household database) use
  `auto_vacuum=INCREMENTAL`; existing databases are not converted
  ([docs/housekeeping.md](docs/housekeeping.md#auto_vacuum)).
- Migration 34 adds `focus_timers` and `push_activity_tokens` (the shared
  focus timer, docs/rich-client.md "Focus timer"). Both start empty, there is
  no switch, and an older binary ignores them.
- Rolling back past migration 21: an older binary rewrites the home table
  on its first home change and loses members' home tiles and the owner's
  shared flags ([docs/rich-client.md](docs/rich-client.md), "Rolling back
  past migration 21"). Restore the pre-upgrade copy instead.

### Ports

| Port | Listener |
|---|---|
| 18789 | HTTP + WebSocket (`port`) |
| 18790 | HTTPS (`tls.port`, off by default) |
| 18791, loopback | MCP server for the claude-code provider (`claude_code.mcp_port`) |
| 2222 | SSH/TUI (`ssh.listen_addr`, off by default) |

- The MCP server's default port moved from 18790 (the HTTPS listener's
  default) to 18791. An install that set `mcp_port` keeps it. The gateway
  rewrites `.mcp.json` in the provider's `working_dir` at every start and
  moves a leftover `conduit` entry at the old URL; a Claude Code config you
  wrote elsewhere still says 18790: change it.
- The config is now refused at load when two enabled listeners would bind
  the same port on overlapping addresses (for example `port` 18791 with the
  claude-code provider and no `mcp_port`). The message names both settings.

See [DEPLOYMENT.md](DEPLOYMENT.md#ports).

### Backups

- `conduit backup create` now includes credentials by default (token
  signing key, OAuth tokens, MCP token, TLS, tailnet and SSH keys, `.env`,
  every credential file the config names). Unattended jobs that run it now
  produce credential-bearing archives: check where they go, or add
  `--no-secrets`. `--json` reports `contains_secrets` and `secret_paths`.
- Archives are format 2.0 (the data directory is included by default,
  `manifest.json` written last). 1.0 archives still restore; an older
  release refuses a 2.0 archive.
- `backup restore` prints its plan first (also with `--force`); credentials
  kept outside the data directory are restored only with
  `--restore-external`, `authorized_keys` and config-named SSH keys only
  with `--restore-ssh-keys`.
- `backup create` refuses an output path inside the workspace or a skills
  directory.

See [DEPLOYMENT.md](DEPLOYMENT.md#backup-and-restore).

### Nightly `conduit maintenance run`

- It creates `housekeeping_runs` and `housekeeping_lease` in gateway.db on
  first use, records every run, and takes the housekeeping lease.
- After the four existing tasks it runs the housekeeping tasks that are
  due. These open search.db, brain.db, the vector database, members'
  brains and the household database read-write for `PRAGMA optimize`, WAL
  checkpoints, a weekly quick integrity check and a weekly FTS5 merge. The
  report-first prune and retention tasks run as dry runs. Nothing more is
  deleted.
- Exit status is unchanged for the four existing tasks; a failing
  housekeeping task prints `Warning:` and the run exits 0 unless
  `--strict`. `maintenance.housekeeping.cli_tasks: false` restores the old
  task list.
- The report warns `maintenance_not_running` when no nightly run succeeded
  for 3 days (`maintenance.warnings.cli_stale_days`). Install
  `deploy/conduit-maintenance.timer` (or the compose, Quadlet or Kubernetes
  equivalent) if you have not.
- The Kubernetes maintenance CronJob's `activeDeadlineSeconds` is 7200, to
  leave room for scheduled backups.

See [docs/housekeeping.md](docs/housekeeping.md) and
[DEPLOYMENT.md](DEPLOYMENT.md#housekeeping).

### In the gateway

- The daily surface and image sweeps and the REM cron job run through the
  housekeeping runner: recorded in the run history, deletions written to
  the deletion audit, under the lease, even with the scheduler off.
- `media_sweep` no longer deletes images that chat messages refer to, and
  keeps images in saved views and thread memos. If any keep-set source
  cannot be read, it deletes nothing. The image store can therefore grow;
  the report warns `media_large` above 5 GiB (`maintenance.warnings.media_gb`).
- The REM cron job makes no model call: the gateway runs the same
  deterministic REM phases directly. A job with a `target` gets the run
  summary (counts) instead of the model's text. A hand-edited `command` on
  the REM job is ignored (logged once).
- New owner endpoint `GET /api/housekeeping` (report; `?summary=1`).
- A deliberately stopped turn (`/stop`, an interrupt from another device,
  archiving its thread, stop-on-disconnect, a forced drain) now closes its
  pending approval prompts (reason `turn_stopped`): a later "yes" does not
  run the action. A timeout or a lost client does not.

### Log files

These rotate by size; ship the `.1`, `.2`... generations too if you collect
them:

| File | Rotates at | Generations |
|---|---|---|
| `<workspace>/memory/cron-log.jsonl` | 5 MiB | 3 |
| SSH tool audit log | 10 MiB | 5 |
| `<data_dir>/logs/policy-decisions.jsonl` | as before | 5 rotated + live (was 1 + live) |
| `<data_dir>/logs/housekeeping.jsonl` (deletion audit, new) | 10 MiB | 10 |

Thread deletions are audited in `<data_dir>/logs/threads.jsonl`.

### Containers

New images (`latest`, `full`, `sre`, `iot`, `toolbox`), `deploy/compose.yaml`,
Quadlet units in `deploy/podman/` and a kustomize base in
`deploy/kubernetes/`. The image sets `CONDUIT_CONFIG=/etc/conduit/config.json`,
which is now the `--config` default when set. Moving a systemd install into
a container: [deploy/MIGRATION.md](deploy/MIGRATION.md).

## New switches, all off by default

| Switch | What turning it on does | Read |
|---|---|---|
| `maintenance.scheduler.enabled` | The gateway runs the due housekeeping tasks bound to it inside `maintenance.scheduler.window`, never while a turn is processing | [docs/housekeeping.md](docs/housekeeping.md#triggers) |
| `maintenance.backups.dir` | Nightly verified backup archives (`backup_create`); `backup_rotate` reports what it would delete | [docs/housekeeping.md](docs/housekeeping.md#scheduled-backups) |
| `maintenance.scheduler.tasks.<task>.policy: "on"` | Lets a report-first task delete: `backup_rotate`, `tokens_prune`, `pairings_prune`, `uploads_sweep`, `brain_expired_purge`, `brain_archive_retention`, `alert_history_retention`, `dlq_retention` | [docs/housekeeping.md](docs/housekeeping.md#destructive-tasks-and-run-task) |
| `maintenance.retention.sessions` plus `session_retention_human` policy `on` | Deletes the owner's human sessions under the configured prefixes past their age | [docs/housekeeping.md](docs/housekeeping.md#retention-phase-c) |
| `threads.deletion` (`off`, `verbatim`, `on`) | Lets thread retention delete archived threads that have a memo; nothing is deleted for 14 days after enabling | [reference/configuration.md](reference/configuration.md#threads) |
| `conduit member add` | Household members with their own tokens, sessions and limits; nothing changes until the first member exists. Existing Telegram pairings stay the owner's | [docs/rich-client.md](docs/rich-client.md#household-members) |
| `conduit member set <name> --home on` | A member's own home screen and granted devices | [docs/rich-client.md](docs/rich-client.md#member-home-screen-and-devices) |
| `home.enabled` | Home devices for rich clients and the `Home` tool | [reference/home.md](reference/home.md) |
| `plugins.entries` | Standalone programs whose tools the agent can call (`<plugin>_<tool>`); `conduit plugins list` checks them | [docs/plugins.md](docs/plugins.md) |
| `plugins.entries[].tiles` | Home tiles `plugin.<plugin>.<view>` drawn from a plugin's views, with swipes that call its tools (allowed by the tool policy as taps) | [docs/plugins.md](docs/plugins.md#home-tiles) |
| `tls.enabled` | HTTPS listener on 18790; the plain listener becomes loopback-only unless `tls.keep_plain` | [docs/rich-client.md](docs/rich-client.md#tls) |

Thread sync itself needs no switch: it is inert until a client declares
`threads.v1`, and live mirroring until one declares `threads.live.v1`.

`conduit token prune --yes` and `conduit pairing prune --yes` delete what
`tokens_prune` and `pairings_prune` report, whatever their policy.

## What the agent can no longer change

`update_config` now refuses, besides `tool_policy`: `threads.deletion`,
`threads.summary_review_days`, a shorter `threads.archive_retention_days`;
`maintenance.backups.dir` and `maintenance.backups.no_secrets`; every
`maintenance.retention.*` key and the policy of a retention task;
`home.enabled`, `home.control.*` and `home.home_assistant.*`; every
`plugins` key. Edit the
file and run `conduit config accept`.
