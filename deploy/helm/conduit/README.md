# Conduit Helm chart

The same deployment as the kustomize base in `deploy/kubernetes/base`, as a
chart: one StatefulSet replica, two ReadWriteOnce volumes (`/data`,
`/workspace`), the config mounted read-only at `/etc/conduit/config.json`,
secrets from one Secret as environment variables, and an optional nightly
maintenance CronJob. Any tool that installs charts can use it (`helm`, a
GitOps controller, an infrastructure program with a Helm release resource).

Never run more than one replica: the databases are SQLite files, and two
gateways would also run every scheduled job and poll the Telegram bot twice.
The chart has no replica setting for that reason.

## Install

```bash
kubectl create namespace conduit
kubectl -n conduit create secret generic conduit-env --from-env-file=conduit.env
helm -n conduit install conduit deploy/helm/conduit --set-file config=conduit.json
```

`config` is the text of the gateway config, with every path under `/data` or
`/workspace` (`configs/container/conduit.json` is a starting point). The
chart refuses text that is not a JSON object. Secrets stay `${VAR}`
placeholders in it, with the values in the Secret.

| Value | Default | Meaning |
|---|---|---|
| `config` / `existingConfigMap` | required | the config text, or a ConfigMap you manage with the key `config.json` |
| `env.existingSecret` | `conduit-env` | Secret whose keys become environment variables |
| `env.create`, `env.values` | `false` | let the chart create that Secret (the values are then stored with the release) |
| `image.tag` | chart appVersion | `latest`, `full`, `sre`, `iot`, `toolbox`: the variant with this install's optional tools |
| `mode` | `run` | `load`: same pod and volumes, no gateway (below) |
| `timezone` | `UTC` | `TZ` for quiet hours, cron schedules, log times |
| `persistence.data.size`, `.workspace.size`, `.storageClass` | `5Gi` | block storage only, not NFS/SMB/CephFS |
| `service.type`, `service.port`, `service.https`, `service.ssh` | ClusterIP, 18789 | optional listeners need the matching config section |
| `maintenance.enabled`, `.schedule`, `.timeZone` | `false` | nightly `conduit maintenance run`, pinned to the gateway's node |
| `resources`, `nodeSelector`, `tolerations`, `affinity`, `podAnnotations` | | the usual |

The volume claims are kept when the release is uninstalled.

## Changing the config

A changed config is not rolled out by itself, and the gateway refuses to
start on a config that was not approved. After an upgrade that changes
`config`:

```bash
kubectl -n conduit exec -it conduit-0 -- conduit config accept   # read the diff, type yes
kubectl -n conduit rollout restart statefulset/conduit
```

## Moving an existing install in

Run `conduit migrate check --to container` on the old host first, then follow
`deploy/MIGRATION.md` to stage the data, the workspace, `config.json` and
`conduit.env`. With this chart, steps 5 to 7 become:

```bash
kubectl -n conduit create secret generic conduit-env --from-env-file=$STAGE/conduit.env
# Volumes and pod, but no gateway yet.
helm -n conduit install conduit deploy/helm/conduit --set-file config=$STAGE/config.json --set mode=load
kubectl -n conduit rollout status statefulset/conduit
tar czf - -C $STAGE/data . | kubectl -n conduit exec -i conduit-0 -- tar xzf - -C /data
tar czf - -C $STAGE/workspace . | kubectl -n conduit exec -i conduit-0 -- tar xzf - -C /workspace
kubectl -n conduit exec -it conduit-0 -- conduit config accept
# Start the gateway. The old one must be stopped by now.
helm -n conduit upgrade conduit deploy/helm/conduit --reuse-values --set mode=run
kubectl -n conduit exec conduit-0 -- conduit status
```

`mode=load` is also the way to look inside the volumes with the gateway
stopped (restore a backup, run an offline maintenance task).
