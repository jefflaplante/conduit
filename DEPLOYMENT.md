# Conduit-Go Deployment Guide

## Variables

Throughout this guide, replace these placeholders with values for your environment:

| Variable | Description | Example |
|---|---|---|
| `$PROJECT_DIR` | Source code / git checkout directory | `/home/dev/projects/conduit` |
| `$INSTALL_DIR` | Runtime installation directory | `/opt/conduit` |
| `$BUILD_USER` | User that builds and deploys the binary | `deploy` |
| `$SERVICE_USER` | User that the systemd service runs as | `conduit` |

## Standard Deployment Process

### Prerequisites
- Install the systemd unit once, as an administrator (not as `$BUILD_USER`):
  ```bash
  sudo install -m 644 $PROJECT_DIR/deploy/conduit.service /etc/systemd/system/
  sudo systemctl daemon-reload
  sudo systemctl enable conduit.service
  ```
- Optional passwordless rules for the build user in `/etc/sudoers.d/conduit` (edit with `visudo -f`). Keep them to installing the binary as the service user and restarting/checking the service:
  ```bash
  # Conduit-Go binary installation (runs as the service user, not root)
  $BUILD_USER ALL = ($SERVICE_USER) NOPASSWD: /usr/bin/install -m 755 $PROJECT_DIR/conduit $INSTALL_DIR/bin/conduit

  # Restart and inspect the conduit service only
  $BUILD_USER ALL = (root) NOPASSWD: /bin/systemctl restart conduit.service
  $BUILD_USER ALL = (root) NOPASSWD: /bin/systemctl status conduit.service
  ```
- Do **not** grant `NOPASSWD` for `tee /etc/systemd/system/conduit.service` (or any other way to write the unit). Whoever can write that unit can set `User=root` and an arbitrary `ExecStart`, so together with `daemon-reload`/`restart` it is full root access for the build user. Unit changes (and the `daemon-reload` that goes with them) should be done by an administrator.

### Deployment Steps

#### 1. Build the Binary
```bash
cd $PROJECT_DIR
export PATH=$PATH:/usr/local/go/bin:~/go/bin
go build -o conduit ./cmd/gateway
```

#### 2. Install to Service Directory
```bash
sudo -u $SERVICE_USER install -m 755 $PROJECT_DIR/conduit $INSTALL_DIR/bin/conduit
```

#### 3. Restart Service
```bash
sudo systemctl restart conduit.service
```

#### 4. Verify Deployment
```bash
sudo systemctl status conduit.service
```

**Expected output:**
- Active (running)
- ExecStart: `$INSTALL_DIR/bin/conduit server --config $INSTALL_DIR/config.json`
- Telegram bot connected
- Gateway started on configured port

### Service Configuration

**Service File Location:** `/etc/systemd/system/conduit.service`

**Key Configuration:**
- **User/Group:** `$SERVICE_USER`
- **Working Directory:** `$INSTALL_DIR`
- **Binary:** `$INSTALL_DIR/bin/conduit`
- **Config:** `$INSTALL_DIR/config.json`
- **Environment File:** `~/.conduit-secrets.env`
- **Read/Write Paths:** `$INSTALL_DIR/`

### Service File Updates

When updating the service file:

#### 1. Update Template First
Edit `$PROJECT_DIR/deploy/conduit.service` with changes

#### 2. Apply to System (as an administrator)
```bash
sudo install -m 644 $PROJECT_DIR/deploy/conduit.service /etc/systemd/system/
```

#### 3. Reload and Restart
```bash
sudo systemctl daemon-reload
sudo systemctl restart conduit.service
```

### PID File

`conduit stop|restart|status` and `conduit backup restore` find the running gateway through its PID file. The gateway writes it to `--pidfile` if given, else `$RUNTIME_DIRECTORY/conduit.pid`, else `{data_dir}/conduit.pid` (`CONDUIT_DATA_DIR`, then config `data_dir`, then `~/.conduit`). It no longer uses `/tmp/conduit.pid`: with `PrivateTmp=true` that file was invisible to the CLI.

The service templates set `RuntimeDirectory=conduit`, so systemd creates `/run/conduit` (owned by the service user, removed on stop) and the gateway writes `/run/conduit/conduit.pid`. The CLI runs outside the unit and has no `$RUNTIME_DIRECTORY`, so without `--pidfile` it searches `/run/conduit/conduit.pid`, `{data_dir}/conduit.pid`, then the legacy `/tmp/conduit.pid`, and acts on the first one naming a live process.

For an existing unit, add a drop-in instead of replacing the file:
```bash
sudo mkdir -p /etc/systemd/system/conduit.service.d
printf '[Service]\nRuntimeDirectory=conduit\nRuntimeDirectoryMode=0755\n' | \
  sudo tee /etc/systemd/system/conduit.service.d/runtime-dir.conf
sudo systemctl daemon-reload && sudo systemctl restart conduit.service
```

### Automation Commands

#### Full Deploy (Code + Restart)
```bash
cd $PROJECT_DIR && \
export PATH=$PATH:/usr/local/go/bin:~/go/bin && \
go build -o conduit ./cmd/gateway && \
sudo -u $SERVICE_USER install -m 755 conduit $INSTALL_DIR/bin/conduit && \
sudo systemctl restart conduit.service && \
sudo systemctl status conduit.service
```

#### Deploy with Git Commit
```bash
cd $PROJECT_DIR && \
git add . && \
git commit -m "Deploy: $(date '+%Y-%m-%d %H:%M:%S')" && \
export PATH=$PATH:/usr/local/go/bin:~/go/bin && \
go build -o conduit ./cmd/gateway && \
sudo -u $SERVICE_USER install -m 755 conduit $INSTALL_DIR/bin/conduit && \
sudo systemctl restart conduit.service
```

### Troubleshooting

#### Service Won't Start
```bash
# Check service status
sudo systemctl status conduit.service

# Check logs
sudo journalctl -u conduit.service -n 50

# Check port conflicts
netstat -tulpn | grep :18789
```

#### Permission Issues
```bash
# Verify binary permissions
ls -la $INSTALL_DIR/bin/conduit

# Should show: -rwxr-xr-x 1 $SERVICE_USER $SERVICE_USER
```

#### Build Issues
```bash
# Verify Go installation
export PATH=$PATH:/usr/local/go/bin:~/go/bin
go version

# Clean build
cd $PROJECT_DIR
go clean
go build -o conduit ./cmd/gateway
```

### Architecture

**Self-Contained Deployment:**
```
$INSTALL_DIR/
├── bin/
│   └── conduit              # Binary (deployed here)
├── config.json              # Configuration
├── .conduit-secrets.env     # Environment variables
├── workspace/               # Agent workspace
└── logs/                    # Application logs
```

**Development:**
```
$PROJECT_DIR/
├── cmd/gateway/             # Source code
├── internal/                # Source code
├── deploy/conduit.service   # Service template
├── conduit                  # Built binary (temporary)
└── DEPLOYMENT.md            # This guide
```

### Security

- Service runs as a dedicated service user (not root)
- Limited sudo permissions for deployment only (binary install as the service user, restart/status); unit-file changes need an administrator
- Self-contained in `$INSTALL_DIR/` directory
- No system-wide file pollution
- Systemd security hardening enabled

## Housekeeping

Housekeeping (docs/housekeeping.md) keeps the databases and files from bloating. Two triggers run the same tasks and share one lease row in gateway.db, so they never run at the same time:

| Trigger | Runs | Set up |
|---|---|---|
| `conduit maintenance run` (systemd timer, compose profile, Quadlet, Kubernetes CronJob) | session cleanup, thread retention report, FTS repair, VACUUM (as before), then the housekeeping tasks that are due | `deploy/conduit-maintenance.timer` and friends; run it as the gateway's user |
| In-process scheduler | the Phase A tasks `inventory` (daily), `db_optimize` (daily), `fts_optimize` (weekly), `db_integrity` (weekly), and the report-first `brain_expired_purge`, `brain_archive_retention` and `session_retention_human` (they delete only with policy `on`) | `"maintenance": {"scheduler": {"enabled": true}}`; runs inside `maintenance.scheduler.window` (default: quiet hours, else 02:00-05:00), never while a turn runs |

Keep the external timer: session cleanup, VACUUM and scheduled backups run only from it. With the scheduler enabled as well, a timer run that finds the scheduler holding the lease records that it is waiting; the scheduler stops before its next task (at most one housekeeping task later, `task_timeout`, default 10 minutes) and the timer run then runs everything. It waits up to `--lease-wait` (default 15 minutes, longer if `task_timeout` is) and otherwise exits non-zero without running anything, naming the holder.

### Behaviour change of the nightly run

From this version `conduit maintenance run` does more than before:

- it creates two small tables in gateway.db on first use (`housekeeping_runs`, `housekeeping_lease`; the gateway creates them too, as migration 24) and records every task run there (newest 100 per task);
- it takes the housekeeping lease (see above);
- after the four existing tasks it runs the due housekeeping tasks, which open search.db, brain.db, the vector database, every member's `members/<id>/brain.db` and `members/shared/shared.db` read-write: `PRAGMA optimize` and a WAL checkpoint daily, a quick integrity check weekly, and once a week an incremental merge of every FTS5 index (short writes; the first merge on a large index can take minutes, bounded by `task_timeout`). Nothing is deleted.

Its exit status is unchanged for the four existing tasks: non-zero when one of them fails or does not run. A failing housekeeping task prints a `Warning:` line and is recorded; add `--strict` to make it fail the unit.

To turn the new tasks off for the CLI: `"maintenance": {"housekeeping": {"cli_tasks": false}}` (then `run` runs only the four existing tasks; it still records its runs and takes the lease).

### Scheduled backups and log rotation (Phase B1)

Set `"maintenance": {"backups": {"dir": "/var/backups/conduit"}}` (absolute, outside the workspace, writable by the gateway's user) and the nightly `conduit maintenance run` writes one verified archive a day (`backup_create`: `conduit backup create`'s code, then a restore plan into a temporary directory and a `.sha256` file next to the archive). **The archives include secrets** like `backup create` does (`"no_secrets": true` leaves them out); they are 0600 in a 0700 directory and the report warns about wider modes. Copy them off the host encrypted. `backup_rotate` (keep 7 daily, 4 weekly, 6 monthly verified archives, optional `max_total_gb`) only reports what it would delete until `maintenance.scheduler.tasks.backup_rotate.policy` is `on`; it never deletes the newest verified archive or one that failed verification. Without `backups.dir` nothing changes. Backups run only from the CLI, never inside the gateway, so the timer must be installed; the report warns `backup_old` when the newest verified archive is older than twice the schedule (critical at four times). No unit file changes: the existing `conduit-maintenance.timer` (and the compose/Quadlet/Kubernetes equivalents) drive it; `backup_create` has its own 60-minute bound outside the run's shared 30-minute budget, so allow about two hours for the nightly job (the Kubernetes CronJob's `activeDeadlineSeconds` is now 7200; the systemd unit has no start timeout). The database snapshots go through `$TMPDIR` first, and `dir` needs 1.5 × the last archive free. Verification reads the whole archive, checks per-entry SHA-256 against the manifest, and runs `quick_check` on the gateway database snapshot; a failed archive is renamed `.failed`. `dir` and `no_secrets` can be changed only by editing the file (`update_config` refuses them).

The gateway's daily surface and image sweeps and the REM cron job now run through the housekeeping runner (recorded, audited), so the gateway writes `housekeeping_runs` and takes the lease even with the scheduler off (`maintenance.scheduler.enabled` only governs the Phase A tasks); the REM job no longer makes a model call (same phases as before; a job target gets the run summary). Saved views and thread memos are in the image keep set, and a keep-set source that cannot be read stops the sweep from deleting anything; the report warns over `maintenance.warnings.media_gb` (5 GiB). Images that chat messages refer to are no longer deleted after 7 days. New report-first tasks list what they would delete: `tokens_prune`, `pairings_prune`, `uploads_sweep`, `brain_expired_purge`; apply the first two with `conduit token prune --yes` / `conduit pairing prune --yes`, the others by setting their policy to `on`. `conduit maintenance config-report` lists stale config items.

Retention (Phase C, docs/housekeeping.md "Retention (Phase C)"): new report-first tasks `brain_archive_retention` (180 days, owner and member brains), `alert_history_retention` (365 days) and `dlq_retention` (30 days) run with the nightly `conduit maintenance run` as dry runs and the report (`conduit maintenance report`, `/api/housekeeping` `retention`) shows what each would delete now; nothing is deleted until you set `maintenance.scheduler.tasks.<task>.policy` to `on` (ages under `maintenance.retention`); `update_config` refuses every `maintenance.retention.*` key and these tasks' policies, so edit the file and run `conduit config accept`. Human conversations stay forever unless you configure `maintenance.retention.sessions` and turn `session_retention_human` on: it deletes only the owner's sessions (never members', threads, Main homes, topics or busy sessions), writes a `VACUUM INTO` backup first unless a recent verified archive exists, and deletes from the CLI only while the gateway is stopped (with the gateway running it needs `maintenance.scheduler.enabled`). Thread memos are never deleted. Databases created from this version (a fresh install, a new member's brain, a rebuilt search.db) use `auto_vacuum=INCREMENTAL` and `db_optimize` returns up to 8 MiB of free pages per run from them; existing databases are not converted. With an unchanged config this version deletes nothing it did not delete before.

From this version these files rotate by size instead of growing: the scheduler failure log `<workspace>/memory/cron-log.jsonl` (5 MiB, 3 generations), the SSH tool's audit log (10 MiB, 5), `<data_dir>/logs/policy-decisions.jsonl` (5 rotated generations plus the live file, instead of 1 plus live) and the new deletion audit `<data_dir>/logs/housekeeping.jsonl` (10 MiB, 10). Ship the `.1`… generations too if you collect these files.

Check on it:

```bash
conduit maintenance report            # sizes, growth, last runs, plans, warnings
conduit maintenance report --summary  # one line: ok/warn/crit and the worst warning
curl -H "Authorization: Bearer $TOKEN" https://<host>/api/housekeeping?summary=1
```

Warnings to act on: `maintenance_not_running` (the nightly timer has not succeeded for `cli_stale_days`, default 3, or never ran: check `systemctl list-timers conduit-maintenance.timer`), `wal_large` (a long-lived reader keeps the WAL from checkpointing), `free_pages` (run `conduit maintenance run-task database_maintenance` to VACUUM gateway.db), `disk_free`, `backup_old`, `task_failed` (critical for `db_integrity` when it found damage: stop the gateway and restore from a backup or run `sqlite3 <db> .recover`), `task_warning` (a checkpoint blocked by a reader, an integrity check that did not finish in time).

## Backup and Restore

> **Upgrading an install from before December 2026?** Read [UPGRADING.md](UPGRADING.md) first: every behaviour change and every new switch in one place.

> **Before an upgrade**, take a cold copy with `scripts/pre-upgrade-backup.sh` (state, data directory, workspace and the current binary, verified): see [BACKUPS.md](BACKUPS.md). Migrations only go forward, so that copy is the way back.

> **Behaviour change (PR #58):** `conduit backup create` now archives the token-signing key, OAuth tokens, the MCP token, TLS/tailnet/SSH private keys, `.env` and every credential file the config names, by default. Existing unattended jobs (cron, systemd timers, CI) that run `backup create` now produce **credential-bearing archives**: check where they are copied and who can read them, or add `--no-secrets`. `backup create --json` reports `contains_secrets` and `secret_paths` (the number of credential entries) for automation to check.

`conduit backup create` writes one `.tar.gz` that is enough to restore a working install, without re-issuing client tokens or logging in to OAuth again. It runs while the gateway is up: every SQLite database is copied with `VACUUM INTO` (a consistent snapshot through the WAL), never as a raw file.

```bash
umask 077
conduit --config $CONFIG backup create -o /secure/conduit-backup.tar.gz
conduit backup list /secure/conduit-backup.tar.gz            # what is in it, what was left out and why
conduit backup list --verbose /secure/conduit-backup.tar.gz  # every entry, plus the exclusion rules
```

**The archive contains credentials**: the token-signing key (`auth/token_secret`; without it every client token stops working), OAuth tokens, the MCP token, TLS, tailnet and SSH private keys, `authorized_keys`, `.env`, and every credential file the config names wherever it lies (`secrets_file`, `mcp.token_file`, `tailnet.state_dir`, `ssh.*_path`, `tls.cert_file`/`key_file`, `remote_ssh` identity files, kubeconfigs, MQTT client certificates). It is created mode 0600 (written to a temporary file and renamed, so an existing looser file at the output path does not keep its mode) and `backup create` says so when it holds secrets. Encrypt it before it leaves the host. `--no-secrets` leaves all of these out; a restore from such an archive needs new client tokens (unless `CONDUIT_TOKEN_SECRET`/`auth.token_secret` supplies the same key), a new `conduit auth login`, and clients re-pin a regenerated self-signed certificate. `--no-secrets` does **not** remove `gateway.db` and `brain.db` (token hashes, Telegram pairings, conversations, memory) or the config file: a secret written inline in the config (rather than `${VAR}`) is in the archive either way.

What it contains: the data directory is included **by default**, minus a documented exclusion list, so state a later release adds under it is covered without a change to the backup code. `manifest.json` is written last and records every exclusion and every file that could not be archived.

| Path | In the archive | Why |
|---|---|---|
| `database.path` (gateway.db) | yes, `database/` (snapshot) | sessions, messages, token hashes, pairings, topics, home tiles |
| `brain.path` (brain.db) | yes, `database/` (snapshot) | long-term memory |
| config file | yes, `config/` | |
| `.<config>.approved` next to the config | yes, `config/`; restored next to the restored config | without it the restored hash record makes the gateway refuse to start |
| `workspace.context_dir` | yes, `workspace/` | `cron_jobs.json`, `memory/` (incl. heartbeat `alerts/deferred.json`), workspace files; symlinks that lead out of the workspace are not followed |
| `<data_dir>/auth/` (`token_secret`, `mcp_token`) | yes (secret) | client tokens and the MCP bearer token keep working |
| `<data_dir>/auth.json` | yes (secret) | OAuth login |
| `<data_dir>/tls/` | yes (secret) | self-signed certificate clients pin, ACME cache |
| `<data_dir>/tailnet/` | yes (secret) | tailnet node identity |
| `<data_dir>/ssh/`, `ssh_host_key`, `authorized_keys` | yes (secret) | SSH/TUI server identity and access |
| `<data_dir>/.env`, `tui.json` | yes (secret) | |
| `<data_dir>/config/` | yes | approved-config hash records and container snapshots |
| `<data_dir>/media/`, `surface/`, any other file or directory | yes | images, client node/tool declarations, queued device calls, future state |
| other SQLite files under `<data_dir>` | yes (snapshot) | |
| OAuth store outside the data dir, `mcp.token_file`, `tailnet.state_dir`, `secrets_file` | yes, `external/` (secret) | credentials the config keeps elsewhere |
| `ssh.host_key_path`, `ssh.authorized_keys_path` outside the data dir | yes, `ssh/` | restored only with `--restore-ssh-keys` (they are written to config-named paths) |
| `<data_dir>/logs/` | no, unless `--include-logs` | transient: policy decision log, LLM call log |
| `<data_dir>/plugin-data/` | no, unless `--include-plugin-data` | the private directories of plugins with `private_data` (docs/plugins.md); an archive that includes them holds what the plugins keep, in the clear |
| `<data_dir>/plugin-data/<name>/` of a plugin whose entry sets `backup` | yes (SQLite files as snapshots) | that plugin's private directory, in `conduit backup create` and the scheduled backup; in the clear |
| `conduit.pid`, `*.pid.port`, `.conduit-restart.json` | no | transient |
| search.db, vector index | no | derived: the gateway re-syncs search.db at start; the vector index is re-embedded over time (embedding calls) |
| `*-wal`, `*-shm`, `*-journal` | no | the database is snapshotted instead |
| `<db>.backup.<timestamp>`, `*.tar.gz`, `*.tgz`, `.conduit-backup-*.partial`, the archive being written | no | earlier or unfinished backups |
| symlinks, sockets, devices under the data dir | no | not followed |
| unreadable files, files that look like SQLite but cannot be snapshotted | no, with a warning | `backup create` ends with "Backup completed with N warning(s)" and the manifest lists them |
| skills directories | only with `--include-skills` | usually a checkout |
| `tls.cert_file`/`key_file` (mode `files`) and `remote_ssh` key paths outside the data dir | no | managed by the operator (certbot, your SSH setup) |

`--include-ssh-keys` is still accepted but no longer needed (SSH keys are included by default); together with `--no-secrets` it is an error. Database snapshots are made in a private `$TMPDIR/conduit-backup-<n>` directory that is removed at the end; a later run removes such directories older than 24 hours that a crashed run left behind.

### Restore

Stop the gateway first: `backup restore` refuses while the pidfile names a live process or the port answers.

```bash
umask 077
conduit backup restore --dry-run conduit-backup.tar.gz   # the plan, nothing written
conduit backup restore conduit-backup.tar.gz             # to the archived paths
conduit backup restore --data-dir /srv/conduit/data --config-path /etc/conduit/config.json conduit-backup.tar.gz
```

Restore first builds one plan from the archive and prints it, for `--dry-run`, before the confirmation prompt, and also with `--force` (which only skips the question). The plan lists every destination (the data directory, config, databases, SSH keys, external credentials), marking those outside `--data-dir`/`--workspace-path`; every entry as WRITE, MKDIR (create), CHMOD (an existing directory inside the data directory gets the archived mode), KEEP (an existing directory left as it is: a section root such as the data directory itself is never chmodded), SKIP (with the reason) or REJECT (unsafe); and every stale `-wal`/`-shm`/`-journal` that will be deleted beside a restored database. The restore then follows that plan and stops if the archive changed meanwhile.

- The data directory goes back to its archived path or `--data-dir`; databases, config and workspace that lived inside the archived data directory move with it unless `--database-path`, `--config-path` or `--workspace-path` say otherwise.
- Credentials the config kept outside the data directory (`external/`) are written to the absolute paths recorded in the archive, and only with `--restore-external`. Without it they are skipped and listed as skipped, also with `--force`. They are not moved by `--data-dir`.
- `authorized_keys` grants SSH access: it is restored (from the data directory or from `ssh.authorized_keys_path`) only with `--restore-ssh-keys`, like SSH keys named by the config.
- `--skip-config` keeps the current config file, its approved snapshot and its approval records in `<data_dir>/config/`.
- Restored credential files are 0600 and credential directories 0700 whatever the archive says; every other mode loses group/other write; new data-directory directories are 0700.
- Entries that would land outside their directory (`../`, absolute names, symlink or hard-link entries, a symlinked directory in the target) are refused. A data directory, workspace, skills or external directory that is `/`, a system directory (`/etc`, `/usr`, `/var`, ...) or the home directory is refused, as is an archived file destination of `/`.
- Archives are bounded: at most 1,000,000 entries (`--max-entries`), 256 GiB written (`--max-total-size`, bytes) and a 16 MiB `manifest.json`; an archive with two manifests is refused.
- Files in the target that are not in the archive are left alone. Restoring to a different config path works: the approved snapshot is placed next to the new config, and the gateway records a new hash on its first start.
- Archives from earlier releases (format 1.0, without the data directory) still restore; a release before this one refuses a 2.0 archive rather than silently skipping its data directory.

## Container

The `Containerfile` builds a static binary into an Alpine image that runs as uid/gid 1000 (`conduit`) under `tini` as PID 1 (signal forwarding, reaping of orphaned Bash-tool processes). `.github/workflows/container.yml` publishes multi-arch (amd64/arm64) images to `ghcr.io/jefflaplante/conduit`:

| Tag | Build tags | Shell tools |
|---|---|---|
| `latest` | core | busybox |
| `full` | datadog, k8s, pagerduty, sre, mqtt, ssh, unifi, tailnet | busybox |
| `sre` | datadog, pagerduty, sre | busybox |
| `iot` | mqtt, unifi | busybox |
| `toolbox` | same as `full` | bash, git, openssh-client, rsync, curl, jq, python3 (+yaml, requests), sqlite, bind-tools, netcat, coreutils (`--target toolbox`) |

The Bash tool runs `sh -c`, which busybox covers, but skills run `bash`/`python3` scripts, the Context tool runs `git`, and SRE work wants ssh and curl: use `toolbox` for those. Not in any image: ffmpeg/edge-tts (TTS), node and the `claude` CLI (claude-code provider), `gws`/`gog`; extend the `toolbox` stage for them.

Deployment files: `deploy/compose.yaml` (Docker/Podman Compose), `deploy/podman/` (Quadlet, systemd-managed), `deploy/kubernetes/` (kustomize base), and `deploy/MIGRATION.md` for moving a systemd install into a container.

Home devices (zigbee2mqtt, topic mappings, Home Assistant), the `Home` tool and direct MQTT buttons need no build tag and work in every image; the `mqtt` tag only adds the `MQTT` tool. See [reference/home.md](reference/home.md).

Before pushing, CI runs each variant with a throwaway env and requires `/health` to return 200, the DB and token secret to be created on `/data`, `conduit status` to find the process, `tini` to be PID 1 and a SIGTERM to drain cleanly. It also runs the Kubernetes config with a read-only root filesystem through the config-approval cycle (start, change, refused, `config accept`, start), renders and schema-checks the Kubernetes manifests, parses the Compose file and runs the Quadlet generator on `deploy/podman/`.

### Image Layout

| Path | Purpose |
|---|---|
| `/usr/local/bin/conduit` | Binary (entrypoint) |
| `/etc/conduit/config.json` | Default config from `configs/container/conduit.json` (read-only); `CONDUIT_CONFIG` points CLI commands at it |
| `/data` (volume) | `data_dir` (`CONDUIT_DATA_DIR=/data`) and working directory: `gateway.db` with its search/brain DBs, `auth/token_secret`, `auth/mcp_token`, `auth.json` (OAuth), `tls/`, `config/` (approved-config snapshot and hash), `.env`, `conduit.pid` |
| `/tmp`, `/home/conduit` | The only other paths written (tool sandbox temp files; the agent's own ssh/git dotfiles). With a read-only root, mount tmpfs there |
| `/workspace` (volume) | Agent workspace and tool sandbox root |

The default config listens on 18789 (the port the image EXPOSEs and health-checks), reads `${ANTHROPIC_API_KEY}`, and enables file, search and web-fetch tools but not `Bash`. Only the braced `${VAR}` form is expanded (see `reference/guides/ENV_AND_SECRETS.md`). Secrets can also go in `/data/.env`.

### Run

```bash
podman run -d --name conduit \
  -p 127.0.0.1:18789:18789 \
  -e ANTHROPIC_API_KEY \
  -v conduit-data:/data -v conduit-workspace:/workspace \
  ghcr.io/jefflaplante/conduit:latest

curl -fsS http://localhost:18789/health
podman exec conduit conduit status
podman exec conduit conduit token create --client-name my-client --role owner
```

CLI commands run with `exec` read `/etc/conduit/config.json` without `--config`: the image sets `CONDUIT_CONFIG`, which is the `--config` default when set. (Images before this change need `--config /etc/conduit/config.json`, or the CLI creates a default `config.json` in `/data`.)

Named volumes inherit the image's ownership on first use. For a bind mount, the host directory must be writable by uid 1000: `chown 1000:1000 ./data`, or with rootless podman use `-v ./data:/data:U`.

To use your own config, mount it over the default and keep `"port": 18789`, `data_dir`/`database.path` under `/data`, and the workspace under `/workspace`:

```bash
-v ./config.json:/etc/conduit/config.json:ro
```

If you change the port, also change the published port and override the health check (`--health-cmd`, or `healthcheck:` in compose).

Set `TZ` (e.g. `-e TZ=Europe/Paris`) for quiet hours, cron schedules and log times; the image has tzdata.

### Ports

| Port | Listener | Notes |
|---|---|---|
| 18789 | HTTP + WebSocket, `/health` (`port`) | Published on loopback by the examples |
| 18790 | HTTPS listener (`tls.port`, config `tls`) | With TLS on, the plain listener binds loopback inside the container unless `tls.keep_plain`; the in-container health check still works, remote HTTP does not |
| 18791 on 127.0.0.1 | MCP server for the claude-code provider (`claude_code.mcp_port`) | Loopback only, not reachable from outside the container |
| 2222 | SSH/TUI (config `ssh`, `listen_addr`) | Off by default |
| tailnet | Embedded Tailscale (`with_tailnet`: `full`, `toolbox`) | Userspace, needs no capabilities or TUN device; binds no host port; node state in `/data/tailnet` |

The config is refused at load (startup, `config accept`, a live reload) when two enabled listeners would bind the same port on overlapping addresses, for example `port` and `tls.port` both 18790. The message names both settings and the port. Listeners that are off are not checked, and loopback and all-interfaces count as overlapping.

Behaviour change: the MCP server's default port was 18790, the same as the HTTPS listener's, so with both on the MCP server failed to bind (logged, gateway running without it). It is now 18791. An install that set `mcp_port` keeps it. The claude-code provider follows by itself: the gateway writes `.mcp.json` in `working_dir` with the port it serves at every start, and moves a leftover `conduit` entry at `http://127.0.0.1:18790/mcp` there to the new port. A Claude Code config you wrote yourself elsewhere (`~/.claude.json`, another repo's `.mcp.json`) still says 18790: change it. An install whose `port` is 18791 and that runs the claude-code provider without `mcp_port` is now refused at load; set either one.

### Config approval in a container

The gateway refuses to start with a config that differs from the last approved one (`conduit config accept`, `.claude/CLAUDE.md`). With the config mounted read-only, the approved snapshot and its hash are kept on the data volume, in `/data/config/approved-config-<id>.{json,sha256}`, keyed by the config's path. The first start records the mounted config. After that:

- Change the mounted file, then approve it while the old gateway still runs: `docker exec -it conduit conduit config accept` (shows the changed keys, type yes), then restart.
- If it already restarted and refuses to start (`... is not the approved config`), approve it in a throwaway container with the same mounts: `docker compose -f deploy/compose.yaml run --rm conduit config accept`.
- The image's built-in default config is meant for a first look. If an image upgrade changes it, the gateway refuses to start until you accept the new default; a long-lived deployment should mount its own config.

`config accept` refuses to run from the agent's own tools: commands of the Bash tool carry `CONDUIT_TOOL_SHELL=1`, and it checks whether a parent process is the gateway (including the gateway as PID 1 in a container without an init). `docker exec` and `kubectl exec` processes are not the gateway's children.

### AI provider login

An API key (`ANTHROPIC_API_KEY` in the env file) needs nothing interactive. `conduit auth login` (OAuth) waits for a browser redirect to `http://localhost:<port>/callback` inside the container, which a published port cannot reach. Run it with host networking against the data volume, and open the URL on the same machine (or through `ssh -L 8085:localhost:8085`):

```bash
docker run --rm -it --network host -v conduit_conduit-data:/data ghcr.io/jefflaplante/conduit:latest \
  auth login --no-browser --port 8085
```

The token is stored in `/data/auth.json` and refreshed by the gateway. Kubernetes: see `deploy/kubernetes/README.md` (`kubectl port-forward`).

### Read-only root filesystem

The gateway writes only to `/data`, `/workspace` and `/tmp`. `deploy/compose.yaml`, the Quadlet unit and the Kubernetes StatefulSet run with a read-only root and tmpfs (or `emptyDir`) for `/tmp` and `/home/conduit`. Anything the agent's commands write to `$HOME` (ssh `known_hosts`, git config) is lost on restart; point `remote_ssh` key and known-hosts paths at `/data/ssh/`.

### Storage

Keep `/data` on a local disk or block device. SQLite in WAL mode needs shared memory and POSIX locks that NFS, SMB and CephFS do not provide reliably; a database on such a share can be corrupted. Never run two gateways on the same `/data`.

### Maintenance

There is no systemd timer in a container. Run `conduit maintenance run` from the host's scheduler while the gateway runs (SQLite WAL with a busy timeout handles the second process, as with `conduit-maintenance.timer`):

- Compose: `docker compose -f deploy/compose.yaml run --rm maintenance` (a service in the `maintenance` profile) from cron or a systemd timer.
- Quadlet: `deploy/podman/conduit-maintenance.service` with `deploy/conduit-maintenance.timer`.
- Kubernetes: the `deploy/kubernetes/components/maintenance` CronJob, or `kubectl exec`.

Or let the gateway run the non-destructive housekeeping tasks itself as well (`maintenance.scheduler.enabled`, see [Housekeeping](#housekeeping) above); the deleting tasks still need one of the above. Run the maintenance command as the gateway's user (the containers above already do).

### Podman Quadlet

`deploy/podman/` has a Quadlet `.container` unit and two `.volume` units: systemd supervises the container as it does `conduit.service`. Rootless and rootful setup, uid mapping for bind mounts and SELinux labels are in `deploy/podman/README.md`.

### Kubernetes

`deploy/kubernetes/` is a kustomize base: a single-replica StatefulSet (SQLite: never more than one, no rolling overlap), ReadWriteOnce claims for `/data` and `/workspace`, probes on `/health`, non-root with all capabilities dropped and a read-only root, `terminationGracePeriodSeconds: 30`, and the config from a ConfigMap. See `deploy/kubernetes/README.md`.

### Compose

`deploy/compose.yaml` runs the image with both named volumes, an env file, the health check, a 30s stop grace period (the gateway drains in-flight turns on SIGTERM for up to 27s), and dropped capabilities:

```bash
cp deploy/conduit.env.example deploy/conduit.env   # add ANTHROPIC_API_KEY
chmod 600 deploy/conduit.env
docker compose -f deploy/compose.yaml up -d        # or podman-compose
docker compose -f deploy/compose.yaml ps           # (healthy)
docker compose -f deploy/compose.yaml logs -f
```

`deploy/conduit.env` is gitignored by the `*.env` rule. `docker compose ... build` builds from the checkout instead of pulling.

### Backup

Everything stateful is on the `/data` and `/workspace` volumes, and `conduit backup create` covers both, consistently, while the gateway runs (see [Backup and Restore](#backup-and-restore)):

```bash
umask 077   # the local copy is created owner-only
docker compose -f deploy/compose.yaml exec conduit conduit backup create -o /data/conduit-backup.tar.gz
docker compose -f deploy/compose.yaml cp conduit:/data/conduit-backup.tar.gz ./conduit-backup.tar.gz
docker compose -f deploy/compose.yaml exec conduit rm /data/conduit-backup.tar.gz
```

The archive written into `/data` is not included in itself or in later backups. Scheduled backups (`maintenance.backups.dir`) need their own volume, for example `-v conduit-backups:/backups` with `"dir": "/backups"`: the directory must lie outside `/data` and `/workspace`, and `backup_create` refuses it otherwise. They run from the maintenance container, CronJob or Quadlet unit, so mount the volume there too. Stop the container before a restore: `conduit backup restore` refuses to run while the pidfile names a live process or the port answers; run it with `docker compose ... run --rm -v "$PWD":/restore:ro conduit backup restore /restore/conduit-backup.tar.gz`.

No Helm chart is provided; the reference host runs systemd, which remains supported.

---

**Last Updated:** 2026-12-10  
**Service Version:** Conduit-Go 1.0.0  
**Target Environment:** Linux server with systemd