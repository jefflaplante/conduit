# Plugins

A plugin is a standalone program that adds tools to the agent. It can be
written in any language; the gateway runs it once per request, passes JSON
in and reads JSON out. Nothing is linked into the gateway, and a plugin
that misbehaves costs one failed tool call.

Code: `internal/plugins` (protocol, runner, tool adapter), `internal/config/plugins.go`
(the `plugins` section), `internal/tools/registry_plugins.go` (registration),
`internal/gateway/gateway_plugins.go` (loading at start), `cmd/gateway/plugins.go`
(`conduit plugins`); home tiles and swipes: `internal/gateway/plugin_tiles.go`,
`internal/gateway/list_actions_plugin.go`, `internal/surface/list_plugin.go`.

## Installing a plugin

1. Put the executable somewhere only you can write, e.g. `~/.local/bin/acme`
   (`chmod 755`; the gateway refuses a file that group or others may write).
2. Add an entry to the config file:

   ```json
   "plugins": {
     "entries": [
       { "name": "acme", "path": "~/.local/bin/acme" }
     ]
   }
   ```

3. Check it: `conduit plugins list` loads every plugin the way the gateway
   does; `conduit plugins describe acme` shows its tools and guide;
   `conduit plugins call acme list` runs one tool.
4. `conduit config accept`. When the plugins section is all that changed
   and the gateway is running, accept asks it to reload its plugins (below),
   so no restart is needed; otherwise restart the gateway. The plugin's
   tools (`acme_list`, `acme_add`, …) are registered and enabled; you do
   not list them in `tools.enabled_tools`.

A plugin that fails to load is logged, reported by the `plugins` check of
`GET /api/status`, and skipped; the gateway starts regardless.

### Reloading plugins

The gateway reads the plugins section and every plugin's manifest when it
starts.

**A new program is taken up by itself.** The gateway looks at every enabled
plugin's executable (the file `path` leads to) every 2 seconds. When the
file was replaced, it reads that plugin's manifest again and puts its tools,
views, guide and timer in use, as a reload does; the other plugins'
manifests are not read again. When the new program's manifest does not load,
what the gateway knew of the plugin stays, the `plugins` check of
`GET /api/status` warns, and the gateway tries again when the file changes
and once a minute. Only the one file is watched: for a script whose code is
in other files, run the reload below.

To have everything read again, after adding, removing or changing an entry:

```sh
conduit plugins reload          # after `conduit config accept`
conduit plugins reload --json
```

Run as the user the gateway runs as, the command needs no token: it asks
over the gateway's control socket, `<pidfile>.sock` beside the pidfile
(`/run/conduit/conduit.pid.sock` under the systemd unit, else
`<data_dir>/conduit.pid.sock`). The socket is mode 0600, is opened only in a
directory no other user may write, and on Linux and macOS the gateway also
checks the caller's user id (SO_PEERCRED / LOCAL_PEERCRED). It takes one
operation, `plugins.reload`; there is nothing else to ask it. The agent's
shell runs as the same user and can ask too, which gives it nothing: the
reload only applies the approved config, as a restart would.

With `--token`, or when no socket of this user is found (another user, an
older gateway, a socket path over 103 bytes), the command posts to
`POST /api/plugins/reload` (no body) with an owner token: `--token`, else
`$CONDUIT_TOKEN`, else the token the TUI saved. Both answer the same.
`conduit config accept` sends the same request itself, the same way, when
every change it approved is in the plugins section (`--no-reload` skips it;
a gateway that is not running loads the plugins when it starts).

- The config file must be the approved one, as at startup. An edited file
  that was not accepted is refused (`409 not_approved`) and nothing
  changes: approval is what lets a plugin in, not who asks for the reload.
- Only the plugins section is taken. Other top-level sections that differ
  from what the gateway runs are named in `restart` and apply at the next
  restart (a `--port` or `--database` flag the gateway was started with
  counts as a difference).
- Every enabled plugin's manifest is read again, in parallel, and the new
  set replaces the old one at once: its tools replace the old plugin tools
  in the agent's tool list, the Plugins prompt section and the MCP list;
  timers start on the new set; tiles of plugins or views no longer
  configured are removed, new tiles are placed and every tile is drawn.
- A call already running on a replaced plugin finishes there. A plugin
  that keeps its name keeps its one-write-at-a-time rule across the swap,
  so a write on the old program and one on the new never overlap. An open
  sheet is drawn by the new plugin of its name from then on.
- One reload runs at a time (`409 busy`); none while the gateway is
  shutting down (`503 draining`).

The answer is `{"loaded", "failed", "disabled", "added", "removed",
"changed", "tools", "rejected", "restart"}`: the plugins that loaded, those
that did not and why, the entries compared by name with the ones running
before, how many plugin tools are registered and which were refused for
their names, and the other sections that wait for a restart. The command
prints it and exits non-zero when a plugin did not load.

### Entry fields

| Field | Default | Meaning |
|-------|---------|---------|
| `name` | required | 1-24 lower-case letters and digits, starting with a letter. Must equal the manifest's `name`. Prefix of every tool name. |
| `path` | required | Absolute path (`~/` allowed) of the executable. |
| `args` | `["conduit"]` | Arguments placed before the protocol verb. `[]` for a program that takes the verb first. |
| `env` | none | Extra environment variables; values expand `${VAR}`. |
| `dir` | the executable's directory | Working directory. |
| `timeout_seconds` | 30 | Bound on one call, at most 300. `manifest` is bounded at 10 s. |
| `tools` | all | Register only these of the plugin's tools. Naming one the plugin does not declare fails the load. |
| `on_demand` | false | Name this plugin's tools in the one tool `Plugin` instead of listing each with its parameters in every request (see What the model is sent). |
| `trusted_output` | false | Skip the untrusted-content envelope around results (see Security). |
| `tiles` | none | Views to show as home tiles, at most 16 (see Home tiles). Each must be a view the manifest declares. |
| `page` | first page | The name of the home page the tiles are put on, in the order of `tiles`. The page is made when it is missing. |
| `home_tiles` | none | Tiles (each listed in `tiles`) that stay on the first page although the entry has a `page`. |
| `household_views` | none | Tiles (each listed in `tiles`) that every household member with a home screen is shown a copy of: buttons are removed, granted devices still work (see Sharing a tile with the household). They show the owner's data. |
| `page_layout` | grid | How clients that lay out tiles arrange the entry's page: `{"kind":"master","side":"leading","ratio":0.6,"hero":"plugin.<name>.<view>"}` (one large tile beside the others) or `{"kind":"columns","widths":[0.5,0.25,0.25]}`. Applied when the gateway makes the page, and at start to a page that has no layout; never over one the agent set. Needs `page`. |
| `ingest` | none | `{"tool": "<tool>", "max_bytes": N}`: lets the owner's devices post data to that tool over HTTP (see Ingest). The tool must be one the entry registers. `max_bytes` bounds one body: 1 MiB when left out, at most 4 MiB. |
| `query` | none | `{"tool": "<tool>", "max_bytes": N}`: lets the owner's devices ask that tool a question over HTTP and get its `data` back (see Query). The tool must be one the entry registers and the manifest declares `effect: "read"`. `max_bytes` bounds one body: 1 MiB when left out, at most 4 MiB. |
| `device_tools` | none | `["<tool>", ...]`, at most 32: more tools the owner's devices may call over HTTP (see Device tools). Each must be one the entry registers and the manifest declares, with `device` among its `origins` when it lists any. A tool that is not listed is not reachable there. |
| `private_data` | false | Give the plugin a directory of its own that the agent cannot read (see Private data). |
| `backup` | false | Keep this plugin's private directory in every backup, `conduit backup create` and the scheduled one (see Private data). Only for an entry with `private_data`; without it the config is refused. |
| `tick` | none | `{"tool": "tick", "every_seconds": 60}`: call this tool of the plugin on a timer, every 30 to 3600 seconds (see A timer). |
| `reads` | none | Other plugins' tools this plugin may be given the answers of, as `"<plugin>.<tool>"`, at most 32 (see Reading another plugin). A need that is not listed is not read. |
| `members` | `"off"` | What household members get of this plugin: nothing, `"shared"` (the tools in `member_tools`, on your one instance and your data) or `"own"` (an instance per member with data of its own; needs `private_data`). See Household members. |
| `member_tools` | none | The tools members may call. Required with `"shared"`; with `"own"` it narrows the entry's tools. |
| `member_tiles` | all `tiles` | With `"own"`: the tiles that go on a member's home screen from their instance. Leave out one that `household_views` shows them already. |
| `member_env` | none | The environment variables of a member's own instance; values expand `${VAR}`. Your `env` never reaches it. |
| `member_args` | `["conduit"]` | The arguments of a member's own instance. Required with `"own"` when the entry has `args`. |
| `member_consent` | false | A member's own instance starts only after that member accepted a notice in their own chat. Set it for food, training and health plugins. |
| `disabled` | false | Keep the entry without loading it. |

## Security model

A plugin runs as the gateway's user with no sandbox. Installing one is the
same decision as installing any program you let the agent run, and it is
the owner's alone:

- **Owner-approved config only.** Plugins come from `plugins.entries`, never
  from a directory scan. `update_config` refuses every `plugins` key, the
  config editor shows them locked and `KeyRisk` flags them, so the agent
  cannot add, change or remove a plugin.
- **The file.** The path must be a regular, executable file that group and
  others cannot write. It is checked before every run, not only at load.
- **No shell, small environment.** The gateway execs the file directly. The
  child's environment holds only `PATH`, `HOME`, `USER`, `LOGNAME`, `LANG`,
  `LC_ALL`, `TZ`, `TMPDIR`, the entry's `env`, and `CONDUIT_PLUGIN=<name>`,
  `CONDUIT_PLUGIN_PROTOCOL=1`, `CONDUIT_TOOL_SHELL=1` (so Conduit's own
  owner-only commands refuse to run from it), and `CONDUIT_PLUGIN_DATA`
  for an entry with `private_data`. API keys and tokens in the gateway's
  environment are not passed on.
- **Bounded.** The child runs in its own process group, killed whole at the
  timeout; stdout is capped at 1 MiB (256 KiB for the manifest), stderr at
  8 KiB, of which the scrubbed tail appears in error messages. An ingest
  call's `data` has the megabyte to itself (see Ingest).
- **Untrusted output.** Results go to the model inside the untrusted-content
  envelope, like web pages and e-mail, unless the entry sets
  `trusted_output`. Set it only when every word the plugin can return was
  written by you.
- **Plugins do not see each other's data** unless both sides and you say
  so: the other plugin shares the tool, this one declares the need, and the
  entry lists it in `reads` (see Reading another plugin). A plugin still runs
  as the gateway's user, so this keeps honest programs in their lanes; it is
  not a wall between two programs of one user.
- **Owner and system only by default.** Household members see and call no
  plugin tool unless the entry's `members` lets them in and you switched
  the plugin on for that member (see Household members). A tile named in
  `household_views` is shown to them as a picture of it: no tool, handle or
  argument goes along (see Sharing a tile with the household). A plugin tool's name may not
  collide with any built-in, optional, skill or member tool (compared
  ignoring case and underscores: `web_search` collides with `WebSearch`);
  a colliding tool is refused and reported.
- **Policy.** A tool the manifest declares `effect: "write"` is the action
  class `plugin.<plugin>.<tool>` in the tool action policy (`tool_policy`).
  The table matches prefixes, so `plugin` or `plugin.acme` can decide for
  every plugin or one plugin. A `read` tool has no action.

## Protocol, version 1

The gateway runs:

```
<path> <args...> manifest
<path> <args...> call <tool>      (request JSON on stdin)
<path> <args...> view <name>      (request JSON on stdin; draws a home tile or a sheet)
```

Each run prints exactly one JSON document on stdout. Exit status 0 means
the document is the answer. A non-zero exit, a timeout or output that is not
the expected JSON is a **protocol failure**: the gateway reports it with the
end of stderr. A **tool failure** (bad arguments, not found, …) is an
ordinary answer with `"ok": false` and exit status 0.

Unknown fields are ignored by the gateway; a plugin should refuse unknown
argument fields so that model typos are reported rather than dropped.

### `manifest`

```json
{
  "protocol": 1,
  "name": "acme",
  "version": "1.2.0",
  "description": "Acme task lists.",
  "guide": "Markdown for the agent's prompt: when to use the tools, id formats, conventions.",
  "tools": [
    {
      "name": "add",
      "description": "Add a task.",
      "input_schema": {"type": "object", "properties": {"text": {"type": "string"}}, "required": ["text"]},
      "effect": "write",
      "changes": ["today"],
      "origins": ["agent", "tap", "cli"]
    },
    {
      "name": "search",
      "description": "Find open tasks matching words.",
      "input_schema": {"type": "object", "properties": {"q": {"type": "string"}}, "required": ["q"]},
      "effect": "read",
      "data_in_message": true
    }
  ],
  "views": [
    {"name": "today", "title": "Today", "description": "Today's open tasks as a list."},
    {"name": "folder", "title": "Folder", "description": "One folder's entries.", "sheet": true}
  ]
}
```

| Field | Rules |
|-------|-------|
| `protocol` | 1 |
| `name` | equals the config entry's `name` |
| `description` | required, ≤ 1024 characters |
| `guide` | optional, ≤ 4000 characters; added to the owner's system prompt under "Plugins", where `description` is used only without one, so begin with what the plugin is |
| `tools` | 1-64; `name` matches `^[a-z][a-z0-9_]{0,31}$` and is unique; `description` required; `input_schema` a JSON Schema with `"type": "object"`, ≤ 16 KiB; `effect` `read` or `write`; `changes` names declared views; `origins` optional, the origins that may call the tool (`agent`, `tap`, `cli`, `device`, `timer`, `plugin`; empty is anyone; an unknown name fails the load); `data_in_message` optional, shows the call's `data` to the model beside `content`; `share` optional, offers a read tool to other plugins; `needs` optional, what the tool reads of other plugins (both: Reading another plugin) |
| `views` | 0-24; `name` like a tool name, `description` required, `title` optional; `sheet: true` marks a view a row opens with arguments (Sheets, below), which is never listed in `tiles`; `personal: true` marks one person's own records, which `household_views` never shares; `needs` as for a tool |
| `sign_in` | optional; names the tool that signs a member in to an outside service from their chat ("Signing in from a chat"). A write tool whose only origin is `cli`, not shared |

Text fields may not contain control characters other than newline and tab.
The registered tool is `<plugin>_<tool>`.

### What the model is sent

Every request to the model carries every tool's name, description and
parameters, and every plugin's guide. That text is read again whenever the
provider's cache is cold, and the more of it there is, the harder the right
tool is to find. So:

- **A tool that lists neither `agent` nor `tap` in its `origins` is not
  sent**, nor offered over MCP: an upload, a timer's round, a step of a merge
  between devices. It stays registered. Give such tools `origins`.
- `"additionalProperties": false` is taken off the schema on the way to the
  model; the plugin still refuses unknown fields itself.
- **The guides share 16,000 characters.** They are put in one after another by
  plugin name and what does not fit is cut, so the last plugins lose theirs.
  The `plugins` check of `GET /api/status` warns when that happens. Say each
  thing once, in the parameter it belongs to when it has one; the guide is
  for choosing between tools and for rules that span them.
- **`"on_demand": true`** in an entry goes further: the plugin's tools are
  named in the description of one tool, `Plugin`, and their parameters are
  left out. The model asks for them (`{"action": "describe", "tools":
  ["acme_add"]}`) and calls through it (`{"action": "call", "tool":
  "acme_add", "args": {…}}`). The guide stays in the prompt. A call is turned
  into one of the named tool before anything else sees it, so the tool
  policy, approvals, the untrusted envelope and what clients show are the
  same as for a listed tool; a call with missing or unknown arguments is not
  made and is answered with the parameters. Chains, the Code tool, taps, MCP
  and household members are not affected. The price is a round trip the first
  time a tool is used in a conversation. The list of tools never changes
  during a conversation, on purpose: adding one later would lose the cached
  prefix. Measure before switching it on (`docs/prompt-eval.md`).

### `call <tool>`

stdin:

```json
{
  "protocol": 1,
  "tool": "add",
  "args": {"text": "Water plants"},
  "context": {"origin": "agent", "principal": "owner", "interactive": true, "attended": true}
}
```

`origin` is `agent` (a model turn), `tap` (a swipe on a row of the
plugin's home tile), `cli` (`conduit plugins call`), `device` (a body
posted to the plugin's ingest endpoint, a question posted to its query
endpoint or a call of one of its device tools, see Ingest, Query and
Device tools) or `timer` (the
entry's `tick`), or `plugin` (the gateway, reading a shared tool for
another plugin, see Reading another plugin). `principal` is `owner` or `system`. A `device` call also
carries `client`, the client name of the token the device posted with.

For origin `agent` the context also carries `"interactive": true` when a
person is in the turn now. It is absent (false) for a scheduled turn, a
heartbeat, a wake, a turn resumed after a restart and the sub-agents of
any of those, and for every other origin. A plugin can use it to refuse
or defer what nobody is there to see: the test is the gateway's own, the
one that decides whether a turn may change the household space.

Every call also carries `attended`, the gateway's judgement of whether a
person is behind it: true for `tap`, `cli` and `device`, false for
`timer`, and for `agent` the same as `interactive`. A gateway from before
the field sends no `attended`; the plugin SDK's `Attended` then decides
from the origin and `interactive`.

A tool that only some callers may run lists them in the manifest's
`origins`: a tool that only the owner's own hand should run (a setting, a
wipe) lists `tap` and `cli`; a tool that takes uploads lists `device` and
`cli`. The gateway refuses a call from any other origin before the plugin
runs, on every path (agent, taps, timer, ingest, query, device tools,
`conduit plugins call`), with an `ok: false` result in the SDK's words. The plugin should
check again itself, since a gateway from before the field runs every
call. An entry's `ingest`, `query` or `device_tools` tool whose `origins`
leave out `device` fails the load.

The agent may still ask for an owner's tool: one whose `origins` leave out
`agent` but list `tap` or `cli`. Its description tells the model that each
call needs the owner's approval. (One that lists neither `agent` nor `tap`
is not offered to the model at all, see What the model is sent.) When the agent calls it, nothing runs: the
gateway freezes the call (tool and arguments) and sends the owner an
approval prompt, as it does for the Home tool's `act`
(internal/tools/approvalgate, approval kind `plugin.call`). The model is
told the call has not run yet. If the owner approves in time, the call runs
once with the arguments they were shown, as the owner's own origin (`tap`
when the tool lists it, else `cli`, with `attended` true), so the plugin's
own origins check lets it through; the owner sees its result. A turn nobody
is in (a heartbeat, cron, a sub-agent, a wake, MCP) cannot ask and is
refused, so the agent never runs such a tool by itself. The prompt shows
at most 1500 characters of the arguments. The approved call therefore
carries `"root_origin": "agent"`, and a tap on the plugin's own tile
`"root_origin": "tap"`. A tool that takes long text should refuse a tap
without the latter when the text does not fit the prompt, or the owner
approves words they never saw. A tap chain step has no `root_origin`, and
neither has any tap from a gateway from before the field. (A live turn
resumed after a restart may still ask; the owner still decides.) A tool that lists
only `device` or `timer` stays refused to the agent.

A tap chain step on a plugin tool whose `origins` leave out `tap` fails the
action for good, like a step the tool policy refuses, instead of running
the chain again.

stdout:

```json
{
  "ok": true,
  "content": "Added `a1b2c3` Water plants.",
  "data": {"id": "a1b2c3"},
  "changed": ["today"]
}
```

| Field | Meaning |
|-------|---------|
| `ok` | false for a tool failure |
| `content` | markdown shown to the model (and to the person, through it) |
| `data` | optional structured result, kept in the tool result's data; shown to the model too (inside the untrusted envelope, within the result budget) when the tool sets `data_in_message` |
| `error` | the reason, when `ok` is false (≤ 2000 characters kept) |
| `changed` | views the call changed: their tiles are redrawn (views the manifest does not declare are ignored) |
| `next_tick_seconds` | optional: when the entry's timer should next fire, counted from this call's return (see A timer); ignored without a `tick` |

### `view <name>`

Prints `{"ok": true, "title": "...", "root": <surface node>}`: a scene for
rich clients in the surface vocabulary (`Canvas describe`), typically a
`list` node, or `{"ok": false, "error": "..."}`. Views are read-only: the
gateway may draw one at any time.

An optional `"span": 2` (1 to 4) is how many columns wide the tile starts
on a wide layout. It applies when the tile is first put on the home
screen; after that the width is the owner's to change.

An optional `"detail": "2 rooms"` is a short line (at most 40 characters,
kept as one line) for the right of the tile's or sheet's header. It
changes like the scene: a draw that gives a new detail rewrites the tile.

An optional `"column": 2` (1 to 4) says which column of a wide page the
tile stacks in, when the page holds only this plugin's tiles and every
one of them names a column: a client with room for that many columns
then draws the page as columns of stacked tiles (a tall tile beside two
short ones) instead of rows. A narrow client, and any page that mixes in
other tiles, ignores it.

Optional size limits keep a tile from reading badly when the window is
wide (rich-client.md, Tile sizes, page layouts and rules):
`"width": "fixed"` keeps the tile at exactly its span of columns instead
of stretching it with its row; `"max_width": 480` and `"max_height": 520`
are the widest and tallest it is drawn, in points (160 and 120 at least,
4000 at most, 0 for none), and a list longer than `max_height` scrolls
inside the tile; `"compact": "hide"` leaves the tile out on a phone-width
board. They are exactly what the view gives on every draw (a draw without
them clears them), cleaned rather than refused: an unknown word is the
default and a number out of range is clamped. Home rules the agent sets
take precedence over them. Clients that do not lay tiles out with these
limits ignore them.

stdin:

```json
{"protocol": 1, "view": "folder", "args": {"name": "gifts"}, "supports": ["surface.sheet.v1", "surface.rich.v1"]}
```

`args` are the opening row's arguments when the view is drawn as a sheet,
and absent for a tile. `supports` names what this gateway can do with the
scene beyond protocol 1 as first written; `surface.sheet.v1` means rows
may carry `sheet` and `input_text`, and `surface.rich.v1` that the scene
may use the additions of Header details, thumbnails and buttons that open
sheets (a gateway that does not list it refuses a scene that has them). `surface.compact.v1` says the gateway takes the compact additions
(rich-client.md, Compact tiles: links, small round buttons with a ring and
a fill, small covers with a badge, rows that wrap, text cut to a few lines,
smaller row thumbnails, a slider's width); a plugin should draw them only
when it is listed, and its older layout otherwise. `surface.bars.v1` says the
gateway takes the bar additions (rich-client.md, Bars and limits); the SDK
leaves them out for a gateway that does not list it. `surface.forms.v1` says
the same of the form additions (A board to write on, and forms). This is still protocol 1: a plugin
written before the request existed never reads stdin and draws as it
always did, and a gateway from before it gives the plugin an empty stdin,
so a plugin that reads the request must draw something sensible without
one (no `sheet` on its rows, since nothing would open them).

## Reading another plugin

A plugin never calls back into the gateway. What it needs of another
plugin it declares, on the tool or the view that needs it, and the gateway
reads it first:

```json
{"name": "coaching", "description": "...", "sheet": true,
 "needs": [{"as": "active", "plugin": "vitals", "tool": "series",
            "args": {"metrics": ["active_kcal"], "days": 30}}]}
```

- `as` names the answer. At most 4 needs per tool or view.
- `args` are fixed, except that a string which is exactly `{{args.<name>}}`
  is replaced by the caller's argument of that name (the sheet's, for a
  view), or left out when there is none. There is no other template.

Three things must agree before anything is read:

1. The other plugin's manifest marks the tool `"share": true`. Only a tool
   with `effect: "read"` may be shared, and one that lists `origins` must
   list `plugin`; the manifest is refused otherwise.
2. The reading plugin declares the need.
3. The owner lists it in the reading plugin's entry: `"reads":
   ["vitals.series"]`. `conduit plugins describe <name>` shows what a plugin
   asks for and what has no consent yet. Like the rest of the section, only
   the owner can change it.

The answers are `peers` in the call's or the view's request, by `as`:

```json
"peers": {
  "active": {"ok": true, "data": {"metrics": []}},
  "sleep": {"ok": false, "code": "not_allowed"}
}
```

| `code` | When |
|---|---|
| `not_allowed` | Not in `reads`, not shared, or the other plugin refused (`ok: false`) |
| `not_found` | No such plugin is loaded, or it has no such tool |
| `timeout` | No answer in 5 seconds |
| `too_large` | More than 256 KiB of `data` |
| `failed` | It exited non-zero or printed something else |

A read that fails never fails the call or the tile: leave that part out,
with a note. Needs are read side by side.

**What the other plugin is told.** The call has origin `plugin`, `via` the
reading plugin's name and `root_origin` the origin of the call it is for
(`view` for a tile or a sheet). `principal`, `interactive` and `attended`
are copied from that call. A plugin that keeps something from the agent
must keep it when `root_origin` is `agent` too, or the agent could read it
through another plugin; the SDK's `AgentGate` does this. A call the owner
approved for the agent has the root `agent`: that is who gets the answer.

**Never chained.** A tool run for another plugin's need gets no `peers` of
its own.

**Kept for 30 seconds.** The same question for the same kind of caller is
answered again without running the plugin, so tiles drawn together ask
once. Any write call on the other plugin drops what was kept. Reads for the
agent are always made afresh, so the other plugin's access log is whole.

Logs name the plugins, the tool, the outcome and the size.
`conduit_plugin_peer_total` counts reads by result.

A gateway from before this ignores `needs` and `share`, but refuses a
manifest that lists the origin `plugin`: upgrade the gateway before the
plugins.

### Figures over time

Plugins with figures over time offer them the same way, in two shared read
tools (the SDK's `series` package makes both):

- `metrics` lists `{id, label, unit, category, weekly}`; `category` is the
  owner's switch the agent needs open.
- `series` takes `{metrics: [ids], from, to, days, grain}` (`day` or `week`,
  at most 400 days) and answers `{metrics: [{id, label, unit, points:
  [{date, value}]}]}`. Dates are the owner's local dates, a week's its
  Monday. A day with nothing recorded is absent, not zero. `day_end` says
  when a plugin's day ends if not at midnight, and `withheld` lists what the
  owner keeps from the caller, with the reason.

When at least one loaded plugin shares `series`, the agent also gets
`SeriesJoin`: up to 8 `{plugin, metric}` pairs in one table by date, and for
each pair the number of dates both have, Pearson's r, and r with one of them
shifted a step (a day, or a week) either way. No r is given under 5 dates.
It calls each plugin as the agent, so each plugin's own access rules hold;
one that fails or withholds is a note under the table. Its output goes in
the untrusted-content envelope, and members never get it.

## A timer

A plugin with work that comes due with nobody asking (a schedule, a hold
that ends) names one of its tools in the entry's `tick`:

```json
{"name": "acme", "path": "/opt/acme/bin/acme", "tick": {"tool": "tick", "every_seconds": 60}}
```

The gateway calls the tool every `every_seconds` (30 to 3600) with no
arguments, origin `timer` and principal `system`.

- A round is skipped, not queued, while any other call of the plugin is
  running or waiting, and while the gateway is draining. The tool should
  do whatever is due when it is next called, not count calls.
- The views the call reports in `changed` are redrawn, like any call's.
- A failed round (`ok: false`, or a protocol failure) is logged and warns
  in the `plugins` check of `GET /api/status` until a round succeeds. So
  does a `tick` naming a tool the plugin does not declare or the entry's
  `tools` leaves out: that timer never starts.
- The call does not go through the tool policy table: the owner put it in
  the config, and the `plugins` section is the owner's alone.

`every_seconds` is the slowest the timer runs. A plugin that knows when
it next has something to do (a track that ends in 40 seconds) says so in
a call's result:

```json
{"ok": true, "changed": ["now"], "next_tick_seconds": 41}
```

- Any successful call of the plugin may carry it, whatever its origin: a
  tap that starts playback can ask for the next round as well as the
  timer's own call.
- The timer then fires that many seconds after the call returned, never
  sooner than 5 seconds and never later than `every_seconds`. Each
  request replaces the one before it.
- A round whose result does not carry it (or carries 0 or less) goes back
  to `every_seconds`, so a plugin that wants a fast rhythm asks at every
  round.
- A round that is skipped (the plugin was busy, the gateway draining)
  after such a request is tried again 5 seconds later, not a whole
  interval later.

## Ingest

An entry with `ingest` lets one of the owner's devices hand data to the
plugin over HTTP, with no agent turn and no model call. It is for data a
device collects and a plugin keeps: a phone's health figures, a sensor's
readings.

```json
{ "name": "acme", "path": "/opt/acme/bin/acme", "ingest": {"tool": "ingest"}, "private_data": true }
```

```
POST /api/plugins/acme/ingest
Authorization: Bearer <owner token>
Content-Type: application/json

{ ...the tool's arguments... }
```

The body is a JSON object and becomes the tool's `args` unchanged. The
gateway calls the tool once, with `"context": {"origin": "device",
"principal": "owner", "client": "<token's client name>"}`, and answers:

| Status | `code` | When |
|--------|--------|------|
| 200 | | The call succeeded. The body is the plugin's `data` (`{}` when it gave none). |
| 400 | `invalid_request` | The body is not a JSON object. |
| 403 | `not_allowed` | An automation token, a member's request that does not say it is theirs, or records of someone else (see Members' devices), or the tool policy does not allow the call. |
| 404 | `not_found` | No such plugin is loaded (for this person), or its entry has no `ingest`. |
| 413 | `too_large` | The body is over the entry's `max_bytes`. Send smaller batches. |
| 422 | `plugin_failed` | The plugin refused the body (`ok: false`); `error` is its reason. The same body will be refused again. |
| 429 | `rate_limited` | More than 30 posts at once, then one a second, per token. `Retry-After` says when. |
| 504 | `plugin_timeout` | The plugin ran longer than the entry's `timeout_seconds` and was stopped. The call may or may not have done its work. |
| 502 | `plugin_failed` | The plugin exited non-zero or printed something else. The call may or may not have done its work: make the tool safe to repeat. |
| 503 | `draining` | The gateway is shutting down. Send it again later. |

Every refusal is `{"error": "...", "code": "..."}`.

- **Answer size.** The plugin's `data` may be up to 1 MiB (1,048,576
  bytes) and is returned whole, as the plugin wrote it. The rest of its
  result document (`ok`, `content`, `changed`) may take another 64 KiB.
  An answer over either bound is not cut short: the device gets 502
  `plugin_failed` and none of it, and the plugin has already run, so the
  body it was sent may be stored. This is the ingest endpoint's bound
  only; for every other call the whole result document is at most 1 MiB.

- **Policy.** The call is the action `plugin.<plugin>.<tool>`, judged from
  a non-interactive origin (`device`): `ask` refuses like `deny`. Nothing
  can approve an upload.
- **What is recorded.** The log line and the policy record name the plugin,
  the tool, the client, the size of the body and the outcome. No value from
  the body, and nothing the plugin answered, is logged by the gateway. The
  plugin's reason for a refusal goes back to the device and nowhere else.
- **Tiles.** A call that reports `changed` redraws those tiles, as any call
  does.
- **Once.** The gateway never repeats a call. A device that gets no answer
  sends the body again, so an ingest tool has to treat a repeated body as
  nothing new.
- **Counted.** `conduit_plugin_ingest_total` by `result` and
  `conduit_plugin_ingest_bytes_total` ([performance.md](performance.md)).

## Query

An entry with `query` lets one of the owner's devices ask the plugin a
question over HTTP and get the answer back, with no agent turn and no
model call. It is for a screen that waits on the answer: a search as the
person types, a lookup by a scanned code.

```json
{ "name": "acme", "path": "/opt/acme/bin/acme", "query": {"tool": "search"} }
```

The tool has to be one the manifest declares `effect: "read"`. A `query`
that names a write tool, or a tool the manifest lacks, fails the load.

```
POST /api/plugins/acme/query
Authorization: Bearer <owner token>
Content-Type: application/json

{ ...the tool's arguments... }
```

The body is a JSON object and becomes the tool's `args` unchanged. The
gateway calls the tool once, with the same context as an ingest call
(`"origin": "device"`, `"principal": "owner"`, `"client"`), and answers:

| Status | `code` | When |
|--------|--------|------|
| 200 | | The call succeeded. The body is the plugin's `data` (`{}` when it gave none). |
| 400 | `invalid_request` | The body is not a JSON object. |
| 403 | `not_allowed` | An automation token, a member's request that does not say it is theirs, or records of someone else (see Members' devices). |
| 404 | `not_found` | No such plugin is loaded, or its entry has no `query`. |
| 413 | `too_large` | The body is over the entry's `max_bytes`. |
| 422 | `plugin_failed` | The plugin refused the question (`ok: false`); `error` is its reason. |
| 429 | `rate_limited` | More than 10 posts at once, then 5 a second, per token. `Retry-After` says when. |
| 502 | `plugin_failed` | The plugin timed out, exited non-zero or printed something else. |
| 503 | `draining` | The gateway is shutting down. Ask again later. |

Every refusal is `{"error": "...", "code": "..."}`. What differs from
ingest:

- **No policy.** A read tool has no action class, so the tool policy table
  is not asked and no policy record is written. Nothing in `tool_policy`
  turns a query off; taking `query` out of the entry does.
- **Its own rate limit.** Queries and uploads are counted in separate
  buckets, each per token.
- **Follows the request.** When the device hangs up (the next keystroke
  replaced the question), the plugin is stopped and nothing is answered. An
  upload is the opposite: it is carried through.
- **In parallel.** Read calls of one plugin run at the same time as each
  other and as a write call, so a query tool must not depend on being
  alone.
- **What is recorded.** A debug log line names the plugin, the tool, the
  client and the sizes of the question and the answer; a refusal is logged
  as a warning with its code. No value from either is logged.
- **Counted.** `conduit_plugin_query_total` by `result`
  ([performance.md](performance.md)). A query the device abandoned is not
  counted.

## Device tools

An entry with `device_tools` lets the owner's devices call more of the
plugin's tools, each by its name, with no agent turn and no model call. It
is for work a device drives in several steps, such as merging the store an
app keeps on the phone with the plugin's own.

```json
{ "name": "acme", "path": "/opt/acme/bin/acme", "device_tools": ["merge_state", "merge_plan", "merge_apply"] }
```

```
POST /api/plugins/acme/call/merge_plan
Authorization: Bearer <owner token>
Content-Type: application/json

{ ...the tool's arguments... }
```

It is the ingest endpoint with the tool named in the path: the same
context, answers, codes and answer size, the same log line, policy record
and counters. The body may be as large as the entry's
`ingest.max_bytes`, or 1 MiB for an entry without `ingest`. What differs:

- **Only listed tools.** A tool the entry does not list is 404
  `not_found`, whatever its `origins` say. The `plugins` section is the
  owner's alone, so the agent cannot add one.
- **Policy.** A tool that writes is judged as `plugin.<plugin>.<tool>` from
  `device`, as an upload is. A read tool has no action class and is not
  judged, as for a query.
- **Its own rate limit.** 60 calls at once, then 10 a second, per token:
  one job is dozens of short calls. Uploads are counted apart.
- **Time.** The call is bounded by the entry's `timeout_seconds`, but the
  gateway closes an HTTP request after 60 seconds: an answer that takes
  longer is lost although the call goes on. Do long work in steps.

## Private data

An entry with `private_data: true` gets a directory of its own,
`<data_dir>/plugin-data/<name>` (mode 0700, made when the plugin is
loaded), and its path in `CONDUIT_PLUGIN_DATA` on every run, from the
gateway and from `conduit plugins`. Without the setting the variable is
absent and a plugin keeps its files wherever its own configuration says.

The directory is for data the agent should reach only through the plugin's
tools, where the plugin decides what each caller may see:

- **File tools.** `<data_dir>/plugin-data` is a denied tree: Read, Write,
  Edit, Glob and the other file tools refuse it whatever
  `allowed_paths` says, and listings of the data directory leave it out.
- **Bash.** A command that names the directory, or runs inside it, is
  refused. This is a tripwire, not a wall: a shell can build a path at run
  time. A plugin that needs more than that should encrypt what it keeps.
- **Backups.** `conduit backup create` and the scheduled backup leave
  `plugin-data/` out. An entry with `"backup": true` (beside
  `private_data`) has its own `plugin-data/<name>` kept in both, and
  nothing of the other plugins': files as they are, SQLite databases as
  consistent snapshots (their `-wal`/`-shm` files are not copied, nor is a `*.lock` file), so a
  backup is safe while the plugin is writing. `conduit backup restore`
  puts the directory back under the data directory, and
  `conduit backup list` shows what was left out. `--include-plugin-data`
  on `conduit backup create` keeps every plugin's directory, whatever the
  entries say. Either way the archive holds what those plugins keep, in
  the clear: `--no-secrets` does not leave it out.
- **Install inventory.** `conduit install inventory` lists the directory
  as owned.

None of this hides the files from the owner or from another program
running as the gateway's user.

## Household members

By default household members have no plugins. Two settings must both agree
before one of them has any:

1. The plugin's entry says what members get, `members`:
   - `"shared"`: they call the tools in `member_tools` on your instance,
     and get answers from your data. Good for a weather plugin.
   - `"own"`: each member has an instance of their own, the same program
     with its own private directory. Good for a journal, a food log or a
     training log.
2. The member is switched on: `conduit member set alice --plugins
   journal,weather` (`none` takes them all off; `conduit member list` and
   `show` print them). Guests never have plugins.

```json
{"name": "weather", "path": "~/bin/weather", "members": "shared", "member_tools": ["now", "week"]},
{"name": "journal", "path": "~/bin/journal", "private_data": true, "members": "own"},
{"name": "food", "path": "~/bin/food", "private_data": true, "members": "own", "member_consent": true}
```

**The member's own yes.** With `member_consent` nothing runs for a member
until they have accepted a notice. They send `/plugins` in their own chat
(Telegram or an app); the gateway, not the model, answers
`/plugins accept food` with a text that says their records are kept on this
server and that the person who runs it could technically open the files,
and a code that works once, for them, for ten minutes. Sending it back is
the yes. No command, setting or tool answers for them: you cannot, and
neither can the assistant. The answer is kept in
`<data_dir>/members/<id>/plugin-consent.json` and in the audit log
(`conduit member audit`). `/plugins withdraw food` stops their instance at
once and keeps the records; `/plugins delete food` deletes them, after a
second code.

**A member's own instance** (`"own"`):

- Its private directory is `<data_dir>/members/<id>/plugin-data/<name>`
  (0700), given as `CONDUIT_PLUGIN_DATA`. It lies in the members tree that
  the agent's file tools refuse.
- Its environment holds `PATH`, `LANG`, `LC_ALL`, `TZ`, the usual
  `CONDUIT_PLUGIN*` variables, `CONDUIT_PLUGIN_MEMBER=m_<name>`, a `HOME`
  that is its private directory, a `TMPDIR` of its own, and the entry's
  `member_env`. Your `env`, `args` and `dir` do not reach it. The program
  still runs as the gateway's user: this keeps an honest program to its own
  directory, and is not a wall around a hostile one.
- **A plugin must keep its files in `CONDUIT_PLUGIN_DATA` when
  `CONDUIT_PLUGIN_MEMBER` is set**, whatever it does for you. The SDK's
  `datadir` does.
- It has the entry's tools (`tools`, `member_tools`), `tick`, `ingest`,
  `query` and `device_tools`, the last three held to `member_tools` when
  that is set.
- It starts at the member's first turn or their device's first request. At most two processes run for one
  member and four for all members at a time; the rest wait.

**What a member's turn has.** Their tools are in their catalog and nobody
else's, and the gateway checks the entry, the switch, the yes and the member
again at every call, also one approved later. The call names them
(`principal: "m_<name>"`). Results always go in the untrusted envelope,
whatever `trusted_output` says. A tool that is a person's own to use
(origins without `agent`) asks that member, in their chat, with the
arguments as they will run; on a `"shared"` plugin such a tool is not
offered. The tool policy is enforced for members' writes: `deny` refuses and
`ask` asks them. A failure is told in general words and logged without what
the plugin wrote. The `paths` tool is never offered. The plugins' guides are
in the member's prompt for the plugins they have.

**Signing in from a chat.** A plugin that works with a person's account
somewhere else (Google, say) names a `sign_in` tool in its manifest. A
member then sends, in their own chat in Aegis, Telegram or the TUI:

```
/plugins signin agenda alice@example.com
```

- The gateway runs that tool on the member's own instance with
  `{"text": "<what they typed after the name>"}` and origin `cli`, and shows
  them the answer (usually a link, and what to send next) itself.
- The text and the answer are not stored in the conversation, not logged
  and not given to the model. The tool is never registered: no assistant,
  yours included, is offered it or can call it. The audit log says that a
  sign-in ran, not what was sent.
- It needs the switch and, with `member_consent`, their yes, like any call.
  What the plugin keeps of the sign-in lies in that member's private
  directory.
- The plugin has to tie an answer to the sign-in the same instance began
  (OAuth `state` and PKCE), so that nobody can finish another person's.
- In Telegram the message passes through Telegram like any other. With PKCE
  the code in it is of no use without what the plugin kept, and it works
  once.
- `tools`, when set, has to list the tool; `member_tools` need not.

**Members' devices.** A member's token may use the `ingest`, `query` and
`call` endpoints of the plugins that are their own; `gateway_info` lists
those as `plugins`, and again within a second or two when a switch or
their yes changes.

- The token alone decides whose instance runs. The call names them
  (`"principal": "m_<name>"`), and nothing in the request can name another.
  Answers, limits, buckets (per token) and the policy record are as for you.
- `X-Conduit-Principal: m_<name>` must be sent with a member's token and
  match it, else 403. A phone keeps each person's records apart, and this
  stops one person's from landing with another when its token changes. For
  your own token the header is optional (`owner`), and refused when it names
  someone else.
- A plugin they do not have, a `"shared"` one included, is 404 like one
  that does not exist. 429 also means their processes are all in use.
- A call that is running when they lose the plugin is stopped.

**Members' tiles.** The entry's `member_tiles`, or else all its `tiles`, of an `"own"` plugin are on that
member's home screen too, drawn from their instance, when their home is on
(`conduit member set <name> --home on`).

- Buttons, row actions, compose lines, forms, sliders and sheets work as
  yours do. Each runs on their instance as their tap (`origin: "tap"`,
  `principal: "m_<name>"`), under the tool policy: `ask` and `deny` both
  refuse, as for your taps. Nobody else's tap, undo or sheet reaches it.
- They stand on the member's main page, until the member moves them, after the tiles the assistant wrote,
  in the order of the entries and of `tiles`. `page` and `home_tiles` place
  yours only.
- They are drawn while one of the member's devices shows the home screen:
  when it connects, after a call that names the view in `changed`, on
  request (Redraw) and every 5 minutes. Nothing of them is saved in the
  gateway database. A row action that waits is, with its arguments, until
  it is done or the member is purged.
- With `member_tools`, a view whose buttons call a tool left out of the list
  cannot be shown and says so.
- A device on such a tile (an `entity` node) works only if the member was
  granted it. A row handler other than `local` and `plugin` is refused.
- Losing the plugin, their yes, their home switch or their account takes
  the tiles off at once, and what they had tapped and was still waiting is
  not run.

**Reading another plugin.** A member's own instance is given answers (see
`reads`) from that member's other instances and from shared plugins' tools
in `member_tools`, never from yours. Its question, with the arguments the
need names, goes to your instance when the peer is shared. A shared plugin
asked by a member reads only other shared ones.

**Stopping.** Taking the plugin off the member, disabling, removing or
expiring them, their withdrawing, or closing the entry and reloading stops
what runs for them within a second or so and refuses the next call. Nothing
is deleted by that. `conduit member remove <name> --purge` deletes their
directory with everything in it.

**Backups.** Members' directories follow the entry, like yours: left out,
unless the entry has `backup` or `--include-plugin-data` is given.

## Home tiles

An entry's `tiles` lists views (at most 16) to show on the owner's home screen:

```json
{ "name": "acme", "path": "~/.local/bin/acme", "tiles": ["today"] }
```

Each becomes the tile `plugin.<plugin>.<view>` (`plugin.acme.today`). The
gateway draws it by running `view`: when it starts, after every successful
call that reports the view in `changed` (from the agent, a tap or the CLI),
after a tap's call on the tile the tap came from (whatever `changed`
says), when the owner asks (Redraw, below), and every 5 minutes. A call should still name in `changed` every
view whose rows it changed: another tile showing the same entry is drawn
again only then. A drawing whose title and scene are what the tile
already shows writes nothing, so a tile the user closed stays closed until
its content changes. A view that fails, or whose scene does not validate,
is drawn as a short note saying why, and the `plugins` status check warns.
A tile whose view is no longer listed is removed at the next start.

With `"page": "Journal"` the tiles go on a home page of that name, in
the order of `tiles`, so a plugin with several views reads as one app.
The gateway makes the page when it is missing and puts each tile there
when the tile is first drawn (and, when the page is first made, the
tiles that already exist). After that a tile's place is the owner's: one
they move to another page stays there.

`"home_tiles": ["glance"]` leaves those tiles on the first page: a
plugin with a page of its own can still keep one small tile where the
owner looks first.

A view's root may be a `stack` holding several lists, text and buttons;
each list needs its own `id`.

The tile belongs to the gateway: the agent cannot put, patch or remove it,
share it with members or save it as a view (it can move it to another page).
Only the entry's `household_views` shares one (below).
`Widget list` shows it without its content, with a note to read it through
the plugin's tools, so plugin text reaches the model only inside the
untrusted envelope.

### Sharing a tile with the household

```json
{ "name": "wx", "path": "~/.local/bin/wx", "tiles": ["now", "week"], "household_views": ["now"] }
```

Every household member whose home screen is on (`conduit member set <name>
--home on`) is shown a copy of the owner's tile, beside the other tiles the
owner shares, with the id `shared.plugin.<plugin>.<view>`. Guests are not.

**What you share is your own data.** The view is drawn once, by the plugin
that holds the owner's records, and members see what it says. That suits
the weather, the bins or what is playing in the kitchen. It does not suit a
plugin that keeps something personal: a journal (`bujo`), food (`fuel`),
training (`reps`), health (`vitals`), your calendars (`agenda`, except its
`family` view) or mail (`agentmail`, `ownermail`). Their tiles show the owner's private entries to
everyone in the household, and nothing in the gateway can tell a harmless
line from a private one.

- **A view the plugin calls `personal` is never shared**, listed or not;
  the log says so. Neither is any view of a plugin that did not load.
  `agenda` marks every view but `family`, which draws the shared family
  calendar and nothing else, and `conduit config lint` warns about the
  others.
- **Only the config shares one.** The agent cannot (`Widget share` refuses
  a plugin's tile, `update_config` refuses the `plugins` section). Edit the
  file, `conduit config accept`, and the gateway reloads its plugins
  (or `conduit plugins reload`).
- **Buttons are removed, and there is nothing behind it.** The copy is built from a list of
  the properties a client draws. Buttons, sliders, row actions, menus,
  compose fields, forms and sheets are left out, and so is everything a row
  carries without showing it: `ref`, arguments, `detail`, `input_text`,
  addresses behind links and pictures, and the row's own ids (replaced by
  its position). A `link` keeps its words, markdown loses its link targets
  and HTML, an `html` node reads "Unavailable". A property added to the
  scene vocabulary later is dropped until it is added to that list
  (`memberProps`, internal/surface/shared_plugin.go).
- **Granted devices still work.** An `entity` node on the tile stays a live
  control with its label, icon, style and controls: a member the owner
  granted the light (`conduit member grant <name> --entity|--area`)
  switches and dims it there, under the usual rules (tiers, the hourly
  limit; never locks, alarms, scenes or scripts). A device they were not
  granted reads "Unavailable". **Cameras** need the member's cameras
  switch. **Pictures** the copy shows may be fetched with the
  member's token while the tile is shared.
- **A view that fails** reads "Unavailable" to members; the reason is on
  the owner's tile.
- **Taking it away.** A reload without the view (or with the entry disabled
  or removed) takes the tile off connected members' screens at once. So
  does closing or hiding the tile on the owner's own home screen, until it
  is drawn there again.

Members get no plugin tools by this (see Household members), and the plugin's HTTP endpoints stay
the owner's.

### Redraw

The owner can have tiles drawn now instead of waiting for the next five
minutes. A client sends `surface_refresh` (Cmd-R in Aegis, a pull on the
home screen; docs/rich-client.md, "Refreshing the home screen"), and the
command line asks the running gateway:

```sh
conduit plugins redraw          # every plugin tile
conduit plugins redraw acme     # one plugin's tiles
conduit plugins redraw --page energy
```

The command posts to `POST /api/plugins/redraw` (body empty, or
`{"plugin": "acme", "page": "<page id>"}`) with an owner token: `--token`,
else `$CONDUIT_TOKEN`, else the token the TUI saved. The answer is
`{"drawn", "fresh", "failed"}`: how many views were run, how many tiles
were left alone because they were drawn within the last 3 seconds, and
the ids of the tiles that now show an error. It prints one line and exits
non-zero when a tile shows an error.

Each connection or token may ask 5 times at once and then once every 2
seconds. One tile is drawn by one draw at a time, so a redraw waits for a
draw of the same tile in flight, never for another tile's: opening a sheet
or tapping a row does not wait while the gateway draws a slow plugin's
tile. A draw that takes 5 seconds or more is logged as `plugin tile was
slow to draw`, with the tile and the seconds. Only plugin tiles are drawn: a tile the agent draws costs a model
turn, and a redraw never starts one.

### Row actions on a plugin tile

A `list` in a plugin's tile may declare row actions (rich-client.md, List
row actions) with the `plugin` handler, which calls one of the same
plugin's tools with no model turn:

```json
{"id": "done", "label": "Done", "icon": "check", "tone": "ok", "effect": "remove",
 "plugin": {"tool": "complete", "args": {"id": "{{item.ref}}"}}}
```

- `tool` is the plugin's own tool name (without the `<plugin>_` prefix); it
  must be registered (not left out by the entry's `tools`), or the tile is
  drawn as an error.
- `args` holds at most 16 strings, numbers, booleans or nulls. Strings may
  use `{{item.id}}`, `{{item.ref}}` and `{{op_id}}`; a template using
  `{{item.ref}}` needs every row offering the action to carry a `ref`.
- In a plugin's tile every action is `local` or `plugin`: `mqtt`, `chain`
  and `agent` are refused there, and `plugin` is refused in any other tile.
- A write tool is judged by the tool policy table as a non-interactive tap
  (class `plugin.<plugin>.<tool>`): anything but `allow` refuses the swipe
  (`not_allowed`), when it arrives and again when it runs.
- The call is made once, with origin `tap` and principal `owner`, after the
  5 s undo window. It is never retried: a call that timed out may have done
  its work. A tool failure (`ok: false`) marks the row failed with the
  plugin's `error` as the reason; any other failure with the generic reason.
- A success that reports the view `changed` redraws the tile, before the
  row stops waiting. With effect `keep` and a `pending_icon` the row
  stays in place, shows that icon while the call runs, and then shows
  whatever the new drawing gives it.
- An action may carry `options`: 1 to 8 choices `{label, args?}` the user
  is given after the gesture. The chosen `args` (checked like `args`) are
  laid over the action's own, so one "Later" action can offer "Next
  week", three months and "Someday".
- A row runs an action by more than a swipe: an item's `tap` (a tap on
  its icon), the list's `menu` (a held row's menu) and `slider` (drag the
  icon to a stop). See rich-client.md, More gestures.

### Typed text and buttons on a plugin tile

Three more ways a tap reaches a tool, all judged by the tool policy like
a swipe and none making a model turn (rich-client.md, Typed text and
buttons):

```json
{"type": "list", "id": "today",
 "compose": {"placeholder": "Log a task",
             "plugin": {"tool": "log", "args": {"text": "{{input.text}}"}}},
 "actions": [{"id": "rewrite", "label": "Rewrite", "effect": "keep",
              "input": {"placeholder": "Write it out again"},
              "plugin": {"tool": "migrate", "args": {"id": "{{item.ref}}", "rewrite": "{{input.text}}"}}}],
 "items": []}
{"type": "action", "action_id": "day-close", "label": "Close the day",
 "plugin": {"tool": "review_close", "args": {"kind": "day"}}}
```

- A list's `compose` is a text field under the rows. What the owner
  types is given to the tool as `{{input.text}}` (required in one
  argument; `{{op_id}}` may be used too, the row templates may not). The
  call is queued at once, with no undo window, and made once. `icon`
  names the bullet every line becomes (a note, say), when the tool does
  not read one from how the line starts.
- An action's `input` asks for a line of text before the action runs;
  its `plugin` args must use `{{input.text}}`.
- An `action` node with `plugin` is a button that calls the tool with
  fixed arguments (no templates). `confirm` asks first. `style:
  "square"` with `on` draws a small square that is filled in or not: a
  row of them makes a tracker.
- The text is the owner's own, at most 500 characters, with control and
  invisible characters removed. It is passed as an argument value and is
  never expanded again, so treat it as data, as you would a CLI argument.
- Every tool named this way must be registered, or the tile is drawn as
  an error, as for a row action.

### Sliders, playheads and icon buttons

Three more things a tile or a sheet can show (rich-client.md, Media
controls). All of them reach every client: one that does not know them
is sent plain buttons and a still bar.

```json
{"type": "slider", "id": "vol-kitchen", "label": "Kitchen volume",
 "value": 34, "min": 0, "max": 100, "step": 1,
 "plugin": {"tool": "volume", "args": {"room": "Kitchen", "level": "{{input.value}}"}}}
{"type": "progress", "value": 0.46,
 "playhead": {"position_ms": 108000, "duration_ms": 235000, "playing": true,
              "as_of": "2026-01-06T03:10:00Z"}}
{"type": "action", "action_id": "pause", "label": "Pause", "icon": "pause",
 "style": "round", "on": true,
 "plugin": {"tool": "transport", "args": {"action": "pause"}}}
```

- A `slider` needs an `id` (at most 58 characters) and a `value` between
  `min` (default 0) and `max` (default 100, above `min`); it moves in
  `step`s (default 1, above 0). Its `plugin` names the tool and at most
  16 fixed arguments, of which at least one is exactly
  `"{{input.value}}"`: that argument is given to the tool as a JSON
  number. No other template is filled in, and the value is never part of
  a longer string. The tool is called once, when the owner lets go, with
  origin `tap`; the gateway has already clamped the value to the range
  and snapped it to a step, and the tool policy judged the call like a
  button's. Its tile is drawn again after the call whatever `changed`
  says, so return the level you actually set in the next view.
- A client that does not draw sliders shows a minus button, the label
  with the value, and a plus button; each press calls the tool with the
  value a twentieth of the range (in whole steps, at least one) lower or
  higher. Do not give a button the id `<slider id>.minus` or
  `<slider id>.plus`.
- A `progress` node's `playhead` says where a track stands
  (`position_ms` of `duration_ms`, whole numbers up to a day), whether it
  is `playing`, and when that was read (`as_of`, RFC 3339 in UTC). The
  client moves the bar itself until the next redraw, so a player needs a
  redraw only when something changes. Keep `value` (position over
  duration): it is what an older client draws.
- An `action` takes `icon` (`play`, `pause`, `stop`, `next`, `previous`,
  `heart`, `heart-fill`, `playlist-add`, `speaker`, `speaker-mute`,
  `shuffle`, `move`, `group`, `plus`, `minus`) and `style: "round"`: an
  icon-only round button, filled in with `on: true`. The `label` is what
  assistive technology reads and what an older client shows, so it must
  say what the button does.

### Header details, thumbnails and buttons that open sheets

More a tile or a sheet can show (rich-client.md, Tile details, thumbnails
and compact charts). All of it reaches every client: one that did not
declare `surface.rich.v1` is sent the nearest thing it draws.

```json
{"ok": true, "title": "Rooms", "detail": "2 rooms", "root": {"type": "stack", "children": [
  {"type": "stack", "axis": "h", "children": [
    {"type": "icon", "name": "speaker", "size": "s", "tone": "accent"},
    {"type": "text", "value": "KITCHEN", "style": "chip", "tone": "accent"}]},
  {"type": "stack", "axis": "h", "children": [
    {"type": "action", "action_id": "move", "label": "Move music…", "tone": "accent",
     "sheet": {"view": "rooms_sheet", "args": {"mode": "move"}}},
    {"type": "action", "action_id": "group", "label": "Group…",
     "sheet": {"view": "rooms_sheet", "args": {"mode": "group"}}}]},
  {"type": "list", "items": [
    {"id": "t1", "title": "Paper Lanterns", "subtitle": "The Tin Kites",
     "image": {"url": "https://covers.example.com/a.jpg", "alt": "Cover"},
     "lead": "7:30", "value": "3:42", "value_detail": "11 plays"}]}]}}
```

- `detail` beside `title` in the view's answer is the header line (see
  `view <name>`).
- A list item's `image` is a thumbnail, by `url` only, fetched and stored
  under the rules of Images below; one that cannot be fetched leaves the
  row without it. Thumbnails count toward the 24 pictures of a scene.
- `lead` (at most 16 characters) is a column before the title, `value`
  and `value_detail` (at most 24 each) a figure at the right over a
  quieter line. Older clients are shown them in `meta` and the subtitle.
- An `action` with `sheet` opens a sheet view of the plugin, exactly as a
  row with `sheet` does (Sheets below): the view must be one the manifest
  marks `"sheet": true`, the arguments are fixed, and such a button takes
  no `plugin`, `form` or `confirm`. An older client is sent the buttons
  as rows of a list, which open the same sheets.
- An `action` with `image` `{url, alt}` is drawn as that picture with its
  label under it: a cover to tap, which calls the button's tool like any
  other. Put several in a `grid` for a shelf of covers. The picture is
  fetched and stored under the rules of Images below and counts toward
  the 24 pictures of a scene; one that cannot be fetched leaves a plain
  button, and a small cover (`size: "s"`, Compact tiles) a small round
  button with the `play` icon, which keeps to its grid cell. Not with
  `style`. An older client is sent the plain button, so
  the label must say what it plays or does.
- `style: "chip"` on a `text` is a small boxed label in the node's tone.
  An `icon` node takes the action icon names (`speaker`, `speaker-mute`
  and the rest of Sliders, playheads and icon buttons) as well as the
  weather symbols, and the symbols of food and training: `flame`, `fork`, `drop`, 
  `cup`, `pill`, `scale`, `target`, `calendar`, `dumbbell`, 
  `trophy`, `timer`, `chart-up`, `bolt`, `leaf`.
- One set of names works wherever a scene takes an icon: the `icon` node,
  a `metric`'s `icon`, a kv pair's `icon` and a list item's `icon` (which
  also keeps the list's own names). `tone` colours a `metric`'s value and
  an `icon`; on a list item it colours the row's icon and its `value`, so
  rows of protein, carbohydrate and fat can each have their colour. An
  older client is sent the scene without the icons it cannot draw and
  ignores the tones.
- A `gauge` of style `ring` takes `center` `{value, label}` for the text
  inside it; a `chart` takes kind `dots`, a `kind` per series,
  `highlight` (the index of the one point to bring out) and
  `axis: false` and `legend: false`; a `progress` bar is drawn in its
  `tone`.

### Images

A view may show pictures with `image` nodes (and an `html` node's
`images`), named by `url` only:

```json
{"type": "image", "url": "https://covers.example.com/a1b2.jpg",
 "alt": "Cover of Paper Lanterns", "fit": "cover", "height": 64}
```

- The gateway fetches the address itself, through the same SSRF guard
  as the agent's pictures and WebFetch, stores the picture and
  fills in `media`, `media_type`, `w` and `h`. The client only ever
  fetches from the gateway. Whatever the plugin writes in those four
  fields is dropped.
- `path` is refused: a plugin never names a file of the owner's
  workspace. So is a `media` id without a `url`.
- A picture that cannot be fetched (or a `path`) does not fail the tile:
  its node is replaced by its `alt` as a caption, or left out when it has
  none. At most 24 pictures per scene; the fetches of one draw share 8
  seconds.
- What an address gave is remembered (in memory, 256 addresses, a day),
  so a redraw does not fetch it again, and a failed address is left
  alone for a minute. Use an address that changes when the picture does.

### Sheets

A row of a plugin's tile can open another view of the same plugin over
the home screen, drawn with that row's arguments:

```json
{"id": "gifts", "title": "Gifts", "icon": "folder", "badge": "12",
 "sheet": {"view": "folder", "args": {"name": "gifts"}}}
```

- `view` is one the manifest marks `"sheet": true`. `args` holds at most
  16 strings, numbers, booleans or nulls, fixed in the row (no
  templates). `sheet` is refused on any tile that is not a plugin's.
- A client that declared `surface.sheet.v1` opens the row with a tap
  (rich-client.md, Sheets). It names the row, never the view: the gateway
  reads the view and arguments from the tile it stored, so a client
  cannot ask for a view or arguments the plugin did not put on a row.
- The gateway runs `view <name>` with the arguments and keeps the scene
  as the widget `plugin.<plugin>.<view>.<key>`, the key made from the
  arguments. To everything that acts on rows it is a tile of the plugin:
  row actions, `compose`, `input`, buttons, the undo window, the tool
  policy and the redraw after a call that reports the view in `changed`
  all work in it as in a tile, and a row in a sheet may open a further
  sheet. Reporting a sheet view in `changed` redraws every open sheet of
  that view.
- It is not part of the home screen: it is sent only to the connections
  that hold it open, is never saved, and is removed when the last of
  them closes it or disconnects. At most 4 sheets are open at once.
- The agent never sees or writes a sheet, as for a tile.
- An item's `input_text` is what the field of an action's `input` starts
  with for that row (a record's fields as `key: value; …`, say), when the
  row's title is not the text to edit. An action's `confirm` asks before
  it runs. The `edit` icon is for an action that changes a row's text.
- A view that takes arguments should draw a short note, not fail, when
  what they name is gone (a folder deleted while its sheet is open).
- A client without `surface.sheet.v1` is sent the same tile; its rows
  with `sheet` simply open nothing. Put nothing on a sheet that has no
  other way to be reached unless that is acceptable (the plugin's tools
  still reach it through the agent and the CLI).

### A board to write on, and forms

A `flapboard` node of a tile may carry `compose`: a field under the board
and up to four buttons, each calling one tool with what was written
(rich-client.md, Split-flap boards):

```json
{"type": "flapboard", "id": "draft", "rows": 3, "cols": 15, "cells": [],
 "compose": {"placeholder": "Write a message", "text": "", "align": "left", "rev": 4,
   "actions": [
     {"id": "send", "label": "Send", "style": "primary",
      "plugin": {"tool": "send", "args": {"text": "{{input.text}}", "align": "{{input.align}}"}}},
     {"id": "later", "label": "Schedule",
      "form": {"fields": [{"name": "at", "label": "Time", "kind": "time", "default": "07:00"}]},
      "plugin": {"tool": "schedule_add", "args": {"text": "{{input.text}}", "at": "{{form.at}}"}}}]}}
```

- `{{input.text}}` is the message on one line: its lines are joined with
  the two characters `\n` (a backslash and an n), each cleaned like any
  typed text, at most 500 characters in all. `{{input.align}}` is `left`
  or `center`.
- `text`, `align` and `rev` are your draft. The client shows it when the
  tile first appears and again whenever `rev` changes; between those it
  keeps what the owner is typing and does not send it to you. Raise `rev`
  when a tool changed or emptied the draft, and only then.
- The client wraps the text to show it on the board as the owner types.
  Your tool is still the judge: answer `ok: false` with a reason when a
  message does not fit, and the reason is shown under the field.
- `form` on an action (a compose action, a row action of a list, or an
  `action` node) asks for up to six values first: `time` (given to you as
  24-hour `HH:MM`), `choice` (one of your `options`' values) or `text`.
  Use each as `{{form.<name>}}` in one argument. The gateway checks every
  value before it calls you.
- A form for a message, such as a mail, has three more: a `text` field with
  `"multiline": true` takes up to 10,000 characters and keeps its line
  breaks (a plain one takes 500 on one line), `"content": "email"` says the
  field holds mail addresses, for the keyboard, and the form's `submit` (up
  to 24 characters) names the button that sends it. Draw them only when
  `supports` lists `surface.forms.v1`. A client that does not know them is
  sent a line of text in their place.
- A list item's `title_style: "mono"` draws its title in the monospaced
  face, for a row that is board text.
- A client that cannot draw boards is shown the board as text, without
  the field, and without the actions that need a form. Keep a tool for
  each so the assistant can do the same by asking.

## Writing a plugin

Any language works. In Go, a `conduit` subcommand with three verbs is
enough; see the bujo bullet-journal CLI for a complete example
(`bujo conduit manifest|call|view`, [plugin-bujo.md](plugin-bujo.md)). [vitals](https://github.com/jefflaplante/vitals)
([plugin-vitals.md](plugin-vitals.md)) is one that uses ingest, private data and a timer.
Try a plugin in a sandbox install before giving it to your real gateway
([sandbox.md](sandbox.md)). Keep in mind:

- One call is one process: open state, do the work, write the answer, exit.
  Models often call several tools at once. The gateway runs one write call
  (`effect: "write"`, or a tool the manifest does not declare) per plugin at
  a time, but read calls run in parallel with each other and with a write,
  and the `conduit plugins` CLI or your own CLI may run beside the gateway.
  So write files atomically (a temp file of your own, then rename) and hold
  a lock (for example `flock` on your data directory) across any
  read-change-write.
- Return ids the model can pass back verbatim, and say in `guide` how to
  use them.
- Resolve dates in the user's timezone from your own config: the gateway
  may run as a service in UTC.
- Print diagnostics on stderr, never on stdout.
