# Conduit top

`conduit top` is htop for a running gateway: the turns in flight and how
fast their models write, the gateway's processes and memory, the models and
the servers behind them, plugins, services and the scheduled jobs. The same figures are on a
page of Aegis (below) and at `GET /api/top`.

```bash
conduit top                 # full screen, a new reading every second
conduit top -i 5s           # slower
conduit top --once          # the first screen as text
conduit top --json          # everything, once, as JSON
conduit top --token T       # over HTTP with an owner token
```

In the terminal chat, `/top` opens the same screen over the conversation;
`q` returns.

It asks the gateway over its control socket (`<pidfile>.sock`), so it must
run as the user the gateway runs as and needs no token. Without a socket it
uses `GET /api/top` with an owner token: `--token`, else `$CONDUIT_TOKEN`,
else the one the TUI saved.

## Keys

| Key | Does |
|---|---|
| `1`–`6`, Tab | Turns, Processes, Models, Plugins, Services, Jobs |
| arrows, `j` `k`, PgUp PgDn, `g` `G` | move |
| Enter | everything about the row: a turn's steps, a process's command |
| `x` | stop the turn (under Jobs, the job's run), after a question |
| `e` `r` `m` `o` `n` `d` | change a job, below |
| `/` | filter |
| `s` | sort by the next column |
| `t` | sub-agents under their parent, or a flat list |
| `p` | hold the screen |
| `?` | help |
| `q` | leave |

## What the numbers mean

- **Tok/s** on a turn is what its running model call writes now. It is
  worked out from the bytes received, marked `~`, until the server says
  itself (oMLX does while a request runs if it has the main key, and like
  most others at the end). The
  figure at the top adds up all running calls.
- **A reply's speed** (Models) is output tokens over the time the model
  spent writing, thinking included. The time before the first token is
  reported on its own. A server that hides its thinking and does not count
  the time gives no speed, not a wrong one.
- **WAIT slot** is a call held back by the provider's `max_concurrent`.
- **CPU** of a process counts one full core as 100%, as top does; the
  host's CPU is a share of all cores.
- **Memory** is resident memory, not the Go heap.
- Host and process figures come from `/proc`, so they are there on Linux
  only. Everything else works elsewhere too.

Model speeds and counts cover the last hour and start again with the
gateway. Nothing is written to disk.

## oMLX

For a provider on this machine or the local network that turns out to be an
oMLX server, the gateway also shows what the server holds in memory. The
provider's ordinary `api_key` is enough for the memory in use and its limit,
the loaded models with their sizes, and how many requests are active and
waiting, those of other clients included.

oMLX opens the rest to its main key only: each request by itself, how far it
has read its prompt, its measured speed while it runs, the time until a model
is unloaded, and memory pressure. If you want those, give the main key in the
same provider entry. It is optional, and it also opens the server's admin
functions, so leave it out unless you need them:

```json
{"name": "studio", "type": "openai", "base_url": "http://192.0.2.10:8000/v1",
 "api_key": "${OMLX_KEY}", "admin_api_key": "${OMLX_MAIN_KEY}"}
```

`admin_api_key` is used for these reads and for nothing else. The server is
asked only while somebody looks.

## Stopping a turn

A stop does what `/stop` does in that chat: the turn ends, its sub-agents
with it, messages queued behind it are dropped, and its pending approvals
close. The part already written is not stored. The gateway stops the turn
only if it is still the one that was named, and logs who asked. The agent
may not stop turns: `conduit top` run from its shell refuses, and the
plugin's `stop_turn` asks for the owner's approval.

## Cron jobs

View `6` lists the gateway's scheduled jobs: running ones first, then by
when they come up next, paused ones last. FAIL counts the failed runs in a
row, and a failing job's row shows its last error.

TYPE tells who starts a job and whether it takes a model:

| Type | Started by | Model |
|---|---|---|
| `model turn` | Conduit's scheduler | every run is a turn of the agent: prompts, reminders, the heartbeat, refreshes of home tiles |
| `built-in` | Conduit's scheduler | none: Conduit's own code, the nightly REM job |
| `cron script` | the system's crontab | none that Conduit runs; what the script itself calls is not known |

`/` filters by type too (`/cron script`), and `--json` has it as `kind`
(`prompt`, `builtin`, `shell`), `scheduler` (`conduit`, `crontab`) and
`uses_model`. A prompt that only starts a script is still a model turn: the
type says what a job uses, not what it needs. Only jobs made through Conduit
are listed, not other lines of the crontab or systemd timers.

These keys work in the list and in a job's details:

| Key | Does |
|---|---|
| `e` | edit: name, schedule, model and prompt in one form |
| `r`, `m` | the same form, at the schedule or the model |
| `o` | pause, or resume; a paused job keeps everything and does not run |
| `n` | run it now, outside its schedule |
| `x` | stop the run in progress; the job comes up again as scheduled |
| `d` | remove the job and its history, after a question |
| `a` | add a job, with the same form |

In the form Tab goes to the next field, Ctrl+S saves, Esc leaves (twice
when something was changed). In the model field the left and right arrows go
through the known names; an empty field is the default model.

### Adding a job

`a` opens an empty form. **Type** (left and right arrows) says what the job is:

- `model turn`: the prompt is what the agent is to do each time.
- `cron script`: a command that becomes a line of the crontab of the user the
  gateway runs as. It takes no model, runs also while the gateway is down,
  and its output goes to no chat. Only the owner can make one here, so it asks
  no approval and passes no Bash policy; the agent's own way, the `Cron` tool,
  keeps both. The command is one line. Cron's PATH is short, so give full
  paths, and cron ends a command at a bare `%`: write `\%` (the form warns).
  Cron knows neither seconds nor single times, so those are refused. A
  machine without a `crontab` command, such as a container, refuses too; that
  a cron daemon is running is not checked.

For a model turn there is more:

- **Send to** is the chat that gets the reply: the left and right arrows go
  through the chats other jobs answer to and the owner's paired ones. With
  nobody chosen the reply goes to no chat, and the job acts only through its
  tools.
- A schedule that is a single time (`in 20 min`, `tomorrow 9:00`) makes a job
  that runs once; everything else repeats.
- Saving twice after a lost answer makes one job, not two.

### Help with the schedule

While the cursor is in the schedule field, of a new job or an old one, the
form shows under it:

- what the text means, or why it is refused;
- each field of the cron expression, its value and what it says, also for a
  schedule in words. The field under the cursor shows what may stand there,
  and a missing or wrong one is named while you type;
- the next five runs, from the gateway, in its time zone;
- what often surprises: with both a day of the month and a weekday set the
  job runs when either fits, and `* 7 * * *` runs every minute of that hour.

Ctrl+N and Ctrl+P go through examples and back to your own text. Ctrl+T
writes the schedule as a cron expression, or back in words. The fields are
minute, hour, day of month, month and weekday; a sixth in front is seconds.
Sunday is 0, not 7.

### Rules

- **Schedules** may be written in words: `every 15 min`, `every 2 hours`,
  `hourly`, `daily 7:30`, `weekdays 7:30`, `mon,thu 18:00`,
  `monthly 1 9:00`, or as a cron expression. A job that runs once takes a
  time: `in 20 min`, `18:30`, `tomorrow 9:00`, `2027-03-04 9:00`. Times are
  in the gateway's zone, or the job's own (`CRON_TZ=`), which words keep.
- **A change keeps the history** and is saved at once. It names the state of
  the job you were looking at, so when the agent or another window has
  changed the job since, it is refused and nothing is overwritten. A
  schedule that never comes up and a model without a provider are refused
  too, with the reason in the form.
- **A stopped run** counts as neither a failure nor a success.

Some jobs belong to something else, and their details say so:

| Job | Can |
|---|---|
| refresh of a home tile | everything but name and prompt; the new schedule becomes the tile's, and removing the job ends the refreshes and leaves the tile |
| the heartbeat from the config (`agent_heartbeat`) | schedule, model, pause, run, stop, remove: until the gateway restarts, when the config sets it again |
| the nightly REM job | name, schedule, pause, run, remove; it is back after a restart while `brain.rem_enabled` is on, so pause it instead |
| a system job (a line in the user's crontab) | name, schedule, pause, remove. The system's cron runs it, so its runs are not known here, and its command, shown without its secrets, cannot be edited here: remove the job and add it anew |

The agent does not get these controls: it keeps its own `Cron` tool with its
approvals. Members' reminders are not listed.

## The System page of Aegis

The conduit binary is also a plugin (docs/plugins.md) that draws the page:

```json
{"plugins": {"entries": [{
  "name": "conduit",
  "path": "/opt/conduit/bin/conduit",
  "args": ["top", "plugin"],
  "tiles": ["speed", "gateway", "running", "processes", "models", "services", "jobs"],
  "page": "System",
  "tick": {"tool": "refresh", "every_seconds": 30}
}]}}
```

`path` is the binary the gateway itself runs. The gateway then tells the
plugin where its control socket is, so two gateways on one machine do not
mix. Run `conduit config accept` after the edit; no restart is needed.

- **Tiles.** Speed, Gateway, Running now, Processes, Models, Services, Jobs, in
  three columns on a wide screen. A tap on a turn opens it with its steps
  and a Stop button; a swipe stops it. Both ask first.
- **Jobs.** A swipe runs a job (or stops its run) or pauses it. A tap opens
  it with buttons to run or stop, pause, change its name, schedule and
  model, edit the prompt, and remove it after a question. A prompt over
  10,000 characters is edited in the terminal only.
- **How fresh.** While turns run and a client is connected, Running now and
  Processes are redrawn every 5 s, the rest every 30 s. While nothing runs,
  a new turn shows within 10 s. With no client connected nothing is drawn.
- **Live numbers.** With home devices on (`home.enabled`), tokens a second,
  CPU and memory move every 2 s between redraws: the gateway offers them as
  read-only sensors, and the tiles name those. Without it the tiles show
  the numbers of the last redraw.

| Sensor | Is |
|---|---|
| `sensor.conduit_tokens_per_second` | output of all running calls |
| `sensor.conduit_turns_running`, `sensor.conduit_turns_waiting` | turns; waiting = queued or without a slot |
| `sensor.conduit_memory` | the gateway's resident memory, MB |
| `sensor.conduit_host_cpu`, `sensor.conduit_host_memory` | percent |

They work in any tile (`source`, docs/rich-client.md). While no connected
client shows one they are read once a minute.

The plugin also gives the agent one read tool, `conduit_status`: the same
picture in a few lines.

## Members

All of this is the owner's. A member's token is refused at `/api/top`. A
member's turn is listed with its state and speed, because it takes a slot
and memory, but its name, request and steps are hidden.

## HTTP and the control socket

- `GET /api/top` (owner token) answers the snapshot (`internal/top`,
  `Snapshot`).
- `POST /api/top/stop` (owner token) takes `{"session", "turn"}` from a
  snapshot and answers `{"stopped", "dropped_queued", "sub_agents"}`, or
  409 when that turn is no longer the one running.
- `POST /api/top/job` (owner token) takes `{"id", "action", "rev"}` with
  action `get`, `run`, `stop`, `pause`, `resume`, `set` or `remove`, and for
  `set` any of `name`, `schedule`, `model`, `prompt`. It answers the job as
  it is then. `rev` comes from the snapshot or `get`; leave it out to act on
  the job whatever its state. 409 = it has changed, or does not run; 410 =
  no such job; 422 = refused, with the reason in `error`. The snapshot's
  `jobs` carry only the start of a prompt.
  Three more actions: `new` answers what a new job starts with (`targets`),
  `check` reads a `schedule` (for the job `id`, or a new job without one) and
  changes nothing (`when`, `upcoming`, `per_day`), and `create` makes a job
  from `kind` (`prompt`, the default, or `shell`; also for `check`), `name`,
  `schedule`, `prompt` (or the command), `model` and `target` under an `id` of 8
  hex digits that you choose; the same request again makes no second job.
- The control socket answers the ops `top.snapshot`, `top.stop` and
  `top.job` (with the same object under `job`).

## Cost

A gateway nobody watches takes a small sample every 10 s for the history
and measures its model calls. A watcher at one reading a second costs about
0.1% of a core, and each redraw of a tile starts the binary once, about
25 ms of CPU.
