# Testing a branch in a sandbox install

A sandbox is a second, throwaway Conduit install on the same machine as
your real one: its own binary, config, data directory, database, pidfile,
token secret, workspace and port. You run a branch in it against real model
providers and real clients without touching the running gateway, its data
or its channels.

`scripts/sandbox/new-sandbox.sh` builds one in a minute. This page says what
it does, how to use the result, and the rules that keep it apart from the
real install.

## Rules

- **Never point the sandbox at the real install's files.** Not its config,
  data directory, database, workspace or pidfile. The script writes every
  path into the sandbox's own config, and `sb` clears `CONDUIT_CONFIG`,
  `CONDUIT_HOME`, `CONDUIT_WORKSPACE`, `CONDUIT_DB_PATH`, `CONDUIT_ENV_FILE`,
  `CONDUIT_MCP_TOKEN`, `CONDUIT_TOKEN_SECRET`, `CONDUIT_RECALL_EVENTS` and
  `RUNTIME_DIRECTORY` and sets `CONDUIT_DATA_DIR`, so a variable left in
  your shell cannot send it there.
- **Always go through `./sb`, `./start` and `./stop`.** A bare
  `conduit stop` or `conduit restart` looks for a pidfile in several
  places and may find the real gateway's. `sb` always names the sandbox's
  own pidfile.
- **No channels.** The sandbox has no Telegram (or other) channel, so it
  can never answer in a real chat. Talk to it over HTTP or WebSocket.
- **Copy keys, nothing else.** Only the provider credentials the sandbox's
  config references are copied, into `.secrets` (mode 0600). Never copy the
  real config with literal keys, the real database, or tokens.
- **Keep it out of git.** Put the sandbox outside every repository; nothing
  in it belongs in a commit.

## Make one

From the Conduit checkout of the branch you want to test:

```sh
scripts/sandbox/new-sandbox.sh --dir ~/conduit-sandbox \
  --port 18990 \
  --ai-from /path/to/live/config.json \
  --secrets /path/to/live/.secrets
```

| Option | Default | Meaning |
|---|---|---|
| `--dir` | required | The new sandbox. Must not exist, or be empty. |
| `--port` | 18990 | The sandbox's port. Refused when something already answers there. |
| `--ai-from` | none | Copy the `ai` section (providers, aliases, routing) and `timezone` from this config. Read only. Every credential in it must be a `${VAR}` reference, or the script stops. Without it, one Anthropic provider using `${ANTHROPIC_API_KEY}`. |
| `--secrets` | none | `KEY=VALUE` files (`export KEY=...` works too) to copy the referenced variables from. Repeat for several files; the last one wins. |
| `--key` | none | Copy this variable too, though the `ai` section does not name it. Repeatable. |
| `--tools` | `Read,Glob,Find,Context,SessionStatus,Gateway,Widget` | `tools.enabled_tools`. No Bash or Write by default. |
| `--plugin-entry` | none | One `plugins.entries` element as JSON. Repeatable. |
| `--token-days` | 7 | Lifetime of the owner token. |

The script:

1. Creates `DIR` (0700) with `bin/`, `data/`, `workspace/` and `logs/`.
2. Builds `bin/conduit` from the checkout (`go build ./cmd/gateway`).
3. Copies `configs/workspace-templates/*.md` into `workspace/`.
4. Writes `.secrets` with only the referenced variables, and lists any it
   could not find. Values are never printed.
5. Writes `config.json`:
   - the port, data dir, database and workspace inside `DIR`;
   - the copied `ai` section;
   - `surface.enabled` on, for rich-client tests;
   - channels, skills, brain, vector, MQTT, home, cameras, tailnet, SSH and
     TLS off;
   - the plugin entries.
6. Writes the helpers `sb`, `start`, `stop`, `ask` and a `README.md`.
7. Approves the config (`sb config accept --yes`) and creates an owner
   token in `data/owner.token` (`sb token create --role owner`).

It never starts the gateway, nor reads or signals any other install.

## Use it

```sh
cd ~/conduit-sandbox
./start                         # background; logs in logs/server.log
./ask "What can you do?"        # one turn through /api/test/message
./sb plugins list               # any CLI command, against this install
./sb tools list
./stop
```

`./ask "message" user-id` gives each test its own session (default
`sandbox-test`). The reply is JSON; `jq -r .response` prints the text.

**Status and logs.** `curl -s -H "Authorization: Bearer $(cat data/owner.token)" localhost:18990/api/status | jq`
shows every health check. The policy decision log is
`data/logs/policy-decisions.jsonl`.

**Change the config.** Edit `config.json`, then `./sb config accept --yes`
and `./stop; ./start`. The gateway refuses to start on an unapproved config.

**Test new code.** Rebuild the binary, then restart:

```sh
go build -o ~/conduit-sandbox/bin/conduit ./cmd/gateway
~/conduit-sandbox/stop; ~/conduit-sandbox/start
```

**Rich-client home screen.** `scripts/sandbox/ws-home.py` connects the way
a rich client's home screen does (`surface.v1`, `surface.home.v1`,
`surface.home.pages.v1`, `surface.list.v1`, `surface.list.v2`,
`surface.health.v1`). It needs
`pip install websocket-client`.

```sh
scripts/sandbox/ws-home.py --dir ~/conduit-sandbox tiles          # plugin tiles, their page, rows and buttons
scripts/sandbox/ws-home.py --dir ~/conduit-sandbox tiles --all    # every tile
scripts/sandbox/ws-home.py --dir ~/conduit-sandbox --v1 tiles     # as a client without surface.list.v2
scripts/sandbox/ws-home.py --dir ~/conduit-sandbox tiles --nodes   # the node types each tile is made of
scripts/sandbox/ws-home.py --dir ~/conduit-sandbox --no-health tiles --nodes  # as a client without surface.health.v1
scripts/sandbox/ws-home.py --dir ~/conduit-sandbox swipe plugin.bujo.today 49c86e4d done
scripts/sandbox/ws-home.py --dir ~/conduit-sandbox swipe plugin.bujo.today 49c86e4d later --option 0
scripts/sandbox/ws-home.py --dir ~/conduit-sandbox swipe plugin.bujo.stale 49c86e4d rewrite --text "the task, written again"
scripts/sandbox/ws-home.py --dir ~/conduit-sandbox compose plugin.bujo.today ". call Acme"
scripts/sandbox/ws-home.py --dir ~/conduit-sandbox button plugin.bujo.trackers trk.walk-rex.2026-01-01
scripts/sandbox/ws-home.py --dir ~/conduit-sandbox --media tiles --nodes      # as a client with surface.media.v1 and surface.sheet.v1
scripts/sandbox/ws-home.py --dir ~/conduit-sandbox slider plugin.acme.now vol-kitchen 41
```

`swipe` sends one row action on the list that holds the row, `compose`
one typed line to the tile's compose line, `button` one tap on an action
node and `slider` one value a slider was let go at. Each prints the result (or the `surface_ack` or error of a button),
the row's `item.state` ops and the tile's redraw.

None of these needs a model. The gateway does not start without some value
for the provider key, so a sandbox made only for gestures can hold a
placeholder in its own `.secrets`; turns then fail and taps still work.

**Remove it.** Run `./stop`, then delete the directory. Nothing outside it
was created.

## Example: testing a plugin

To test the bujo plugin ([plugin-bujo.md](plugin-bujo.md)) with its own
journal:

```sh
mkdir -p ~/conduit-sandbox-bin && chmod 755 ~/conduit-sandbox-bin
GOBIN=~/conduit-sandbox-bin go install github.com/jefflaplante/bujo@latest
# or, from a bujo checkout of the branch under test: go build -o ~/conduit-sandbox-bin/bujo .
~/conduit-sandbox-bin/bujo init --dir ~/conduit-sandbox-journal

scripts/sandbox/new-sandbox.sh --dir ~/conduit-sandbox \
  --ai-from /path/to/live/config.json --secrets /path/to/live/.secrets \
  --plugin-entry '{"name":"bujo","path":"'"$HOME"'/conduit-sandbox-bin/bujo",
                   "env":{"BUJO_DIR":"'"$HOME"'/conduit-sandbox-journal"},
                   "tiles":["ritual","today","month","future","migration","trackers","collections","stale"],
                   "page":"Journal"}'
~/conduit-sandbox/start
~/conduit-sandbox/sb plugins list
~/conduit-sandbox/ask "Add a task for today: Water plants"
scripts/sandbox/ws-home.py --dir ~/conduit-sandbox tiles
```

Put the plugin binary in a directory only you can write. The gateway
refuses a binary that group or others can write, and checks it on every
run.

Things worth checking on a plugin branch:

- **Load.** `sb plugins list` and the `plugins` check in `/api/status`.
  An entry with a missing path should report "not loaded" and leave the
  gateway running.
- **Tools.** Ask for something each tool does. In `/debug/prompt`, the
  Plugins section should show the manifest's guide.
- **Parallel writes.** Ask for several adds in one message. Every one
  should land, with no corrupted file.
- **Untrusted output.** A journal entry that tries to give the agent
  orders should be reported as text and not obeyed.
- **Locked config.** The agent's `update_config` should refuse every
  `plugins` key.
- **Tiles.**
  - A call that changes a view should redraw its tile at once.
  - A swipe should call the tool, hide the row and redraw the tile.
  - A tool policy `deny` for `plugin.<name>.<tool>` should refuse the swipe
    with `not_allowed`.
