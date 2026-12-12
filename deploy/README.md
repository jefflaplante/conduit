# Conduit-Go Deployment

## Quick Start

### 1. Build the binary

```bash
cd $PROJECT_DIR
mkdir -p bin
/usr/local/go/bin/go build -o bin/conduit ./cmd/gateway
```

### 2. Install the systemd service

```bash
# Copy service file (requires sudo)
sudo cp deploy/conduit.service /etc/systemd/system/

# Reload systemd
sudo systemctl daemon-reload

# Enable on boot
sudo systemctl enable conduit

# Start it
sudo systemctl start conduit
```

### 3. Check status

```bash
sudo systemctl status conduit
journalctl -u conduit -f  # Follow logs
```

### 4. Nightly maintenance (optional)

`conduit-maintenance.timer` runs `conduit maintenance run` (prune automated
sessions, repair the search index, optimize the database, then the
housekeeping tasks that are due, and scheduled backups when
`maintenance.backups.dir` is set) every night at 03:30 (with up to 15
minutes' random delay). The gateway can also run the Phase A and
report-first housekeeping tasks itself (`maintenance.scheduler.enabled`,
docs/housekeeping.md), and always runs its own surface and image sweeps;
session cleanup, VACUUM and scheduled backups run only from this timer. Both take the same lease in gateway.db, so they
never overlap: the timer's run records that it is waiting, the gateway's
scheduler stops before its next task, and the timer's run then runs
everything; it gives up (non-zero, nothing run) after `--lease-wait`
(default 15 minutes). The service runs as the gateway's user (`User=conduit`):
keep it that way, so files it opens or writes keep the gateway's ownership.
See DEPLOYMENT.md "Behaviour change of the nightly run".

```bash
sudo cp conduit-maintenance.service conduit-maintenance.timer /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now conduit-maintenance.timer
systemctl list-timers conduit-maintenance.timer
```

Edit the paths in the service file if the gateway is not installed under
`/home/conduit/conduit`.

## Configuration

The service expects:
- **Binary:** `$PROJECT_DIR/bin/conduit` (the unit file says `/home/conduit/conduit`)
- **Config:** `$PROJECT_DIR/config.json`
- **Secrets:** `$PROJECT_DIR/.conduit-secrets.env` (optional `EnvironmentFile`, for API keys)

Edit `config.json` before starting. The service runs as a dedicated service user.

## Management Commands

```bash
sudo systemctl start conduit    # Start
sudo systemctl stop conduit     # Stop (graceful)
sudo systemctl restart conduit  # Restart
sudo systemctl status conduit   # Status
journalctl -u conduit -n 100    # Last 100 log lines
journalctl -u conduit -f        # Follow logs live
```

## Updating

Read [UPGRADING.md](../UPGRADING.md) when coming from a release before
December 2026, and take a cold copy first with
`scripts/pre-upgrade-backup.sh` ([BACKUPS.md](../BACKUPS.md)): database
migrations only go forward.

```bash
cd $PROJECT_DIR
scripts/pre-upgrade-backup.sh
git pull
/usr/local/go/bin/go build -o bin/conduit ./cmd/gateway
sudo systemctl restart conduit
```

## Security Notes

The service uses systemd security hardening:
- `NoNewPrivileges=true` - Can't gain privileges
- `ProtectSystem=strict` - Filesystem mostly read-only
- `ProtectHome=read-only` - Home dirs read-only except explicit paths
- `PrivateTmp=true` - Private /tmp namespace

Write access is limited to `ReadWritePaths=/home/conduit/` (the checkout,
its databases and workspace, and the data directory `~/.conduit`). The unit
also sets `UMask=0077` and `RuntimeDirectory=conduit` (the pidfile in
`/run/conduit`).

## Container

- `compose.yaml`: Docker/Podman Compose with `/data` and `/workspace` volumes, an env file (`conduit.env`, from `conduit.env.example`), the health check, a read-only root and a `maintenance` profile service.
- `podman/`: Podman Quadlet units, so systemd keeps managing the gateway (see `podman/README.md`).
- `kubernetes/`: kustomize base, maintenance CronJob component, example overlay and admin pod (see `kubernetes/README.md`).
- `helm/conduit/`: Helm chart with the same shape as the kustomize base (see `helm/conduit/README.md`).
- `MIGRATION.md`: moving this systemd install into a container, with rollback.

See DEPLOYMENT.md, "Container".
