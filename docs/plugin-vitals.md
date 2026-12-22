# The vitals plugin: health figures on a home page, and for the agent on your terms

[vitals](https://github.com/jefflaplante/vitals) keeps the health figures
your iPhone uploads (activity, heart, sleep, workouts, body, vitals) and
your lab results in one SQLite file on the gateway's machine. It speaks the Conduit plugin protocol
([plugins.md](plugins.md)) through `vitals conduit`, and uses three things
the gateway offers a plugin:

- **Ingest.** The phone posts batches to `POST /api/plugins/vitals/ingest`
  and the gateway hands each to the plugin. No agent turn, no model call.
- **Private data.** The store lives in a directory the agent's file tools
  and shell are refused, and that backups leave out unless asked. The
  entry below asks: lab results are kept nowhere else.
- **Home tiles.** Ten views on a home page named Health, drawn by the
  plugin from the store. No model is involved in drawing a tile or in a
  tap on one.

The agent gets read tools too, inside levels the owner sets per category.
Every category starts at off. This page covers vitals v0.1.0 with Conduit
v0.35.0 or later, and Aegis 0.20.0 on the iPhone.

## Install

1. Build vitals (Go 1.25 or later) into a directory only you can write:

   ```sh
   mkdir -p ~/.local/bin
   GOBIN=~/.local/bin go install github.com/jefflaplante/vitals@latest
   chmod 755 ~/.local/bin/vitals
   ```

2. Add the entry to the gateway's config:

   ```json
   "plugins": {
     "entries": [
       {
         "name": "vitals",
         "path": "~/.local/bin/vitals",
         "page": "Health",
         "tiles": ["today", "sleep", "heart", "activity", "workouts", "body", "vitals", "labs", "trends", "sync"],
         "ingest": { "tool": "ingest" },
         "private_data": true,
         "backup": true,
         "tick": { "tool": "prune", "every_seconds": 3600 },
         "env": {
           "VITALS_INTERACTIVE": "1",
           "VITALS_SCENE": "2",
           "VITALS_AGENT_NAME": "Robin"
         }
       }
     ]
   }
   ```

   | Setting | Why |
   |---|---|
   | `page`, `tiles` | The ten tiles, in this order, on a home page named Health. An entry may list at most 16. |
   | `ingest` | Lets the owner's devices upload (see Uploads). Without it the endpoint answers 404 and the phone says the gateway takes no health uploads. |
   | `private_data` | Gives the plugin `<data_dir>/plugin-data/vitals` (mode 0700) as `CONDUIT_PLUGIN_DATA`, where it keeps `vitals.db`. |
   | `backup` | Keeps `plugin-data/vitals` in Conduit's backups. The phone can send its figures again; a lab result typed in or read from a photo exists only here. The archive then holds the health figures in the clear. |
   | `tick` | Has the gateway call `prune` every hour, so the 400-day limit on hourly figures, sleep stages and the access log is kept even when nothing uploads. `prune` is the one tool vitals lets the timer call. |
   | `VITALS_INTERACTIVE=1` | Says this gateway marks the turns a person is in (`"interactive": true` in a call's context), so vitals can tell an unattended read from an attended one. Without it the "unattended reads" switch has no effect, and the Sync and privacy tile says so. |
   | `VITALS_SCENE=2` | Draws with the health nodes: rings, sleep stages on lanes, the heart rate range, reference lines. A client that does not declare `surface.health.v1` is sent gauges, key and value pairs and line charts in their place ([rich-client.md](rich-client.md)). |
   | `VITALS_AGENT_NAME` | What the Sync and privacy tile calls the agent. Default "The agent". |

3. Check it, approve the config and restart:

   ```sh
   conduit plugins list                  # vitals  loaded  …  24  today,sleep,…,sync
   conduit plugins describe vitals       # tools, views and the agent's guide
   conduit plugins call vitals status    # what the store holds, no figures
   conduit config accept
   conduit restart
   ```

4. On the iPhone, in Aegis: Config > Health sync. Switch it on, choose the
   categories and how much history to send. The phone needs an owner
   token; a member or automation token is refused.

To see the page before any phone is involved, fill a store with invented
figures: `CONDUIT_PLUGIN_DATA=<data_dir>/plugin-data/vitals vitals demo --days 120`.

## Uploads

The phone posts version 1 batches (hourly and daily figures, rings, sleep
spans, workouts, single readings, deletions; the format is in vitals'
README) with its gateway token. The gateway calls `ingest` once per body
with origin `device`, and answers with what the plugin answered: which
categories it takes, the store's id, and a wipe counter per category.

- A body is at most 1 MiB unless `ingest.max_bytes` says otherwise (4 MiB
  at most). The phone cuts its batches to fit.
- Every record is an upsert, so a batch sent twice changes nothing. The
  gateway never repeats a call; the phone sends again when it got no
  answer.
- The gateway logs the plugin, the client's name, the size and the
  outcome of an upload. Never a value from it.
- Uploads are counted in `conduit_plugin_ingest_total` and
  `conduit_plugin_ingest_bytes_total`.

Health on the iPhone stays the source of truth. Wipe a category on the
Sync and privacy tile, and the phone sends that history again. Lab results
are the exception: those typed in or read from a photo exist only in this
store. "Delete server copy" leaves them; deleting the Labs category, or the
directory, does not.

## Home tiles

| View | Shows |
|---|---|
| `today` | The three rings against their goals, steps and distance, and when the figures are from |
| `sleep` | Last night: time asleep, the stages on lanes from bed to wake, the recent nights against their average |
| `heart` | Resting heart rate against its 30-day average, the day's range by hour, variability, VO2 max |
| `activity` | Steps by day against their average over 7, 30 or 90 days (three buttons), with active energy, exercise minutes, stand hours and days at goal |
| `workouts` | The latest workouts; a row opens to its figures |
| `body` | Weight over the range with its change, body fat, and when you last weighed |
| `vitals` | Blood oxygen, respiratory rate, wrist temperature asleep, and blood pressure when any was recorded |
| `labs` | Lab reports the agent read that wait for your check, results outside the lab's range, then vitamin D, B12 and ferritin. A row opens one test over time against the lab's range, with Explain and Add result |
| `trends` | Which way the slow figures are moving. Direction only, not good or bad |
| `sync` | What has arrived per category and when; per category whether it is kept and what the agent may read; the unattended switch; the agent's last five reads; wipe |

A tile is drawn when the gateway starts, right after an upload or a tap
that changed it, and every 5 minutes. A category that has sent nothing
while others have says where to allow it on the phone.

## What the agent gets

24 tools named `vitals_<tool>`, and a guide in its prompt. The plugin
decides what each caller may do, from the origin the gateway reports:

| Tool | Agent | Your tap | CLI | Phone | Timer |
|---|---|---|---|---|---|
| `status` (what exists, no figures) | yes | yes | yes | yes | yes |
| `summary`, `trend`, `nights`, `workouts` | level summary | yes | yes | no | no |
| `detail` | level detail | yes | yes | no | no |
| `metrics` (which series there are, no figures) | yes | yes | yes | yes | no |
| `series` | level summary | yes | yes | yes | no |
| `labs_latest`, `labs_history` | level summary | yes | yes | yes | no |
| `labs_get` (whole reports) | level detail | yes | yes | yes | no |
| `labs_put` (add a report) | yes, unconfirmed | yes | yes | yes | no |
| `labs_add`, `labs_confirm`, `labs_delete` | no | yes | yes | yes | no |
| `category_set`, `access_set`, `unattended_set`, `range_set`, `units_set`, `wipe` | no | yes | yes | no | no |
| `ingest` | no | no | yes | yes | no |
| `prune` | no | no | yes | no | yes |

- **Levels**, per category: off, summary (daily figures, nights,
  workouts, single lab tests) or detail (hourly rows, sleep stages, single
  readings, whole lab reports). Set
  on the Sync and privacy tile, or with `conduit plugins call vitals
  access_set '{"category":"sleep","level":"summary"}'`.
- **Unattended reads.** A briefing, a scheduled turn, a heartbeat or a
  wake follows the levels unless the owner switches unattended reads off;
  then only a turn a person is in may read. This rests on the gateway's
  `interactive` mark and on `VITALS_INTERACTIVE=1`.
- **The access log.** Every read by the agent is recorded, allowed or
  refused: when, which tool, which category, which range, and whether a
  person was in the turn. Never a figure.
- A refusal tells the agent the setting is the owner's and final.

What the agent reads goes to the model provider like the rest of the
conversation. The levels are the control for that; the private directory
is what keeps the agent from reading the file around them.

## Policy

The write tools and the upload are the policy classes
`plugin.vitals.<tool>` in `tool_policy`, allowed by default:

```json
"tool_policy": {
  "classes": {
    "plugin.vitals.wipe": "deny"
  }
}
```

- **Taps are enforced.** Anything but `allow` refuses the tap with
  `not_allowed`: `ask` too, since nobody is there to answer a tap. The
  classes a tile's buttons use are `category_set`, `access_set`,
  `unattended_set`, `range_set`, `wipe`, `labs_add`, `labs_confirm` and
  `labs_delete`.
- **Uploads are enforced the same way**, as `plugin.vitals.ingest` from
  the non-interactive origin `device`. Nothing can approve an upload.
- **The timer is not judged.** The `tick` is the owner's own line in the
  config.
- **The agent's calls are recorded, not blocked**, as for every tool. What
  keeps a figure from the agent is the plugin's own levels, not this
  table.

## Private data and backups

`<data_dir>/plugin-data` is a denied tree for the agent's file tools
whatever `allowed_paths` says, and Bash refuses a command that names it.
`conduit backup create` and the scheduled backup leave it out. Add
`"backup": true` to the entry to keep `plugin-data/vitals` in both
(`vitals.db` as a consistent snapshot), or pass `--include-plugin-data`
for one archive with every plugin's directory; such an archive then holds
the health figures in the clear. The file is not encrypted: use disk encryption on
the machine. None of this hides the file from the owner or from another
program running as the gateway's user.

## Troubleshooting

| Symptom | Cause |
|---|---|
| `… is writable by group or others` | `chmod 755` the binary (and keep its directory yours) |
| The phone says the gateway takes no health uploads | The entry has no `ingest`, the plugin did not load, or the gateway is older than v0.35.0 |
| The phone says its token may not upload | It is not an owner token, or `tool_policy` does not allow `plugin.vitals.ingest` |
| A tile's button answers `not_allowed` | `tool_policy` does not allow that tool from a tap |
| The Sync and privacy tile says the unattended switch has no effect | `VITALS_INTERACTIVE` is not set in the entry's `env` |
| Tiles show gauges and plain rows instead of rings and lanes | `VITALS_SCENE` is not `2`, or the client does not declare `surface.health.v1` |
| A category shows "has sent nothing" | It was not allowed on the phone: Settings > Health > Data Access & Devices > Aegis |
