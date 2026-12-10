# Backups

Conduit has three ways to back up a deployment. They answer different questions.

| Method | Gateway running? | Use it for | Needs working Conduit code? |
|---|---|---|---|
| `scripts/pre-upgrade-backup.sh` (cold copy) | stopped | **before an upgrade**: a way back that includes the old binary | no |
| `conduit backup create` | yes | an on-demand, portable archive (move to another host, off-site copy) | yes |
| Scheduled backups (`maintenance.backups`) | yes | nightly verified archives with rotation | yes |

The last two are described in [DEPLOYMENT.md](DEPLOYMENT.md#backup-and-restore) ("Backup and Restore" and
"Scheduled backups and log rotation"). This file covers the pre-upgrade script.

## Before an upgrade: `scripts/pre-upgrade-backup.sh`

Gateway database migrations only go forward. Once a new binary has started against your databases, the old
binary must not be run against them again. The way back from a bad upgrade is therefore a copy of the state
taken **before** the new binary starts, together with the old binary. The script makes exactly that, and it
does not depend on any Conduit code working.

What it does, in order:

1. Checks the plan: sources exist, the destination is not inside a source, there is enough free space.
2. Stops the service and waits until no `conduit` process is running. It refuses to copy live databases.
3. Copies the state directory, the data directory, the workspace (when it lives outside those two) and the
   current binary into a new mode-700 directory, with `cp -a` (so `-wal`/`-shm` files and dotfiles holding
   secrets come along).
4. Runs `PRAGMA integrity_check` on every SQLite database **in the copy** and fails, naming the file, if any
   is damaged.
5. Writes `SHA256SUMS`, `VERSION.txt` (the old binary's `conduit version`) and `ROLLBACK.txt` (the restore
   commands with your paths filled in).
6. Leaves the service **stopped**, ready for you to deploy the new binary. With `--restart` it starts the old
   build again instead.

Requirements: `bash`, `sqlite3`, standard coreutils. `jq` is optional (used to read the workspace path from
the config).

### Usage

```bash
scripts/pre-upgrade-backup.sh --dry-run    # print the plan; stops and copies nothing
scripts/pre-upgrade-backup.sh              # back up, leave the service stopped
scripts/pre-upgrade-backup.sh --restart    # back up, start the old build again
```

Always look at the `--dry-run` plan first, in particular the `state:`, `data dir:`, `workspace:` and
`binary:` lines.

Then upgrade:

```bash
scripts/pre-upgrade-backup.sh
make build-prod                            # or however you build
sudo install -m 0755 bin/conduit /usr/local/bin/conduit
sudo systemctl start conduit
conduit version && make health
```

### Settings

All settings are environment variables.

| Variable | Default | Meaning |
|---|---|---|
| `SERVICE` | `conduit` | systemd unit to stop (and start with `--restart`) |
| `SYSTEMCTL` | `sudo systemctl` | how to call systemctl; use `"systemctl --user"` for a user unit |
| `STATE_DIR` | `~/ocgo` | directory holding the config file, secrets files and databases |
| `CONFIG` | `$STATE_DIR/config.json` | config file, read only to find the workspace |
| `DATA_DIR` | `$CONDUIT_DATA_DIR`, else `~/.conduit` | the data directory |
| `WORKSPACE_DIR` | `workspace.context_dir` from the config (relative to the config's directory; `./workspace` when unset) | the workspace; copied separately only when it is outside `STATE_DIR` and `DATA_DIR` |
| `CONDUIT_BIN` | `conduit` on `PATH` | the binary to keep as `conduit.old` |
| `BACKUP_ROOT` | `~` | where the backup directory is created |
| `STOP_TIMEOUT` | `60` | seconds to wait for the process to exit |

Example for an install under `/etc/conduit` with a user unit:

```bash
STATE_DIR=/etc/conduit DATA_DIR=/var/lib/conduit SYSTEMCTL="systemctl --user" \
  BACKUP_ROOT=/var/backups scripts/pre-upgrade-backup.sh --dry-run
```

If your databases are not under `STATE_DIR` or `DATA_DIR` (an absolute `database.path` elsewhere, for
example), they are **not** copied: point `STATE_DIR` at the directory that holds them, or copy them yourself.
The script fails if it finds no SQLite database at all in the copy.

### What you get

```
~/conduit-pre-upgrade-YYYYMMDD-HHMMSS/     (mode 700)
  state/          copy of STATE_DIR
  dot-conduit/    copy of DATA_DIR
  workspace/      copy of the workspace, only if it was outside the two above
  conduit.old     the binary that was installed
  VERSION.txt     its `conduit version` output
  SHA256SUMS      checksums of every file in the backup
  ROLLBACK.txt    the restore commands for this backup
```

**The directory contains secrets** (token-signing key, OAuth tokens, private keys, anything in the config).
Keep it mode 700 and encrypt it before it leaves the host.

Check a backup later with:

```bash
cd ~/conduit-pre-upgrade-YYYYMMDD-HHMMSS && sha256sum -c SHA256SUMS --quiet
```

### Rolling back

`ROLLBACK.txt` in the backup has these commands with your paths:

```bash
sudo systemctl stop conduit
mv "$STATE_DIR" "$STATE_DIR.failed-upgrade"
mv "$DATA_DIR"  "$DATA_DIR.failed-upgrade"
cp -a <backup>/state        "$STATE_DIR"
cp -a <backup>/dot-conduit  "$DATA_DIR"
cp -a <backup>/conduit.old  "$(command -v conduit)"     # may need sudo
sudo systemctl start conduit
```

Restore the workspace copy too if the backup has one. Everything written after the backup was taken
(conversations, memories, files) is lost by a rollback; the `.failed-upgrade` directories keep it in case
you need to pull something out.

### Limits

- systemd only. For containers, stop the container and copy the volumes; for Kubernetes, scale the
  StatefulSet to zero and snapshot the volume (see [deploy/MIGRATION.md](deploy/MIGRATION.md)).
- The copy is as large as the state itself; there is no compression or rotation. Delete old
  `conduit-pre-upgrade-*` directories once an upgrade has proven itself.
- The integrity check proves the copied databases are structurally sound, not that the data in them is what
  you expect.
- It does not replace off-host backups. A cold copy on the same disk does not survive losing the disk: use
  scheduled backups, copied off the host encrypted, for that.
