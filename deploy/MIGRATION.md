# Moving a systemd install into a container

This moves a gateway that runs under `deploy/conduit.service` into the
container image (Compose, Podman Quadlet or Kubernetes) with its sessions,
tokens, memory and workspace. Nothing is deleted on the old host, so the
systemd install stays available for rollback, and you can keep running it
that way instead.

Paths below are examples. Replace them with yours:

| Placeholder | Example | Where to find it |
|---|---|---|
| `$INSTALL_DIR` | `/opt/conduit` | `WorkingDirectory=` in the unit |
| `$CONFIG` | `/opt/conduit/config.json` | `--config` in `ExecStart=` |
| `$DATA_DIR` | `/home/conduit/.conduit` | `CONDUIT_DATA_DIR` in the unit or env file, else `data_dir` in the config, else `~/.conduit` of the service user |
| `$SECRETS_ENV` | `/opt/conduit/.conduit-secrets.env` | `EnvironmentFile=` in the unit |
| `$STAGE` | `/srv/conduit-move` | a new empty directory, mode 0700 |

## Before you start

`conduit --config $CONFIG migrate check --to container` (read-only) lists, for this install, the
config paths that change, the old-layout paths that cron jobs, the heartbeat file, skills, the unit
and the crontab still name, the files in the install directory that a backup does not carry, and what
would collide while two gateways run. `--to host` and `--to clone --install-dir D --data-dir D`
report the same for a move to another machine or a second install on this one.

## What lives where

| State | systemd install | Container |
|---|---|---|
| Config | `$CONFIG` | `/etc/conduit/config.json` (read-only mount) |
| `gateway.db`, `brain.db`, `search.db`, vector DB | `database.path` (relative paths are under `$INSTALL_DIR`), `brain.path` | `/data` |
| Token-signing key (`auth/token_secret`), `auth.json` (OAuth), MCP token, `tls/`, `tailnet/`, `media/`, `surface/`, `members/` (household members, their brains, `shared/shared.db`), `logs/`, `.env`, SSH server keys | `$DATA_DIR` | `/data` |
| Scheduled backup archives (`maintenance.backups.dir`, if set) | that directory | a separate volume (for example `/backups`): the directory must lie outside `/data` and `/workspace` |
| Approved-config record (`config/`) | `$DATA_DIR/config/`, snapshot next to `$CONFIG` | `/data/config/` (both) |
| Workspace | `workspace.context_dir` | `/workspace` |
| Secrets | `$SECRETS_ENV` | `conduit.env` / Kubernetes Secret |

`conduit backup create` covers all of this except the secrets env file named
by the unit (`EnvironmentFile=`; it is included only when the config names it
as `secrets_file`): the databases as consistent snapshots, the config and its
approved snapshot, the workspace, and the whole data directory including
`auth/token_secret` (without it, or the same `CONDUIT_TOKEN_SECRET`, every
client token stops working), `auth.json` and the private keys. Derived indexes
and transient files are left out (DEPLOYMENT.md, "Backup and Restore"). The
archive therefore contains credentials; keep it 0600 and inside `$STAGE`.

## 1. Prepare (gateway still running)

```bash
sudo -u conduit $INSTALL_DIR/bin/conduit --config $CONFIG version
sudo -u conduit $INSTALL_DIR/bin/conduit --config $CONFIG token list     # note a few token names to check later
# CONDUIT_DATA_DIR as the unit sets it, if it does: the CLI must archive the
# data directory the service uses.
sudo -u conduit env CONDUIT_DATA_DIR=$DATA_DIR $INSTALL_DIR/bin/conduit --config $CONFIG \
    backup create --include-skills -o $STAGE/before-move.tar.gz
```

Pull or build the image you will run, with the same build tags as the binary
(`conduit tools list` shows which optional tools it has): `:latest` core,
`:full`, `:sre`, `:iot`, or `:toolbox` when skills or Bash commands need bash,
git, ssh, python3 or curl. The core image has only a busybox shell.

## 2. Stop the systemd gateway

```bash
sudo systemctl stop conduit.service
sudo systemctl disable conduit.service conduit-maintenance.timer
```

Stopping first matters: a clean stop leaves the SQLite files consistent, and
only one gateway may poll the Telegram bot or run scheduled jobs at a time.

## 3. Stage the data

Restore the archive into the stage with the gateway stopped. `--data-dir`
puts the data directory into `$STAGE/data`, and the databases that lived in
it move along; databases kept elsewhere (`database.path` relative to
`$INSTALL_DIR`) need `--database-path`, and the brain DB is then restored
beside it as `gateway.brain.db`:

```bash
mkdir -p $STAGE/data $STAGE/workspace
sudo $INSTALL_DIR/bin/conduit backup restore --force \
    --data-dir $STAGE/data \
    --database-path $STAGE/data/gateway.db \
    --workspace-path $STAGE/workspace \
    --config-path $STAGE/config.json \
    $STAGE/before-move.tar.gz
(umask 077; grep -v '^#' $SECRETS_ENV > $STAGE/conduit.env)
```

Run `backup restore --dry-run` first to see the plan (every destination, and
what is skipped and why). Add `--restore-ssh-keys` if the SSH/TUI server's
`authorized_keys` should come along. If the old
config set `brain.path`, set it to `/data/gateway.brain.db` in step 4 (or
remove it). Credentials
that the config kept outside the data directory (OAuth store when only the
config set `data_dir`, `mcp.token_file`, `tailnet.state_dir`,
`secrets_file`) are not restored by this command (they would go to their
original absolute paths, and only with `--restore-external`); copy them into
`$STAGE/data` by hand (`umask 077; sudo cp ...`) and point the config there in
step 4. The archive leaves out
the pidfile, logs and the search and vector indexes (rebuilt by the gateway);
the old `approved-config-*` files in `data/config/` are keyed by the old
config path and are not used in the container.

## 4. Rewrite the config paths

Edit `$STAGE/config.json`. Every path must point into `/data` or
`/workspace`:

| Key | New value |
|---|---|
| `port` | `18789` (or change the published port and the health check) |
| `data_dir` | `/data` |
| `database.path` | `/data/gateway.db` |
| `brain.path` (if set) | `/data/gateway.brain.db` (where the restore put it), or remove the key |
| `workspace.context_dir`, `tools.sandbox.workspace_dir` | `/workspace` |
| `tools.sandbox.allowed_paths` | `/workspace`, `/tmp`, plus any of the above |
| `skills.search_paths` | e.g. `/workspace/skills` |
| `ssh.host_key_path`, `ssh.authorized_keys_path`, `ssh.listen_addr` | `/data/ssh/...`, `:2222` |
| `tls.cert_file`, `tls.key_file` (mode `files`) | `/data/tls/...` |
| `remote_ssh` key and `known_hosts_file` paths | `/data/ssh/...` (`~` is `/home/conduit`, which does not persist) |

Then look for anything else that still names the old host layout, in the
config and in workspace files such as cron jobs and `HEARTBEAT.md`:

```bash
grep -rn "$INSTALL_DIR\|$DATA_DIR\|/home/" $STAGE/config.json $STAGE/workspace $STAGE/data/*.json 2>/dev/null
```

Secrets stay `${VAR}` placeholders, with the values in `conduit.env`.
Scheduler jobs of type `system` (host crontab) do not run in the image.

## 5. Load the volumes

Docker / Compose / Podman named volumes (the image itself does the copy, as
root, then hands the files to uid 1000):

```bash
IMAGE=ghcr.io/jefflaplante/conduit:latest
docker volume create conduit_conduit-data          # compose names it <project>_conduit-data
docker volume create conduit_conduit-workspace
docker run --rm --user 0 --entrypoint /bin/sh \
  -v conduit_conduit-data:/data -v conduit_conduit-workspace:/workspace \
  -v $STAGE:/stage:ro $IMAGE -c \
  'cp -a /stage/data/. /data/ && cp -a /stage/workspace/. /workspace/ &&
   chown -R 1000:1000 /data /workspace && chmod 0700 /data'
```

(Quadlet volumes are named `conduit-data`/`conduit-workspace`; use `podman`.)
Bind mounts instead: `sudo chown -R 1000:1000 $STAGE/data $STAGE/workspace`,
or with rootless Podman use `UserNS=keep-id:uid=1000,gid=1000`
(deploy/podman/README.md).

Helm: see `deploy/helm/conduit/README.md`, "Moving an existing install in" (the chart's `mode=load` replaces the admin pod).

Kubernetes: create the Secret from `$STAGE/conduit.env` and put
`$STAGE/config.json` into your overlay as `conduit.json`. Apply, then scale to 0 so the volumes
exist but no gateway runs, and copy through the admin pod
(`deploy/kubernetes/examples/admin-pod.yaml`):

```bash
kubectl -n conduit scale statefulset/conduit --replicas=0
kubectl -n conduit apply -f deploy/kubernetes/examples/admin-pod.yaml
tar czf - -C $STAGE/data . | kubectl -n conduit exec -i conduit-admin -- tar xzf - -C /data
tar czf - -C $STAGE/workspace . | kubectl -n conduit exec -i conduit-admin -- tar xzf - -C /workspace
```

## 6. Approve the config

The container's config path is new, so there is no approved snapshot for it
yet. The first start would record whatever is mounted; approve it explicitly
instead, after reading the summary:

```bash
docker run --rm -it --env-file $STAGE/conduit.env \
  -v conduit_conduit-data:/data -v $STAGE/config.json:/etc/conduit/config.json:ro \
  $IMAGE config accept
# Kubernetes: kubectl -n conduit exec -it conduit-admin -- conduit config accept
```

## 7. Start and verify

Start it (`docker compose -f deploy/compose.yaml up -d` with the config mount
uncommented, `systemctl --user start conduit`, or delete the admin pod and
scale to 1), then:

```bash
curl -fsS http://localhost:18789/health
docker exec conduit conduit status
docker exec conduit conduit token list            # the same tokens as in step 1
docker exec conduit conduit maintenance status    # databases found, no FTS drift
docker logs conduit 2>&1 | grep -i "error\|warn" | head
```

Connect a client with an existing token, send a Telegram message, check that
memory recall and a scheduled job work, and that the agent can reach what it
needs (MQTT broker, Home Assistant, SSH targets) from the container's
network. Re-enable maintenance in its container form (Compose `maintenance`
service, the Quadlet timer, or the Kubernetes CronJob component).

## Rollback

Nothing on the old host changed. Stop the container (it must not run beside
the old gateway), then `sudo systemctl enable --now conduit.service
conduit-maintenance.timer`. Sessions, memory and tokens created inside the
container after the move are not in the old files; to keep them, copy
`/data` and `/workspace` back out and reverse step 4's path changes before
starting the old service.
