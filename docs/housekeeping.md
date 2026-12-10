# Housekeeping

Conduit keeps conversations, memories, indexes, logs, images and backups in
several SQLite databases and file trees. Housekeeping is the one system that
looks after them: a registry of tasks, a run history and a lease in
gateway.db, two triggers that run the same task code, and a report.

This page describes Phase A: everything here measures, optimizes or checks.
Nothing in Phase A deletes anything that was not deleted before.

## Tasks

| Task | What it does | Deletes | Every | Runs from |
|---|---|---|---|---|
| `session_cleanup` | deletes automated sessions (`cron_`, `heartbeat_`, `subagent_`, `test_`) past `maintenance.retention_days`, after a `VACUUM INTO` backup | yes (as before) | each `run` | CLI only |
| `thread_retention` | reports archived threads past their retention | no | each `run` | CLI only (the gateway also plans daily) |
| `fts_rebuild` | repairs `messages_fts` drift in gateway.db | index rows only | each `run` | CLI only |
| `database_maintenance` | VACUUM above `vacuum_threshold` (backup first), ANALYZE | no | each `run` | CLI only |
| `inventory` | measures every database and file family; the report's growth figures compare with it | no | 24 h | CLI and scheduler |
| `db_optimize` | `PRAGMA optimize`; WAL checkpoint (PASSIVE, TRUNCATE when the WAL is over 64 MiB) | no | 24 h | CLI and scheduler |
| `fts_optimize` | merges every FTS5 index into one segment in small steps (`'merge'` with a page budget, one short write each) | no | 7 days | CLI and scheduler |
| `db_integrity` | `PRAGMA quick_check` (`run-task db_integrity --full`: `integrity_check`) | no | 7 days | CLI and scheduler |

The databases are gateway.db, search.db, brain.db, the vector database,
every member's `members/<id>/brain.db` and the household
`members/shared/shared.db`. A database whose file does not exist is
skipped; housekeeping never creates one and never changes a journal mode
(it opens them with `mode=rw` and a busy timeout only).

VACUUM is not a scheduled task: it rewrites the whole file, needs free disk
equal to its size and holds the write lock for the duration. Free pages are
reported as reclaimable; `database_maintenance` (nightly external run, as
before) vacuums gateway.db above its threshold.

## Triggers

**External** (as before): `conduit maintenance run` from
`deploy/conduit-maintenance.timer`, the compose `maintenance` profile, the
Quadlet unit or the Kubernetes CronJob. It runs the four existing tasks
every time and the housekeeping tasks when they are due.
`conduit maintenance run-task <name>` runs one task whether due or not.

**In-process** (new, off by default): with `maintenance.scheduler.enabled`
the gateway wakes every 5 minutes (with jitter) and, inside the window,
runs the housekeeping tasks that are due. It never runs the existing CLI
tasks, so it never deletes anything. Before each task it checks that the
gateway is not draining and that no turn is processing; otherwise it stops
and the remaining tasks run at the next tick. A failed task is retried
after 1 h, doubling, at most its interval.

**Who runs when both exist.** Every run, from either trigger, takes the
lease row `housekeeping` in gateway.db (`housekeeping_lease`, 10-minute TTL
renewed every 3 minutes). The scheduler skips a tick while the lease is
held; the CLI waits up to `--lease-wait` (default 15 minutes) and then fails
with the holder's name, so a systemd unit shows a failed run instead of
overlapping. A crashed holder frees the lease within 10 minutes. Keeping the
external timer and enabling the scheduler is fine: whichever runs a task
first records it, and the other finds it not due.

A dry run (`--dry-run`) takes no lease and records nothing.

## Run history

`housekeeping_runs` in gateway.db: task, trigger (`cli` or `scheduler`),
holder (`cli:<host>:<pid>` or `gateway:<host>:<pid>`), start and finish,
outcome, summary, counts and task details (counts, names and ids, never
content). The newest 100 rows per task are kept. The tables are created by
the first recording run (CLI run, or the gateway with the scheduler on), not
by a gateway.db migration; an older binary ignores them.

## Report

`conduit maintenance report [--json] [--summary]` and
`GET /api/housekeeping` (owner tokens; `?summary=1` for the tile block,
`?refresh=1` to skip the one-minute cache) return:

- `inventory`: per database the file and WAL size, page size and count,
  free pages and reclaimable bytes, and row counts of ordinary tables (FTS5
  virtual and shadow tables left out); per file family (logs, media,
  surface, members' files without their databases, uploads, daily memory,
  cron failure log, recall events, maintenance backups) file count, bytes,
  oldest and newest;
- `growth` since the last recorded inventory;
- `tasks`: spec (touches, deletes, interval, policy), last run, last
  success, failure streak, next due;
- `plans` (CLI only): what session cleanup, backup rotation and the
  messages_fts repair would do now;
- `disk`: free space of the data directory's filesystem;
- `backups`: the maintenance `VACUUM INTO` backups;
- `scheduler`: on/off, window, current lease holder;
- `warnings` and `summary` (`state` ok/warn/crit, `headline`,
  `total_bytes`, `reclaimable_bytes`, `last_run`, `warnings`).

The report reads only; members' stores appear by member id with sizes and
row counts, never content.

Warnings (defaults; `maintenance.warnings`): WAL ≥ 64 MiB warn, ≥ 512 MiB
crit; free pages ≥ 25 % of a database over 16 MiB; newest maintenance backup
older than 7 days; data disk under 15 % free warn, under 5 % crit; a task's
last run failed (crit for `db_integrity`); scheduler on and no successful
run for 3 days; a database that could not be measured.

## Configuration

```json
"maintenance": {
  "scheduler": {
    "enabled": true,
    "window": "02:00-05:00",
    "task_timeout": "10m",
    "run_budget": "30m",
    "tasks": { "fts_optimize": { "every": "336h" }, "db_integrity": { "enabled": false } }
  },
  "warnings": { "wal_mb": 64, "wal_crit_mb": 512, "free_pct": 25, "backup_age_days": 7,
                "disk_free_pct": 15, "disk_free_crit_pct": 5, "stale_run_days": 3 }
}
```

- `window` is in the config's timezone. Empty: the agent heartbeat's quiet
  hours when they are enabled, else 02:00-05:00.
- `tasks` names only housekeeping tasks (`inventory`, `db_optimize`,
  `fts_optimize`, `db_integrity`); `every` is at least 1 h; the overrides
  apply to `conduit maintenance run` too.
- `task_timeout` and `run_budget` bound the scheduler. The CLI keeps the
  30-minute bound its tasks always had.
- The whole `maintenance` section is classified "data retention" by
  update_config's KeyRisk.

## What comes next

Phase B (rotation and sweeps: scheduled `backup create` with verification
and rotation, log rotation for the unbounded files, media/uploads sweeps in
the registry with audited deletion, REM visibility, token/pairing prune
commands, `config-report`) and Phase C (retention of user-visible data,
each an owner decision) are described in the housekeeping design.
