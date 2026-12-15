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
4. `conduit config accept`, then restart the gateway. The plugin's tools
   (`acme_list`, `acme_add`, …) are registered and enabled; you do not list
   them in `tools.enabled_tools`.

A plugin that fails to load is logged, reported by the `plugins` check of
`GET /api/status`, and skipped; the gateway starts regardless.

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
| `trusted_output` | false | Skip the untrusted-content envelope around results (see Security). |
| `tiles` | none | Views to show as home tiles, at most 12 (see Home tiles). Each must be a view the manifest declares. |
| `page` | first page | The name of the home page the tiles are put on, in the order of `tiles`. The page is made when it is missing. |
| `ingest` | none | `{"tool": "<tool>", "max_bytes": N}`: lets the owner's devices post data to that tool over HTTP (see Ingest). The tool must be one the entry registers. `max_bytes` bounds one body: 1 MiB when left out, at most 4 MiB. |
| `private_data` | false | Give the plugin a directory of its own that the agent cannot read (see Private data). |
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
  8 KiB, of which the scrubbed tail appears in error messages.
- **Untrusted output.** Results go to the model inside the untrusted-content
  envelope, like web pages and e-mail, unless the entry sets
  `trusted_output`. Set it only when every word the plugin can return was
  written by you.
- **Owner and system only.** Plugin tools are not on the member allowlist,
  so household members never see or call them. A plugin tool's name may not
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
<path> <args...> view <name>      (draws a home tile)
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
      "changes": ["today"]
    }
  ],
  "views": [
    {"name": "today", "title": "Today", "description": "Today's open tasks as a list."}
  ]
}
```

| Field | Rules |
|-------|-------|
| `protocol` | 1 |
| `name` | equals the config entry's `name` |
| `description` | required, ≤ 1024 characters |
| `guide` | optional, ≤ 4000 characters; added to the owner's system prompt under "Plugins" |
| `tools` | 1-64; `name` matches `^[a-z][a-z0-9_]{0,31}$` and is unique; `description` required; `input_schema` a JSON Schema with `"type": "object"`, ≤ 16 KiB; `effect` `read` or `write`; `changes` names declared views |
| `views` | 0-16; `name` like a tool name, `description` required, `title` optional |

Text fields may not contain control characters other than newline and tab.
The registered tool is `<plugin>_<tool>` with the description suffixed
`(<plugin> plugin)`.

### `call <tool>`

stdin:

```json
{
  "protocol": 1,
  "tool": "add",
  "args": {"text": "Water plants"},
  "context": {"origin": "agent", "principal": "owner"}
}
```

`origin` is `agent` (a model turn), `tap` (a swipe on a row of the
plugin's home tile), `cli` (`conduit plugins call`) or `device` (a body
posted to the plugin's ingest endpoint, see Ingest). `principal` is `owner`
or `system`. A `device` call also carries `client`, the client name of the
token the device posted with.

The origin is the plugin's to enforce. A tool that only the owner's own
hand should run (a setting, a wipe) refuses `agent`; a tool that takes
uploads refuses everything but `device` and `cli`.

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
| `data` | optional structured result, kept in the tool result's data |
| `error` | the reason, when `ok` is false (≤ 2000 characters kept) |
| `changed` | views the call changed: their tiles are redrawn (views the manifest does not declare are ignored) |

### `view <name>`

Prints `{"ok": true, "title": "...", "root": <surface node>}`: a scene for
rich clients in the surface vocabulary (`Canvas describe`), typically a
`list` node, or `{"ok": false, "error": "..."}`. Views are read-only: the
gateway may draw one at any time.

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
| 403 | `not_allowed` | The token is not an owner token (member and automation tokens are refused), or the tool policy does not allow the call. |
| 404 | `not_found` | No such plugin is loaded, or its entry has no `ingest`. |
| 413 | `too_large` | The body is over the entry's `max_bytes`. Send smaller batches. |
| 422 | `plugin_failed` | The plugin refused the body (`ok: false`); `error` is its reason. The same body will be refused again. |
| 429 | `rate_limited` | More than 30 posts at once, then one a second, per token. `Retry-After` says when. |
| 502 | `plugin_failed` | The plugin timed out, exited non-zero or printed something else. The call may or may not have done its work: make the tool safe to repeat. |
| 503 | `draining` | The gateway is shutting down. Send it again later. |

Every refusal is `{"error": "...", "code": "..."}`.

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
  `plugin-data/` out. `--include-plugin-data` keeps it; an archive made
  with it holds whatever the plugins keep, in the clear.
- **Install inventory.** `conduit install inventory` lists the directory
  as owned.

None of this hides the files from the owner or from another program
running as the gateway's user.

## Home tiles

An entry's `tiles` lists views (at most 12) to show on the owner's home screen:

```json
{ "name": "acme", "path": "~/.local/bin/acme", "tiles": ["today"] }
```

Each becomes the tile `plugin.<plugin>.<view>` (`plugin.acme.today`). The
gateway draws it by running `view`: when it starts, after every successful
call that reports the view in `changed` (from the agent, a tap or the CLI),
after a tap's call on the tile the tap came from (whatever `changed`
says), and every 5 minutes. A call should still name in `changed` every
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

A view's root may be a `stack` holding several lists, text and buttons;
each list needs its own `id`.

The tile belongs to the gateway: the agent cannot put, patch or remove it,
share it with members or save it as a view (it can move it to another page).
`Widget list` shows it without its content, with a note to read it through
the plugin's tools, so plugin text reaches the model only inside the
untrusted envelope.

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

## Writing a plugin

Any language works. In Go, a `conduit` subcommand with three verbs is
enough; see the bujo bullet-journal CLI for a complete example
(`bujo conduit manifest|call|view`, [plugin-bujo.md](plugin-bujo.md)).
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
