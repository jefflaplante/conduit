# Conduit on Kubernetes

A kustomize base (no Helm chart) for one gateway pod:

| Path | What |
|---|---|
| `base/` | Namespace-scoped StatefulSet (1 replica), Service, ServiceAccount (no API token), ConfigMap from `base/conduit.json` |
| `components/maintenance/` | Optional nightly `conduit maintenance run` CronJob |
| `overlays/example/` | Pins the image variant, time zone, storage class, own config, enables maintenance |
| `examples/` | Not applied by kustomize: admin pod, Ingress, NetworkPolicy, Secret placeholder |

## Install

```bash
kubectl create namespace conduit
cp deploy/conduit.env.example conduit.env        # ANTHROPIC_API_KEY=...
kubectl -n conduit create secret generic conduit-env --from-env-file=conduit.env
kubectl apply -k deploy/kubernetes/base           # or your copy of overlays/example
kubectl -n conduit rollout status statefulset/conduit
kubectl -n conduit port-forward svc/conduit 18789:18789 &
curl -fsS http://localhost:18789/health
kubectl -n conduit exec conduit-0 -- conduit token create --client-name my-client --role owner
```

The pod waits for the `conduit-env` Secret. Every key in it becomes an
environment variable that the config's `${VAR}` placeholders expand (braced
form only, see `reference/guides/ENV_AND_SECRETS.md`). Keep real values out of
manifests; `examples/secret.example.yaml` only shows the shape.

CLI commands run with `kubectl exec` use the gateway's config without
`--config`: the image sets `CONDUIT_CONFIG=/etc/conduit/config.json`.

Keep your real config and overlay outside this public repository (a private
repo or a directory next to it): copy `overlays/example/`, point `resources`
at this base (a path or a `github.com/jefflaplante/conduit//deploy/kubernetes/base?ref=<tag>` URL),
and edit its `conduit.json` (named so because `config.json` is gitignored here; the ConfigMap key stays `config.json`).

## One replica, no overlap

`gateway.db`, `brain.db` and the search DB are SQLite files. The StatefulSet
has `replicas: 1` and the default `RollingUpdate`, which deletes the old pod
before creating the new one, so two gateways never open the files at once.
Never scale it up; a second gateway would also run every scheduled job and
poll Telegram twice. An update or restart is a short outage (drain up to 27 s,
then start-up); clients reconnect.

`terminationGracePeriodSeconds: 30` covers the gateway's drain: on SIGTERM it
finishes in-flight turns for up to 15 s, stops subsystems for up to 10 s, and
force-exits at 27 s. Keep the grace period above 27 s.

## Storage

Two `ReadWriteOnce` claims from `volumeClaimTemplates`: `data-conduit-0`
(`/data`) and `workspace-conduit-0` (`/workspace`), 5 GiB each, retained when
the StatefulSet is deleted or scaled to 0.

Use block storage (local-path, Longhorn, Ceph RBD, a cloud disk). Do not use
NFS, SMB or CephFS: SQLite's WAL mode needs shared memory and POSIX locks that
network file systems do not provide reliably, and a corrupted `gateway.db` is
the likely result. `fsGroup: 1000` makes the volumes writable by the
container's uid 1000.

## Security context

Non-root uid/gid 1000, all capabilities dropped, no privilege escalation,
seccomp `RuntimeDefault`, read-only root filesystem with `emptyDir` volumes for
`/tmp` (part of the tool sandbox) and `$HOME` (`/home/conduit`, where the
agent's own commands put ssh `known_hosts` or git config; lost on restart:
point `remote_ssh.pool.known_hosts_file` at `/data/ssh/known_hosts` to keep
it). The ServiceAccount token is not mounted and service links are off
(`enableServiceLinks: false`; a Service named `conduit` would otherwise inject
`CONDUIT_*` variables).

The image runs `tini` as PID 1: it forwards SIGTERM to the gateway and reaps
orphaned processes started by the Bash tool or skills.

## Changing the config

The gateway only starts with a config its owner approved (`conduit config
accept`, see `.claude/CLAUDE.md`). The approved snapshot and its hash live on
the data volume in `/data/config/`, because `/etc/conduit` is a read-only
ConfigMap mount. The ConfigMap has no name hash, so a config change is not
rolled out by itself:

```bash
kubectl apply -k <your overlay>
# Wait until the pod sees the new file (kubelet sync, up to about a minute):
kubectl -n conduit exec conduit-0 -- cat /etc/conduit/config.json | head
kubectl -n conduit exec -it conduit-0 -- conduit config accept   # shows the diff, type yes
kubectl -n conduit rollout restart statefulset/conduit
```

`config accept` refuses to run from the agent's own tools (the Bash tool sets
`CONDUIT_TOOL_SHELL`, and its parent process is the gateway), so the agent
cannot approve its own change; `kubectl exec` is not a child of the gateway.

If the pod restarted with an unapproved config it crash-loops with
`... is not the approved config`, listing the changed keys. Approve it from the
admin pod (`examples/admin-pod.yaml`): scale the StatefulSet to 0, start the
admin pod, `kubectl exec -it conduit-admin -- conduit config accept`, delete
it, scale back to 1.

The image's built-in default config is only for a first look: if a new image
changes it, the approval check stops the gateway after the upgrade. Mount your
own (this base always does, from `base/conduit.json`).

## Ports

| Port | Listener | Exposed by default |
|---|---|---|
| 18789 | HTTP + WebSocket API, `/health` | yes (`http`) |
| 18790 | HTTPS listener, config `tls` | commented in `service.yaml` and `statefulset.yaml` |
| 18791 (loopback) | MCP server for a local Claude Code (`claude_code.mcp_port`) | no: binds 127.0.0.1 inside the pod |
| 2222 | SSH/TUI server, config `ssh` (`listen_addr`) | commented |

With `tls.enabled` (and not `tls.keep_plain`), or `tailnet.only`, the plain
listener binds 127.0.0.1 only, so HTTP probes from the kubelet fail. Then
probe the HTTPS port (`httpGet: {scheme: HTTPS, port: https, path: /health}`;
the kubelet does not verify certificates) or use an exec probe
(`["wget", "-q", "--spider", "http://localhost:18789/health"]`). The gateway
refuses a config in which two enabled listeners share a port (DEPLOYMENT.md,
"Ports"); the MCP default moved from 18790 to 18791 for that reason.

## Ingress and WebSockets

`examples/ingress.yaml` (ingress-nginx) terminates TLS and forwards to the
`http` port. WebSocket upgrades need nothing special, but streamed turns run
for minutes: raise `proxy-read-timeout`/`proxy-send-timeout` above the 60 s
default. Rich clients that pin the gateway's own certificate need the
gateway's HTTPS listener end to end (TLS passthrough, or a `LoadBalancer`
Service on 18790), not a terminating Ingress.

## Maintenance

The gateway runs the non-destructive housekeeping tasks itself when
`maintenance.scheduler.enabled` is set in its config (docs/housekeeping.md).
Session cleanup and VACUUM run only from `conduit maintenance run`. Options:

1. `components/maintenance`: a CronJob at 03:30 (`timeZone`, Kubernetes 1.27+)
   that mounts `data-conduit-0` while the gateway runs, as the systemd timer
   does. A ReadWriteOnce volume can only be mounted on one node, so the job
   has required pod affinity to the gateway pod's node. It does not work with
   `ReadWriteOncePod` or storage that attaches to one pod only; the job then
   stays Pending.
2. From any scheduler with cluster access:
   `kubectl -n conduit exec conduit-0 -- conduit maintenance run`.

Both take the same lease in gateway.db as the in-process scheduler: the job
records that it is waiting, the scheduler stops before its next task, and
the job runs; it fails (nothing run) only if it cannot get the lease within
`--lease-wait` (default 15 minutes). The job runs as the gateway's uid. `kubectl -n conduit exec conduit-0 -- conduit maintenance report`
shows sizes, last runs and warnings.

## Backup and restore

`conduit backup create` archives everything needed to restore the gateway:
consistent snapshots of the databases, the config and its approved snapshot,
`/workspace` and `/data` (token-signing key, `auth.json`, `tls/`, `config/`,
`media/`, `tailnet/`, ...), safely while the pod runs. It leaves out logs,
the pidfile and the derived search/vector indexes (DEPLOYMENT.md, "Backup and
Restore"). The archive contains credentials and is created 0600:

```bash
umask 077   # the local copy is created owner-only
kubectl -n conduit exec conduit-0 -- conduit backup create -o /data/backup.tar.gz
kubectl -n conduit cp conduit-0:/data/backup.tar.gz ./conduit-backup.tar.gz
kubectl -n conduit exec conduit-0 -- rm /data/backup.tar.gz
```

CSI volume snapshots of both claims are an alternative. Restore with the
gateway scaled to 0, from the admin pod (`kubectl cp` the archive in, then
`conduit backup restore <archive>`); `backup restore` refuses while a gateway
answers.

## AI provider authentication

- API key: `ANTHROPIC_API_KEY` in the Secret. Nothing interactive.
- OAuth (`conduit auth login`): the token is stored in `/data/auth.json` and
  refreshed by the gateway. The login waits for a browser redirect to
  `http://localhost:<port>/callback` inside the pod; `kubectl port-forward`
  reaches the pod's loopback:

  ```bash
  kubectl -n conduit port-forward pod/conduit-0 8085:8085 &
  kubectl -n conduit exec -it conduit-0 -- conduit auth login --no-browser --port 8085
  # open the printed URL in a browser on the machine running port-forward
  ```

  Or log in on a workstation with `CONDUIT_DATA_DIR=$(mktemp -d)` and copy the
  resulting `auth.json` to `/data/auth.json` (`kubectl cp`, mode 0600).

## Image variants and tools

`:latest` is the core image (busybox shell only). `:full`, `:sre`, `:iot` add
optional tools by build tag; `:toolbox` is `full` plus bash, git, ssh, curl,
jq, python3 and similar, for skills and SRE work through the Bash tool. All
are amd64 and arm64.

- K8s tool (`with_k8s`): needs an API token and RBAC. Set
  `automountServiceAccountToken: true` in an overlay and bind the
  `conduit` ServiceAccount to a narrowly scoped Role; nothing is granted here.
- Tailnet (`with_tailnet`, in `full`/`toolbox`): embedded userspace Tailscale,
  no `NET_ADMIN` or TUN device needed. Its node state is in `/data/tailnet`
  (keep it; losing it registers a new node). With `tailnet.only` switch the
  probes to exec (above).
- Outbound: AI providers, Telegram (long polling, no inbound port), MQTT
  brokers and Home Assistant are all outbound connections; a NetworkPolicy
  that restricts egress must allow them.
- `system`-type scheduler jobs install crontab entries; there is no cron
  daemon in the image, so use Go-type jobs or a CronJob.
