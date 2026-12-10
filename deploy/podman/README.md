# Conduit with Podman Quadlet

Quadlet turns `conduit.container` into a generated systemd service, so the
gateway stays managed by systemd (start on boot, `Restart=always`, the
journal) while running from the published image. Requires Podman 4.4 or later.

| File | Where it goes (rootless) | Rootful |
|---|---|---|
| `conduit.container`, `conduit-data.volume`, `conduit-workspace.volume` | `~/.config/containers/systemd/` | `/etc/containers/systemd/` |
| `conduit-maintenance.service`, `../conduit-maintenance.timer` (optional) | `~/.config/systemd/user/` | `/etc/systemd/system/` |
| `conduit.env` (from `../conduit.env.example`, chmod 600) | `~/.config/conduit/` | adjust `EnvironmentFile=` |

## Rootless install

```bash
mkdir -p ~/.config/containers/systemd ~/.config/conduit ~/.config/systemd/user
cp deploy/podman/conduit.container deploy/podman/*.volume ~/.config/containers/systemd/
cp deploy/conduit.env.example ~/.config/conduit/conduit.env && chmod 600 ~/.config/conduit/conduit.env
$EDITOR ~/.config/conduit/conduit.env                # ANTHROPIC_API_KEY=...
loginctl enable-linger "$USER"                       # run without a login session
systemctl --user daemon-reload
systemctl --user start conduit                       # generated from conduit.container
podman healthcheck run conduit && curl -fsS http://localhost:18789/health
journalctl --user -u conduit -f
```

The generated unit cannot be `enable`d; `[Install] WantedBy=default.target`
in the `.container` file starts it at boot. Check the generator's output with
`/usr/libexec/podman/quadlet -dryrun -user` (CI runs it on these files).

CLI commands: `podman exec conduit conduit token list`. The image sets
`CONDUIT_CONFIG`, so no `--config` is needed.

## Your own config

Uncomment the config `Volume=` line. In a rootless container uid 1000 is a
subordinate uid on the host, so the file must be readable by it: keep it
0644 (secrets belong in `conduit.env`), or map your uid with
`UserNS=keep-id:uid=1000,gid=1000`. Add `:Z` on SELinux hosts (Fedora,
RHEL), or the container cannot read it.

After editing the config, approve it before restarting (the gateway refuses
to start with an unapproved config; the approved snapshot is in
`/data/config/` on the volume):

```bash
podman exec -it conduit conduit config accept      # gateway still running: shows the diff
systemctl --user restart conduit
```

If it already restarted and is failing, run the same command in a throwaway
container: `systemctl --user stop conduit`, then
`podman run --rm -it --env-file ~/.config/conduit/conduit.env -v conduit-data:/data -v ~/.config/conduit/config.json:/etc/conduit/config.json:ro,Z ghcr.io/jefflaplante/conduit:latest config accept`.

## Bind mounts instead of named volumes

Named volumes need no ownership work. To keep `/data` in a host directory you
can see and back up directly, use `Volume=%h/conduit/data:/data:Z` with
`UserNS=keep-id:uid=1000,gid=1000` (your uid becomes the container's uid
1000; files stay yours on the host). Without `keep-id`, use `:U` to chown the
directory to the container's subordinate uid.

## Backup

`podman exec conduit conduit backup create -o /data/conduit-backup.tar.gz`
archives the databases (consistent snapshots, safe while it runs), the config,
`/workspace` and `/data` including the token-signing key, OAuth tokens and
private keys; copy it out with `podman cp conduit:/data/conduit-backup.tar.gz .`
(run `umask 077` first so the copy is owner-only) and delete it from the volume. It contains credentials (mode 0600). A plain
copy of a bind-mounted `/data` taken while the gateway runs can catch a
database mid-write. See DEPLOYMENT.md, "Backup and Restore".

## Maintenance

`conduit-maintenance.service` runs `podman exec conduit conduit maintenance
run` in the running container, as the container's user (the gateway's). It
shares the housekeeping lease with the gateway's own scheduler
(`maintenance.scheduler.enabled`): the scheduler yields to it between
tasks; see docs/housekeeping.md. Enable it with the shared timer:

```bash
cp deploy/podman/conduit-maintenance.service deploy/conduit-maintenance.timer ~/.config/systemd/user/
systemctl --user daemon-reload && systemctl --user enable --now conduit-maintenance.timer
```

## Updates

Pull and restart (`podman pull ghcr.io/jefflaplante/conduit:latest &&
systemctl --user restart conduit`), or uncomment `AutoUpdate=registry` and
enable `podman-auto-update.timer`. Pin a variant or a `sha-<commit>` tag in
`Image=` for controlled upgrades.

## Notes

- Ports: 18789 is published on loopback. 18790 (HTTPS listener) and 2222
  (SSH/TUI) are commented out; enable them in the config first. Rootless
  Podman can only publish ports below 1024 if
  `net.ipv4.ip_unprivileged_port_start` allows it.
- `SIGHUP` (`systemctl --user kill -s HUP conduit`) drains and exits; the
  unit's `Restart=always` brings it back.
- The image's `HEALTHCHECK` is repeated in `HealthCmd=`, because images built
  by `podman build` in the default OCI format drop it (the Makefile builds
  with `--format docker`).
