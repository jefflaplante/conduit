# Conduit top

`conduit top` is htop for a running gateway: the turns in flight and how
fast their models write, the gateway's processes and memory, the models and
the servers behind them, plugins and services. The same figures are on a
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
| `1`–`5`, Tab | Turns, Processes, Models, Plugins, Services |
| arrows, `j` `k`, PgUp PgDn, `g` `G` | move |
| Enter | everything about the row: a turn's steps, a process's command |
| `x` | stop the turn, after a question |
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

## The System page of Aegis

The conduit binary is also a plugin (docs/plugins.md) that draws the page:

```json
{"plugins": {"entries": [{
  "name": "conduit",
  "path": "/opt/conduit/bin/conduit",
  "args": ["top", "plugin"],
  "tiles": ["speed", "gateway", "running", "processes", "models", "services"],
  "page": "System",
  "tick": {"tool": "refresh", "every_seconds": 30}
}]}}
```

`path` is the binary the gateway itself runs. The gateway then tells the
plugin where its control socket is, so two gateways on one machine do not
mix. Run `conduit config accept` after the edit; no restart is needed.

- **Tiles.** Speed, Gateway, Running now, Processes, Models, Services, in
  three columns on a wide screen. A tap on a turn opens it with its steps
  and a Stop button; a swipe stops it. Both ask first.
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
- The control socket answers the ops `top.snapshot` and `top.stop`.

## Cost

A gateway nobody watches takes a small sample every 10 s for the history
and measures its model calls. A watcher at one reading a second costs about
0.1% of a core, and each redraw of a tile starts the binary once, about
25 ms of CPU.
