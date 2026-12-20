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
| `tiles` | none | Views to show as home tiles, at most 8 (see Home tiles). Each must be a view the manifest declares. |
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
  owner-only commands refuse to run from it). API keys and tokens in the
  gateway's environment are not passed on.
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
      "changes": ["today"],
      "origins": ["tap", "cli"]
    },
    {
      "name": "search",
      "description": "Find the open tasks matching words.",
      "input_schema": {"type": "object", "properties": {"q": {"type": "string"}}, "required": ["q"]},
      "effect": "read",
      "data_in_message": true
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
| `tools` | 1-64; `name` matches `^[a-z][a-z0-9_]{0,31}$` and is unique; `description` required; `input_schema` a JSON Schema with `"type": "object"`, ≤ 16 KiB; `effect` `read` or `write`; `changes` names declared views; `origins` the call origins the tool accepts (`agent`, `tap`, `cli`; empty is anyone), enforced here and in the plugin; `data_in_message` renders the call's `data` for the model alongside the text, for tools whose useful answer lives in the structured result |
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
  "context": {"origin": "agent", "principal": "owner", "interactive": true, "attended": true}
}
```

`origin` is `agent` (a model turn), `tap` (a swipe on a row of the
plugin's home tile) or `cli` (`conduit plugins call`). `principal` is `owner` or
`system`.

`interactive` is true only for an agent turn a person is in now; it is
left out of every other turn (a scheduled turn, a heartbeat, a wake,
their sub-agents) and of every other origin, and never sent as `false`.
`attended` is sent on every call and is the gateway's own judgement of whether
anyone is behind the call: a live human turn and a tap are, the timer
and every unattended agent turn are not. A plugin may rely on `origin`
alone; these marks exist so one that keeps an access log or refuses to
speak when nobody is there need not re-derive them.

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
| `data` | optional structured result, kept in the tool result's data; rendered for the model too when the manifest's tool sets `data_in_message` |
| `error` | the reason, when `ok` is false (≤ 2000 characters kept) |
| `changed` | views the call changed: their tiles are redrawn (views the manifest does not declare are ignored) |

### `view <name>`

Prints `{"ok": true, "title": "...", "root": <surface node>}`: a scene for
rich clients in the surface vocabulary (`Canvas describe`), typically a
`list` node, or `{"ok": false, "error": "..."}`. Views are read-only: the
gateway may draw one at any time.

## Home tiles

An entry's `tiles` lists views to show on the owner's home screen:

```json
{ "name": "acme", "path": "~/.local/bin/acme", "tiles": ["today"] }
```

Each becomes the tile `plugin.<plugin>.<view>` (`plugin.acme.today`). The
gateway draws it by running `view`: when it starts, after every successful
call that reports the view in `changed` (from the agent, a tap or the CLI),
and every 5 minutes. A drawing whose title and scene are what the tile
already shows writes nothing, so a tile the user closed stays closed until
its content changes. A view that fails, or whose scene does not validate,
is drawn as a short note saying why, and the `plugins` status check warns.
A tile whose view is no longer listed is removed at the next start.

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
- A success that reports the view `changed` redraws the tile.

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
