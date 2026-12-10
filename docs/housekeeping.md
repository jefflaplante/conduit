# Housekeeping

Conduit keeps conversations, memories, indexes, logs, images and backups in
several SQLite databases and file trees. Housekeeping is the one system that
looks after them: a registry of tasks, a run history and a lease in
gateway.db, two triggers that run the same task code, and a report.

This page describes Phase A: the new tasks measure, optimize or check.
Nothing in Phase A deletes anything that was not deleted before.

## Tasks

| Task | What it does | Deletes | Every | Runs from |
|---|---|---|---|---|
| `session_cleanup` | deletes automated sessions (`cron_`, `heartbeat_`, `subagent_`, `test_`) past `maintenance.retention_days`, after a `VACUUM INTO` backup | yes (as before) | each `run` | CLI only |
| `thread_retention` | reports archived threads past their retention | no | each `run` | CLI only (the gateway also plans daily) |
| `fts_rebuild` | repairs `messages_fts` drift in gateway.db | index rows only | each `run` | CLI only |
| `database_maintenance` | VACUUM above `vacuum_threshold` (backup first), ANALYZE | no | each `run` | CLI only |
| `inventory` | measures every database and file family; the report's growth figures compare with it | no | 24 h | CLI and scheduler |
| `db_optimize` | `PRAGMA optimize`; WAL checkpoint (see below) | no | 24 h | CLI and scheduler |
| `fts_optimize` | merges every FTS5 index into one segment in small steps (`'merge'` with a page budget, one short write each) | no | 7 days | CLI and scheduler |
| `db_integrity` | `PRAGMA quick_check` per database, 5 minutes each (`run-task db_integrity --full`: `integrity_check`) | no | 7 days | CLI and scheduler |

The first four are the existing `conduit maintenance` tasks ("legacy" in
the registry; only these four names may be). They run on every `run`, as
before, and never in the gateway.

The databases are gateway.db, search.db, brain.db, the vector database,
every member's `members/<id>/brain.db` and the household
`members/shared/shared.db`. A database whose file does not exist is
skipped; housekeeping never creates one and never changes a journal mode
(it opens them with `mode=rw`, a busy timeout and `secure_delete` on, paths
URI-escaped). `secure_delete` matters for shared.db: pages an FTS5 merge
frees are zeroed, so deleted household text does not linger in free pages.

**Checkpoints.** `db_optimize` runs a PASSIVE checkpoint, which never waits
for readers and never blocks a writer. Only when that checkpoint reports
more than 64 MiB of WAL content (frames × page size, not the WAL file's
high-water size) does it try a TRUNCATE checkpoint, on its own connection
with `busy_timeout` 0, so it never holds the writer lock waiting for a
reader. If a reader blocks it, the task warns "WAL large, checkpoint
blocked by a reader" and leaves the WAL as PASSIVE did.

**Integrity.** A database whose check finds damage fails `db_integrity`
(critical in the report), and so does one SQLite refuses as damaged before
the check can run ("database disk image is malformed", "file is not a
database"). A check that does not finish in 5 minutes is a warning
("incomplete (timed out)"); an open or permission error is a plain failure
(warning), not damage.

**VACUUM** is not a scheduled task: it rewrites the whole file, needs free
disk equal to its size and holds the write lock for the duration. Free
pages are reported as reclaimable; `database_maintenance` (nightly external
run, as before) vacuums gateway.db above its threshold.

## When a task is due

A task with an interval is due when `now ≥ last success + every −
tolerance`, with tolerance = min(every/8, 2 h). A nightly timer starts at a
slightly different minute each night (`RandomizedDelaySec`, how long the
tasks before it took); the tolerance keeps a daily task from skipping a
night and a weekly one from slipping a day. After a failure the task is
retried after 1 h, doubling, at most its interval. Dry runs and runs cut
short do not count as done.

## Triggers

**External** (as before): `conduit maintenance run` from
`deploy/conduit-maintenance.timer`, the compose `maintenance` profile, the
Quadlet unit or the Kubernetes CronJob. It runs the four existing tasks
every time, then the housekeeping tasks that are due.
`conduit maintenance run-task <name>` runs one task whether due or not.
Run the CLI as the gateway's user (the files it opens, and any backup it
writes, keep that user's ownership and modes).

**In-process** (off by default): with `maintenance.scheduler.enabled` the
gateway wakes every 5 minutes (with jitter) and, inside the window, runs
the housekeeping tasks that are due. It never runs the four existing
tasks, so it never deletes anything. Before each task it checks that the
gateway is not draining, that no turn is processing and that no CLI run
is waiting for the lease; otherwise it stops and the remaining tasks run at
a later tick. Gateway shutdown cancels a run and waits up to 5 seconds for
it to release the lease.

## The lease: what happens when both triggers exist

Every run that changes anything (not a dry run) takes the lease row
`housekeeping` in gateway.db (`housekeeping_lease`): 10-minute TTL,
renewed every 3 minutes on its own connection with a one-second busy
timeout. A renewal that fails for a transient reason (busy, locked, a
timeout) is retried with backoff until 30 seconds before expiry; only a
lease taken by another holder, or running out of time, stops the run. A
lost lease interrupts a housekeeping task but never one of the four
existing tasks mid-way (a VACUUM or a session cleanup batch finishes); the
run stops before its next task. Holder ids are
`cli|gateway:<host>:<pid>:<random>`. If the lease's own connection cannot be
opened, the lease falls back to the shared pool and a warning says so.

A long VACUUM (`database_maintenance` on a large gateway.db) holds the write
lock; the lease's renewals fail meanwhile and are retried. If they cannot
succeed before the lease expires, the CLI loses the lease: the VACUUM still
finishes, and the night's remaining housekeeping tasks are skipped with a
"Not run (lease lost): …" line. They run on a later night or tick. (The
four existing tasks all run before any housekeeping task, so none of them
is skipped this way.)

When the nightly CLI run finds the lease held by the gateway's scheduler:

1. it records itself as waiting (`housekeeping.waiter` row, reaching at most
   15 minutes ahead and refreshed on every poll, so a killed CLI run makes
   the scheduler yield for 15 minutes at most);
2. the scheduler sees the waiter before its next task, stops, and releases
   the lease (at most one housekeeping task later: `task_timeout`,
   default 10 minutes);
3. the CLI takes the lease and runs everything as usual.

The CLI waits up to `--lease-wait` (default: the larger of 15 minutes and
`task_timeout` + 5 minutes). If it still cannot get the lease (another CLI
run, or a crashed holder whose lease has not expired), it exits non-zero
naming the holder, and none of its tasks has run. The scheduler never
starts a run while a CLI waiter is recorded, and skips its tick while the
lease is held. Whichever runs a housekeeping task first records it; the
other finds it not due.

A dry run (`--dry-run`) takes no lease and records nothing.

## Exit status of `conduit maintenance run`

| Situation | Exit |
|---|---|
| all tasks succeeded | 0 |
| one of the four existing tasks failed, or did not run (lease not obtained, run budget exhausted) | non-zero, as before |
| a housekeeping task failed or did not run | 0, with a `Warning:` line; recorded in the history and the report |
| the same with `--strict` | non-zero |
| `run-task <name>` and the named task failed | non-zero |

Tasks not reached are listed ("Not run (reason): …"). `--json` follows the
same rule.

## Destructive tasks and `run-task`

Phase A adds no destructive task, but the rules are in place for Phase B:
a destructive task other than the four existing ones starts as `report`
(dry run). Run by name it is a dry run unless `--apply`; `--apply` is
refused when its policy is not `on` (the message names
`maintenance.scheduler.tasks.<name>.policy`) and whenever
`CONDUIT_TOOL_SHELL` is set (the agent's Bash tool). From the tool shell a
due run never lets a destructive task delete.

The `CONDUIT_TOOL_SHELL` refusal is best-effort: a command run some other
way (a shell that drops the variable, a cron job the agent created) does not
carry it. The real gate for a destructive task is its policy: it deletes
only when `maintenance.scheduler.tasks.<name>.policy` is `on` in the config
the owner approved (`conduit config accept`; update_config flags the whole
`maintenance` section as data retention).

**Policy `report`** makes any task, destructive or not, run as a dry run
(due or named): `db_optimize` and `fts_optimize` then write nothing and say
what they would do. A recorded report run counts as done for the
schedule. **Policy `off`** keeps a task out of due runs; naming it in
`run-task` still runs it.

## Run history

`housekeeping_runs` in gateway.db (gateway DB migration 24; the CLI creates
the tables itself on a database opened without migrating): task, trigger
(`cli` or `scheduler`), holder, start and finish, outcome, summary, counts,
warnings and details (counts, names and ids, never content). The newest
100 rows per task are kept. No member id is recorded: every task folds
members' databases into one `member_brains` entry (counts and an aggregate
outcome), and names a member's own warning or error `member_brains#<n>`
(its position among members) with the member's path and id removed from
the text. The report and `/api/housekeeping` show the same folded entry.
Log lines on stderr may name the member.

## Report

`conduit maintenance report [--json] [--summary]` and
`GET /api/housekeeping` (owner tokens; `?summary=1` for the tile block;
served from a 5-minute cache, `?refresh=1` forces a new one at most once a
minute) return:

- `inventory`: per database (members' folded into `member_brains`) the file and WAL size, page size and count,
  free pages and reclaimable bytes, and row counts of ordinary tables (FTS5
  virtual and shadow tables left out); per file family (logs, media,
  surface, members' files without their databases, uploads, daily memory,
  cron failure log, recall events, maintenance backups) file count, bytes,
  oldest and newest;
- `growth` since the last recorded inventory;
- `tasks`: all eight, with spec (touches, deletes, interval, policy), last
  run, last success, failure streak, next due;
- `plans` (CLI only): what session cleanup, backup rotation and the
  messages_fts repair would do now;
- `disk`, `backups` (maintenance `VACUUM INTO` backups), `scheduler`
  (on/off, window, lease holder);
- `warnings` and `summary` (`state` ok/warn/crit, `headline`,
  `total_bytes`, `reclaimable_bytes`, `last_run`, `warnings`).

The report reads only; members' databases appear as one folded
`member_brains` entry (summed sizes and page counts), never by id and never
with content.

Warnings (defaults; `maintenance.warnings`): WAL ≥ 64 MiB warn, ≥ 512 MiB
crit; free pages ≥ 25 % of a database over 16 MiB; newest maintenance backup
older than 7 days; data disk under 15 % free warn, under 5 % crit; a task's
last run failed (crit only when `db_integrity` found damage); a task's
warning (blocked checkpoint, incomplete integrity check); scheduler on and
no successful housekeeping run for 3 days; **no successful
`conduit maintenance run` for 3 days, or none ever** (`cli_stale_days`, -1
turns it off: the existing tasks only run from the CLI, so the tile shows
"nightly maintenance is not running" whether the scheduler is on or not);
a database that could not be measured.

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
                "disk_free_pct": 15, "disk_free_crit_pct": 5, "stale_run_days": 3, "cli_stale_days": 3 },
  "housekeeping": { "cli_tasks": true }
}
```

- `window` is in the config's timezone. Empty: the agent heartbeat's quiet
  hours when they are enabled, else 02:00-05:00. On a spring-forward day a
  window whose start does not exist opens at the end of the gap and lasts
  its usual length.
- `tasks` names only housekeeping tasks (`inventory`, `db_optimize`,
  `fts_optimize`, `db_integrity`); `every` is at least 1 h; `enabled`
  false turns a task off; `policy` is `on`, `report` or `off`. The
  overrides apply to `conduit maintenance run` too.
- `task_timeout` bounds one housekeeping task, in the scheduler and in the
  CLI. `run_budget` bounds a scheduled run. The CLI's run keeps the
  30-minute bound its existing tasks always had; each existing task also
  has 30 minutes.
- `housekeeping.cli_tasks: false` makes `conduit maintenance run` run only
  the four existing tasks again (it still takes the lease and records its
  runs).
- The whole `maintenance` section is classified "data retention" by
  update_config's KeyRisk.

## What comes next

Phase B (rotation and sweeps: scheduled `backup create` with verification
and rotation, log rotation for the unbounded files, media/uploads sweeps in
the registry with audited deletion, REM visibility, token/pairing prune
commands, `config-report`) and Phase C (retention of user-visible data, as
the owner decided) are described in the housekeeping design.
