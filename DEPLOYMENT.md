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
| 18789 | HTTP + WebSocket, `/health` | Published on loopback by the examples |
| 18790 | HTTPS listener (config `tls`) | With TLS on, the plain listener binds loopback inside the container unless `tls.keep_plain`; the in-container health check still works, remote HTTP does not |
| 2222 | SSH/TUI (config `ssh`, `listen_addr`) | Off by default |
| 18790 on 127.0.0.1 | MCP server (`claude_code.mcp_port`) | Loopback only, not reachable from outside the container; same default port as TLS, so change one if both are on |
| tailnet | Embedded Tailscale (`with_tailnet`: `full`, `toolbox`) | Userspace, needs no capabilities or TUN device; node state in `/data/tailnet` |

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

Everything stateful is on the `/data` and `/workspace` volumes. `conduit backup create` makes a consistent copy of the databases, config and workspace while the gateway runs, but not of the rest of `/data` (`auth/token_secret`, without which client tokens stop working, `auth.json`, `tls/`, `config/`, `media/`, `tailnet/`), so also copy the volume, with the gateway stopped for a consistent copy:

```bash
docker compose -f deploy/compose.yaml exec conduit conduit backup create --include-ssh-keys -o /data/conduit-backup.tar.gz
docker compose -f deploy/compose.yaml stop
docker run --rm --entrypoint tar -v conduit_conduit-data:/data:ro -v conduit_conduit-workspace:/workspace:ro \
  -v "$PWD":/backup ghcr.io/jefflaplante/conduit:latest czf /backup/conduit-volumes.tgz /data /workspace
docker compose -f deploy/compose.yaml start
```

(`/backup` must be writable by uid 1000, or add `--user 0`.) Stop the container before a restore: `conduit backup restore` refuses to run while the pidfile names a live process or the port answers; run it with `docker compose ... run --rm conduit backup restore <archive>`.

No Helm chart is provided; the reference host runs systemd, which remains supported.

---

**Last Updated:** 2026-12-09  
**Service Version:** Conduit-Go 1.0.0  
**Target Environment:** Linux server with systemd