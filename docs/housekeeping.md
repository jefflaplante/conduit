# Housekeeping

Conduit keeps conversations, memories, indexes, logs, images and backups in
several SQLite databases and file trees. Housekeeping is the one system that
looks after them: a registry of tasks, a run history and a lease in
gateway.db, two triggers that run the same task code, and a report.

Phase A added tasks that measure, optimize or check. Phase B1 adds
scheduled backup archives (off until `maintenance.backups.dir` is set), log
rotation for the files that grew without bound, a deletion audit and
host-bound tasks. Phase B2 moves the gateway's own sweeps and the REM cycle
into the registry and adds report-first prune tasks, the `token prune` /
`pairing prune` commands and `config-report`. Phase C adds the retention
tasks (see "Retention (Phase C)"), all report-first, and
`auto_vacuum=INCREMENTAL` for newly created databases. On an install that changes no
config nothing new is deleted: the only new deletions are the rotated log
generations described under "Log rotation"; surfaces, images and REM delete
what they deleted before (images now less: see `media_sweep`).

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
| `backup_create` | writes a backup archive and verifies it (see "Scheduled backups"); policy `off` until `maintenance.backups.dir` is set | no | `backups.every` (24 h) | CLI only |
| `backup_rotate` | deletes old verified archives (see "Scheduled backups"); policy `report` once a dir is set, else `off` | archives (with policy `on`) | `backups.every` | CLI only |
| `brain_expired_purge` | deletes expired entries (TTL passed) from members' `brain.db`, raw SQL; policy `report` | rows (with policy `on`) | 24 h | CLI and scheduler |
| `tokens_prune` | deletes tokens revoked (last used, else created) or expired more than 90 days ago; policy `report` | rows (with policy `on` or `conduit token prune --yes`) | 7 days | CLI only |
| `pairings_prune` | deletes superseded Telegram pairing codes created more than 30 days ago; policy `report` | rows (with policy `on` or `conduit pairing prune --yes`) | 7 days | CLI only |
| `surface_sessions_prune` | deletes saved session surfaces unchanged for 30 days (as before, now recorded) | yes (as before) | 24 h | gateway only |
| `media_sweep` | deletes stored images older than 7 days that no surface, home tile, member home or chat message refers to (as before, plus chat messages) | yes (as before, fewer) | 24 h | gateway only |
| `uploads_sweep` | deletes `<workspace>/uploads` copies older than 90 days whose image is gone and that no message names; policy `report` | files (with policy `on`) | 7 days | gateway only |
| `camera_detections_retention` | deletes camera detections and their stills older than `cameras.detection_days` (30), and the oldest stills over `cameras.stills_mb` (1024); on by default, since those limits are what the store promises | rows and files | 24 h | gateway only |
| `list_actions_retention` | deletes finished list row actions (`surface_item_actions`: done, failed or cancelled; ids only) older than 7 days; policy `report` | rows (with policy `on`) | 24 h | gateway only |
| `rem_cycle` | the owner brain's REM cycle, run when the REM cron job fires (never by a due run) | as before | cron | gateway only |
| `brain_archive_retention` | deletes `brain_archive` rows older than `maintenance.retention.brain_archive_days` (180) from the owner's and members' `brain.db`; policy `report` | rows (with policy `on`) | 7 days | CLI and scheduler |
| `alert_history_retention` | deletes `alert_history` rows older than `alert_history_days` (365); policy `report` | rows (with policy `on`) | 7 days | CLI only |
| `dlq_retention` | deletes `ingest_dlq` rows (dropped messages) older than `dlq_days` (30); policy `report` | rows (with policy `on`) | 7 days | CLI only |
| `session_retention_human` | deletes human sessions under the prefixes in `maintenance.retention.sessions` past their age; policy `off`, nothing without prefixes | sessions (with policy `on` and prefixes) | 7 days | CLI and scheduler |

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

**Incremental vacuum.** `db_optimize` also runs `PRAGMA
incremental_vacuum(N)` on a database whose `auto_vacuum` is INCREMENTAL,
returning at most 2048 free pages (8 MiB at 4 KiB pages) to the file
system per run: one short write. If it fails, that is a warning on the
database; `PRAGMA optimize` and the checkpoint still run. Databases in NONE mode (every database
created before Phase C) are left alone; see "auto_vacuum".

**VACUUM** is not a scheduled task: it rewrites the whole file, needs free
disk equal to its size and holds the write lock for the duration. Free
pages are reported as reclaimable; `database_maintenance` (nightly external
run, as before) vacuums gateway.db above its threshold.

A task bound to one process ("CLI only") is skipped by the other's due
runs, and naming it there is refused ("runs only in the CLI"). The
gateway's report still lists it with its history.

## The gateway's sweeps and REM

Three grandfathered tasks, `surface_sessions_prune`, `media_sweep` and
`rem_cycle`, now **always run through the gateway's housekeeping runner
(lease and run history), even with `maintenance.scheduler.enabled`
false**; that switch only governs the Phase A due tasks (inventory,
db_optimize, fts_optimize, db_integrity). `uploads_sweep` runs the same way
(policy `report`).

`surface_sessions_prune` and `media_sweep` were an untracked daily timer
in the gateway. They now run at start and whenever due (hourly check),
with their old default policy `on`: recorded in the run history, deletions
in the deletion audit (surfaces by a keyed reference to the session key,
images by id), under the lease (a CLI run holding it delays them to the
next hour), stopping between tasks while a CLI run waits for the lease.
Shutdown cancels them and waits up to 5 seconds. Set a policy to `report`
to stop either from deleting.

The media keep set is built once per sweep run and holds every image
something refers to: saved session surfaces, home tiles, members' homes,
saved views (canvas, tile and page), chat messages (the `media_ids` a rich
client sent; thread history shows them) and thread memos. Queued client
calls are not a source: their arguments are the client tool's own data,
not scene nodes. **If any source cannot be read, `media_sweep` and
`uploads_sweep` fail and delete nothing.** Because chat images now live as
long as their messages, the image store can grow without bound: the report
warns `media_large` over `maintenance.warnings.media_gb` (default 5, -1
off). Building the keep set reads every message's metadata, and
`uploads_sweep` also scans message text, so `uploads_sweep` runs weekly.

`uploads_sweep` matches an upload copy by the 12-hex short id in its name
(`uploads/<day>/<id><ext>`): it is deleted (with policy `on`) only when
older than 90 days, no stored image has that id, no keep-set image has it
and no message names it. Symlinks and other non-regular files are never
counted or removed; every removal is checked to resolve inside the uploads
directory; an unreadable media store or uploads directory fails the task.

The REM cron job (`brain.rem_enabled`, `brain.rem_schedule`) is still the
trigger. **What changed: no model turn.** The gateway runs the `rem_cycle`
task, which calls the same deterministic REM code the Brain tool's
`rem_cycle` action called, **with the same explicit phase list** (triage,
reflect, consolidation, pruning, integration, grooming), so integration
still runs every night as before and the nightly result is the same. A job
with a `target` still gets a message there: the run summary (counts)
instead of the model's text. A hand-edited `command` on the REM job is
ignored (logged once): the cycle always runs. It has its own 30-minute
timeout. If the runner is busy (a sweep in this process, or a CLI run
holding the lease) it waits up to 30 minutes; a run that still cannot
start is recorded "not run (busy)" and is not a cron job failure. There is
no model call, so no cost (the design's $0.25 cap is moot). REM deletions
are recorded as counts only (expired, archived, evicted...), never keys,
by design. Policy `report` makes it a dry run, `off` skips it. Without the
housekeeping runner the job runs as before.

After the owner's brain the same task goes on to the brain of every member
with memory on, one after the other, whoever waited longest first. It
prunes first and never fills a brain past 90% of the member's fact limit,
reads no other file, waits while anybody's turn runs, and stops when the
night window closes; who is left comes first the next night. One brain that
fails does not stop the others. The run records counts (`member_brains`,
`member_brains_failed`, `member_brains_left`, ...), never who.

`members_search_index` in the report is the size of the members' search
indexes (`members/<id>/search-index.db`). They are derived data: not in
backups, safe to delete, built again within some minutes.

For entries with a TTL, `brain_expired_purge` deletes only
entries whose TTL passed, from each `members/<id>/brain.db`, in one
`DELETE ... RETURNING` statement, together with the relationships whose
endpoint was purged, in one transaction, with raw SQL on a `mode=rw`
connection. It never opens a brain through `brain.New`, because that runs
the brain migrations and migration 9 depends on the configured recency
weight: housekeeping must not be the opener that migrates a member's
brain. A brain without `expires_at` is skipped. The history folds members
(counts only); the audit lists row ids. Known limit: search.db rows of a
purged entry (if any were indexed) are not purged here; the owner's REM
prune has the same limit.

## Prune commands and config-report

`conduit token prune` and `conduit pairing prune` print what
`tokens_prune` / `pairings_prune` would delete; `--yes` deletes, whatever
the task's policy (an owner command), under the lease, recorded, audited
(token ids; pairing codes as an HMAC keyed by a key derived from the
gateway's token secret, never the code or the Telegram user id). Both are
refused under `CONDUIT_TOOL_SHELL` (best effort, like `--apply`).
`pairings_prune` covers superseded codes only (expired pending codes are
not pruned).

`conduit maintenance config-report [--json]` lists, never fixes: config
keys the config does not know (typos, removed keys; map keys such as task
names appear as `*`), copies of the config file older than 30 days
(`config.json.*`, the `.bak` included), cron jobs disabled for 30 days,
one-shot jobs that already ran, jobs failing for 10 runs or 7 days,
enabled jobs idle for 30 days whose schedule should have fired since (a
yearly job is not flagged), what the two prune tasks would delete, and how
many removed members still have a directory (a count, no ids). Tile
refresh jobs without a tile and stale client declarations are not checked
yet.

## Install inventory

`conduit install inventory [--json]` answers a different question from the
report: not how large Conduit's own state is, but what every file in the
install is. It walks the install directory (where the config file is), the
data directory and the workspace and puts each file in one class:

| Class | Meaning |
|---|---|
| `owned` | Conduit creates and manages it: databases and their sidecars, credentials, logs, media, the config and its approval snapshot, the installed binary |
| `workspace` | content the prompt loads: core files, `memory/`, skills |
| `referenced` | named by the config, a cron job, `HEARTBEAT.md`, a skill, the systemd unit or the crontab, or by a script one of those runs (followed through small text files) |
| `cruft` | matches a leftover pattern: config copies, `<db>.backup.*` beyond `keep_backups`, a database with a live database's name elsewhere (with its sidecars), a sidecar without its database, `conduit-pre-upgrade-*` and `*.failed-upgrade` directories, conduit binaries other than the installed one, backup archives outside a configured backup directory, unfinished or failed archives, zero-byte `*.db` files, dated or backup copies beside their original (`x.json.bak-20260101` next to `x.json`, also inside `memory/`), `nohup.out`, editor leftovers, empty directories (not `*.lock` ones or those inside a directory a live source names) |
| `unknown` | none of the above, with the evidence there is: size, newest modification and access time, kind (script, sqlite, executable, git checkout), and which core files or memory notes mention it |

It changes nothing: no file is written, moved or deleted, no database is
opened, no file content is printed, and files are read without updating
their access time where the system allows it. `cruft` is a candidate list
and `unknown` is not "unused": a script only the agent remembers has no
reference this command can see. Only a file named by its own path is
`referenced`; a file whose directory is named (a scripts directory a cron
job changes into) stays `unknown` with that as its reason, and a leftover
in such a directory is still a leftover. Access times are only as good as the mount
(`relatime`, `noatime`). Paths with spaces, saved chains, Brain entries
and stored messages are not searched for references.

Run it as the service user, from the service's working directory when
`database.path` is relative, and pass `--unit-file` when the unit is not
in a usual place. `--all` or `--class unknown` lists every entry;
`--root name=path` adds a directory (a tools or scripts directory outside
the three roots). Credential-looking files readable by group or other are
listed as warnings.

### Moving leftovers aside

`conduit install quarantine` takes a fresh inventory and moves its `cruft` entries into
`<root>/.conduit-quarantine/<UTC stamp>/`, each at its path below the root, with a `manifest.json`
per root. Without `--apply` it prints the plan and moves nothing. With `--apply` it asks for a typed
`yes` (or takes `--yes`).

- Nothing is deleted or overwritten. A move is a rename inside the same root, so it never copies,
  never crosses a file system, and frees no space: delete the quarantine directory yourself once
  nothing was missed.
- `--path P` (repeatable) moves only the named entries. A path must be an entry as
  `conduit install inventory --all` lists it, of class `cruft` or `unknown`. `owned`, `referenced`
  and `workspace` entries, group entries (`<dir>/*`) and an earlier quarantine are never moved.
- `conduit install restore` lists the runs; `conduit install restore <stamp>` prints what would go
  back and `--apply` moves it. A file whose old place is taken stays in the quarantine. A manifest
  whose entries do not match its own root and run directory is refused.
- `--apply` (both commands) is refused from the agent's shell and by the Bash tool.
- The next inventory lists a quarantine directory as one `cruft` entry. The workspace indexer does
  not index or watch `.conduit-quarantine`; add it to the workspace's `.gitignore` when the
  workspace is a git repository.

## Scheduled backups

```json
"maintenance": {
  "backups": { "dir": "/var/backups/conduit", "every": "24h",
               "keep_daily": 7, "keep_weekly": 4, "keep_monthly": 6,
               "max_total_gb": 0, "no_secrets": false }
}
```

Off while `dir` is empty. `dir` must be absolute and outside the trees an
archive includes whole: the config validation refuses a `dir` inside an
absolute `workspace.context_dir`, and `backup_create` checks again before
every run with the paths resolved exactly as `conduit backup create`
resolves them (relative to the config file, `./workspace` when unset, a
leading `~` both ways, symlinks resolved), refusing the workspace, the
skills directories and the data directory. `conduit backup create` itself
now refuses an output path inside the workspace or a skills directory (it
may still write into the data directory, whose walk leaves archives out).
Archive files (`conduit-backup-<time>.tar.gz`, their `.sha256` and
`.failed` siblings, `.partial` files) found in the workspace are never
archived. `dir` and `no_secrets` cannot be changed through `update_config`
(the owner edits the file and runs `conduit config accept`): an agent must
not be able to redirect secret-bearing archives. Skills directories are not
in scheduled archives (there is no key for it; `conduit backup create
--include-skills` adds them by hand).

With a dir, the nightly `conduit maintenance run` runs:

- **`backup_create`** (policy `on`): first refuses to run when an archive
  in `dir` is dated after now (the clock went back: warning
  `backup_clock`), and when `dir` has less free space than 1.5 × the last
  verified archive. Then `conduit backup create`'s own code writes
  `conduit-backup-<UTC 20060102T150405Z>.tar.gz` into `dir` (created 0700;
  an existing wider directory is left as it is and warned about), 0600,
  written under a temporary name and renamed. The `VACUUM INTO` database
  snapshots are written to `$TMPDIR` first, which needs room for the
  databases. **The archive includes secrets** (the data directory's auth/,
  tls/, tailnet/, `.env`, and the credential files the config names)
  because a restore without them is not a working install; `no_secrets:
  true` leaves them out, as `backup create --no-secrets` does.
  It has its own 60-minute bound outside the nightly run's shared 30-minute
  budget (`OwnBudget`), so a slow earlier task never cuts it off and it
  never starves the others; the lease is renewed throughout.
- **Verification**, what "verified" proves: the whole gzip stream is read
  to its end, so the CRC-32 and length in its trailer are checked (a
  flipped bit anywhere, a damaged trailer, a truncated file fail); every
  tar member is read in full; there is exactly one valid manifest; the
  gateway database is present (and the brain database when the manifest
  lists it); every member's SHA-256 equals the one the manifest recorded
  at create time (`format_minor` 1; archives from before have only the
  stream checks); the gateway database snapshot, extracted alone into a
  0700 temporary directory that is removed afterwards, passes `PRAGMA
  quick_check` (nothing else, and no secret, is written to disk); and a
  restore planned with every destination in a temporary directory writes
  something and rejects nothing. It does not prove a restore on this host
  will succeed (destinations, permissions, disk space). Only then is
  `<archive>.sha256` written (0600, `sha256sum` format). An archive that
  fails is renamed `<archive>.failed` (quarantined: never listed as an
  archive, never rotated); the two newest quarantines are kept and older
  ones deleted (audited).
- **`backup_rotate`** (policy `report`: a dry run that says what it would
  delete; `conduit maintenance report` shows the plan): keeps the newest
  verified archive of each of the last `keep_daily` UTC days,
  `keep_weekly` ISO weeks and `keep_monthly` months, then, over
  `max_total_gb`, drops the oldest kept ones. Only verified archives count
  toward `max_total_gb`. It never deletes the newest verified archive
  (a `max_total_gb` smaller than it is a report warning,
  `backup_max_total`) or any unverified archive, only touches files named
  exactly `conduit-backup-<time>.tar.gz` (and their `.sha256`, plus
  verification files whose archive is gone), and deletes nothing while an
  archive is dated in the future or when the newest verified archive no
  longer matches its checksum. An unverified newest archive does not stop
  it. To let it delete, set `maintenance.scheduler.tasks.backup_rotate.policy`
  to `on` (or run `conduit maintenance run-task backup_rotate --apply` with
  that policy). Each deleted file is recorded by name in the deletion audit.

The report's `archives` block shows the directory, count, bytes, the newest
verified archive not dated in the future, and how many are unverified,
quarantined and future-dated. Warnings: `backup_missing` (none verified
yet), `backup_old` (newest verified older than 2 × the effective `every`,
`scheduler.tasks.backup_create.every` included: warn; 4 ×: crit),
`backup_not_running` (backup_create enabled and its last success older than
2 × `every`, never, or its last 3 runs failed or were cut off),
`backup_clock`, `backup_failed`, `backup_unverified`, `backup_max_total`,
`backup_mode` (directory wider than 0700 or an archive wider than 0600: the
archives hold secrets), `backup_archives_unreadable`.

Size the nightly job for it: the Kubernetes CronJob's
`activeDeadlineSeconds` is now 7200 (30 min shared budget + 60 min backup +
the lease wait); the systemd unit has no start timeout.

Known limit: `conduit backup create` remains runnable from the agent's tool
shell, as before.

Restore an archive with `conduit backup restore <archive>` (see
DEPLOYMENT.md); check one by hand with `sha256sum -c <archive>.sha256` from
the backups directory.

## Log rotation

Files that grew without bound now rotate by size (`<file>.1` is the newest
old generation; the oldest beyond the count is deleted):

| File | Rotates at | Generations kept |
|---|---|---|
| `<workspace>/memory/cron-log.jsonl` (scheduler failure log) | 5 MiB | 3 |
| SSH tool audit log (`with_ssh`) | 10 MiB | 5 |
| `<data_dir>/logs/policy-decisions.jsonl` | as before | 5 rotated + the live file (was 1 + live) |
| `<data_dir>/logs/housekeeping.jsonl` (deletion audit, new) | 10 MiB | 10 |

Rotation happens inside the process that appends, under the lock that
serialises its writes, so a concurrent appender in the gateway never
writes into a renamed file. `conduit policy report` reads all five
generations.

Audit files rotate by size, so how long their evidence lasts depends on
traffic. The report lists, for `policy-decisions`, `principals`,
`housekeeping` and the SSH audit, the generations present and the age of the
oldest retained entry, and warns `audit_retention_short` when a family is at
its generation cap while its oldest entry is younger than 90 days (evidence
is being dropped sooner). Nothing else changes.

## Deletion audit

Every task that deletes (except the four existing CLI tasks, which keep
their own output) appends one JSON line per kind of thing deleted to
`<data_dir>/logs/housekeeping.jsonl`: time, task, trigger, holder, kind,
count and the ids (at most 1000 per line). Ids only, never content: archive
file names, media hashes, token ids, never message text, titles or member
ids. A dry run writes nothing. If the audit cannot be written the run
records a warning.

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

A destructive task other than the four existing ones starts as `report`
(dry run) or `off`. Run by name it is a dry run unless `--apply`; `--apply` is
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
  free pages and reclaimable bytes, `auto_vacuum` mode (none, full,
  incremental; `mixed` for members that differ), and row counts of ordinary tables (FTS5
  virtual and shadow tables left out); per file family (logs, media,
  surface, members' files without their databases, uploads, daily memory,
  cron failure log, recall events, maintenance backups) file count, bytes,
  oldest and newest;
- `growth` since the last recorded inventory;
- `tasks`: every registered task, with spec (touches, deletes, interval, policy), last
  run, last success, failure streak, next due;
- `plans` (CLI only): what session cleanup, backup rotation and the
  messages_fts repair would do now;
- `retention` (CLI and `/api/housekeeping`): per retention task its
  effective policy, age (`days`, 0 = keep forever), `rows`, `eligible`
  (what a run would delete now), `kept` (kept whatever their age: an
  unreadable timestamp, a thread's session...), the oldest timestamp a run
  would delete (or the oldest row when nothing is eligible) and its age in
  days; plus `thread_memos` (count and bytes; kept forever). Members'
  brains are summed, never named;
- `disk`, `backups` (maintenance `VACUUM INTO` backups), `archives`
  (scheduled backup archives, when `maintenance.backups.dir` is set),
  `scheduler` (on/off, window, lease holder);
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
- `tasks` names only housekeeping tasks (every task above but the four
  existing ones); `every` is at least 1 h; `enabled`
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

## Retention (Phase C)

The owner's decisions of 2026-12-10, as defaults. **Every retention task
starts report-only (session retention: off).** A due run records a dry run
and the report shows what it would delete; it deletes only once the owner
sets its policy to `on` in the config file:

```json
"maintenance": {
  "retention": { "brain_archive_days": 180, "alert_history_days": 365, "dlq_days": 30,
                 "sessions": { "telegram_": 365 } },
  "scheduler": { "tasks": { "dlq_retention": { "policy": "on" } } }
}
```

then `conduit config accept`. **`update_config` refuses every
`maintenance.retention.*` key and any change to the policy of a retention
task** (`brain_archive_retention`, `alert_history_retention`,
`dlq_retention`, `session_retention_human`), as a key or inside an object
patch (the parsed configs are compared), the same rule as
`threads.deletion`: the owner edits the file. All of them share the Phase
A rules: a named run needs `--apply` and policy `on` (`conduit maintenance
run-task dlq_retention --apply`), never from the agent's shell
(`CONDUIT_TOOL_SHELL`), dry run without `--apply`. Deletions run in
batches of 500 rows, each its own short statement or transaction
(`session_retention_human`: transactions bounded by message rows, below),
so a large backlog never holds the write lock long. When another writer
holds the database, a batch waits up to the 5 s busy timeout and is
retried while the task's timeout allows; the task therefore fails at the
latest one busy timeout after its timeout, having deleted only whole
batches. An age of 0 keeps everything. Ages are checked when the config
loads (0 to 36500 days).

| Task | Default | Deletes | Audit records |
|---|---|---|---|
| `brain_archive_retention` | 180 days, report | `brain_archive` rows (what eviction, prune and consolidation archived) archived more than N days ago, in the owner's `brain.db` and every member's | the rowid each row had when it was deleted, per brain kind (`brain_archive_entry`, `member_brain_archive_entry`; which member is not recorded); never keys or values |
| `alert_history_retention` | 365 days, report | `alert_history` rows fired more than N days ago | row ids |
| `dlq_retention` | 30 days, report | `ingest_dlq` rows dropped more than N days ago (they hold the text of messages dropped under load) | row ids only, never the text, user or session |
| `session_retention_human` | off, no prefixes | the owner's human sessions under a configured prefix inactive longer than its age | a keyed reference per session (session keys embed chat ids); message ids of a session left partially trimmed |
| thread memos | kept forever | nothing: no task exists; the report counts memos and their bytes | - |

**How ages are read.** `brain_archive.archived_at` is written by every
brain writer as SQLite's `datetime('now')`; the task compares it with
`julianday()` on both sides, never as text, and re-checks the age in each
batch's `DELETE` (a row re-archived since the plan is kept). A value
`julianday()` cannot read is kept and counted as `kept`. The brains are
opened with raw SQL (`mode=rw`, existing files only), never through
`brain.New`, so no brain migration runs. `alert_history.fired_at` holds a
`time.Time` the driver stored as Go's `time.String()`, and
`ingest_dlq.dropped_at` SQLite's `CURRENT_TIMESTAMP`. Text that is a UTC
date-time (both writers' forms: optional fraction, then nothing, `Z`,
`+00:00`, ` +0000` or ` +0000 UTC`) is judged in SQL with `julianday()`
of its first 19 characters, so the report's plan is COUNT/MIN aggregates
and a run selects ids one batch at a time, re-checking the age in each
`DELETE`; any other text (another zone, a `T`) is parsed in Go
(`database.ParseStoredTime`); a row that does not parse is kept. These ids
are AUTOINCREMENT, never reused.

**Human sessions.** Kept forever by default. `maintenance.retention.sessions`
maps a key prefix to days (1 to 36500): `{"telegram_": 365, "tui_": 730}`.
A prefix gets a trailing `_`, so it matches whole key segments: Telegram
and TUI sessions are covered only by a prefix that names them. Prefixes of
automated sessions (`cron_`, `heartbeat_`, `subagent_`, `test_`: use
`retention_days`) and `topic_` are refused at load. Last activity is the
later of `updated_at` and the newest message. The plan reads no whole
table: a range scan of the sessions key per prefix, then per prefix one
aggregate over `idx_messages_session_ts` (count and newest timestamp per
session), parsing single timestamps only for sessions that still hold
non-canonical ones.

Never deleted, whatever the configuration:

- **another principal's session**: this task deletes the owner's sessions
  only. A session stamped with a member (members choose their own thread
  retention; nothing of theirs is swept by an owner setting) or with the
  system principal is skipped; an unstamped session is the owner's (the
  owner tools' rule). The report counts the member sessions that matched a
  prefix (`member_sessions`, a count only);
- a session that belongs to a thread (threads have their own retention),
  any Main's home session, a topic's session;
- a busy session: in the gateway, a turn processing, queued or admitted
  and not finished, a WebSocket client that has the session open, or an
  approval pending for it. The CLI cannot see these, so **from the CLI the
  task deletes only while no gateway runs** (its pidfile names no live
  process); with a live gateway the CLI records a dry run, "not run
  (gateway running; the gateway's scheduler runs this task)". With the
  gateway always up, enable `maintenance.scheduler.enabled` for this task
  to run at all;
- a session whose timestamps cannot be read.

Before the first deletion of a run the task makes sure a backup exists:
a verified scheduled archive younger than twice the backup schedule, or
else (backups not configured, or none recent) the same `VACUUM INTO`
backup of gateway.db session cleanup writes, rotated to
`maintenance.keep_backups`. The run records which. If neither is possible
it refuses and deletes nothing.

Deletion is bounded by message rows: one IMMEDIATE transaction deletes at
most 2000 messages (each with its FTS trigger work) and finishes at most
100 sessions; a larger session is trimmed over several transactions,
oldest messages first, and its session row, saved surface, dead letters
and summaries go with its last messages. Every transaction re-checks each
session it touches (unchanged `updated_at`, the message count the plan saw
minus what the run deleted, still not a thread's, home or topic, still the
owner's, not busy); the task pauses 150 ms between transactions, longer
than SQLite's busy handler sleeps between retries, so a waiting writer
gets the lock instead of being starved. A session that fails the re-check is left
alone from then on; **a partially trimmed session is possible only when it
became active during the run**, and it keeps its newest messages. Then the
deleted sessions' rows (and the trimmed messages' rows) leave search.db's
message mirror. If a turn's user message arrives for a session deleted in
between, the gateway writes the session back (key, chat, principal) and
stores the message (`sessions.Store.AddMessageEnsureSession`), so no
message is lost.

Deleting sessions releases their images: once no message, surface or
other keep-set source names an image, `media_sweep` deletes it after 7
days and `uploads_sweep` (with policy `on`) its upload copy after 90.
History and report never name a configured prefix (they can hold a chat
id): prefixes appear as `prefix#<n>` in sorted order with their counts.

**Where they run.** `alert_history_retention` and `dlq_retention` run
from the nightly `conduit maintenance run` only. `brain_archive_retention`
runs there and, when the in-process scheduler is enabled, in the gateway.
`session_retention_human` deletes from the CLI only while the gateway is
stopped, and otherwise in the gateway's scheduler (see above).

**The Phase B prunes** keep their approved defaults: `uploads_sweep` 90
days (report), `tokens_prune` 90 days (report), `pairings_prune` 30 days
(report).

## auto_vacuum

Databases created by this version are created with
`auto_vacuum=INCREMENTAL`: gateway.db (the server, `conduit token` and
`conduit pairing`), search.db, the owner's and members' brain.db and
`members/shared/shared.db`. The file is created first, on its own
connection built by the same DSN helper as the normal open (so both name
the same file; a path containing `?`, `#` or `%` is left to the normal
open): `auto_vacuum` is set, then a throwaway table is created and
dropped inside an IMMEDIATE transaction that first checks the schema is
empty (SQLite fixes the mode when it writes the header, and the normal
DSN's `journal_mode=WAL` would write it first). An existing file, even an
empty one, is never touched, and the mode is not on the normal DSN, so a
later `VACUUM` does not convert an existing database either. **Existing
databases stay NONE** (owner decision: only on request; converting needs
`PRAGMA auto_vacuum=INCREMENTAL; VACUUM;` with the gateway stopped and
free disk equal to the file). Left out: the vector database (its file
belongs to VecGo's own storage layer, which was not reviewed for this).
The report shows each database's mode.

## What comes next

Phase C closes the design. Not covered yet: `brain_history` (superseded
and deleted fact versions in brain.db, never pruned), and member brains'
rows in search.db. Not done: converting existing databases
(owner request only), REM for members (decided against), turning the
in-process scheduler on by default (after a release of soak).
