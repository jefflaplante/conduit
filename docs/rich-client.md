# Rich clients: surface, voice, tailnet

Support for native clients that render more than text. Three independent,
opt-in pieces. With none of them configured the gateway behaves exactly as
before: no new tools, no prompt change, same listener.

| Piece | Config | What it adds |
|---|---|---|
| Surface | `surface.enabled` | `Canvas` and `Widget` tools; `surface_*` WebSocket frames |
| Voice | `stt` (existing), `voice.tts` | `/api/voice/*` endpoints |
| Tailnet | `tailnet.enabled` + build tag `with_tailnet` | Embedded Tailscale listener |

## Surface

The agent draws by sending a **declarative scene graph**: typed nodes
(`gauge`, `chart`, `status_list`, `graph`, ...) that the client renders in its
own visual style. The agent never sends colors, markup or code, so a
compromised or confused model cannot execute anything on the client; the worst
it can do is draw a misleading picture.

- `internal/surface` is the schema, validator and per-session store
  (standard library only). The node vocabulary the agent sees is generated
  from the same table the validator uses, and disclosed in two steps so a turn
  that draws nothing does not pay for all of it: `surface.SchemaIndex()` (one
  line per node type, about 2,500 characters) goes in the tool description,
  and the `describe` action returns the properties and usage notes of the node
  types asked for, plus guides (`home`, `layout`, `links`, `prose`, `weather`).
  `surface.SchemaDoc()` is the whole text (about 15,000 characters).
- `Canvas` is the large transient work area (`set`, `patch`, `clear`, `get`,
  `templates`, `describe`).
- `Widget` pins small persistent tiles (`put`, `patch`, `remove`, `clear`,
  `list`, `describe`).
- Add both to `tools.enabled_tools` to expose them to the model.

The surface is kept per session, so a client that attaches late gets one
snapshot. It is also saved in the gateway DB (`surface_sessions`, migration
17), so a canvas and pinned widgets are still there after a gateway
restart. A saved surface nobody has changed for 30 days is dropped.

### Layout

The agent describes the layout; the client does not impose one. It nests
`stack`, `grid` and `panel`, and sizes or places any node inside its parent
with properties every node accepts:

| Property | Meaning |
|---|---|
| `span` | Grid columns the node covers (grids go up to 12 columns, or use `min_cell` to fit as many as the width allows) |
| `grow` | Share of the spare room along the parent stack's axis; 0 keeps natural size |
| `width`, `height` | Fixed size in points. Content taller than a fixed `height` scrolls inside it |
| `place` | `start`, `center`, `end` or `fill` within the node's cell |
| `slot` | Which slot of the parent `template` the node fills |

A client may reflow on a narrow screen (a phone collapses wide grids), so
these are strong hints, not pixel guarantees.

**Templates are optional.** A client can offer ready-made layouts by listing
them in `client_hello` (`templates: [{name, description, slots: [{name,
description}]}]`). The agent sees them through `Canvas` `action=templates`
and uses one with `{"type":"template","name":...,"children":[...]}`, each
child carrying `slot`. The gateway does not check the name against the list:
a client that lacks the template stacks the children in order, so a scene
never depends on one. The advertised list is client-supplied text shown to
the model, so the gateway drops invalid names and caps counts and
description lengths (`surface.SanitizeTemplates`).

### Tools a client adds (the Device tool)

A client is also something the agent can act through. It lists what it
offers in `client_hello`, in the same spirit as node types:

```json
"tools": [{
  "name": "notify",
  "summary": "show the user a notification on this device",
  "notes": "For things that cannot wait until they next look.",
  "deliver": "all",
  "params": [
    {"name": "title", "kind": "string", "required": true},
    {"name": "body", "kind": "text"},
    {"name": "level", "kind": "enum", "values": ["info", "important", "critical"]}
  ]
}]
```

The agent reaches them through one tool, `Device` (add it to
`enabled_tools`): `list`, `describe`, and `call` with `tool` and `args`. The
gateway does not know what any device tool does. It keeps the declarations,
checks a call's arguments against them, and passes the call on:

- gateway → client: `client_call {call_id, tool, args, queued_at?}`
- client → gateway: `client_result {call_id, ok, text?, error?}`

Rules:

- Parameters use the same plain kinds as declared nodes (`string`, `text`,
  `number`, `bool`, `enum`, `strings`, `numbers`, one level of `objects`).
- Only an owner connection may declare tools, and only owner connections are
  called: the descriptions reach the model and a call acts on the user's
  device.
- **A call is checked against the declaration of each client it could go
  to.** Clients of different names may declare the same tool differently
  (two versions of an app during a rollout). A connected client whose
  declaration does not take the call's arguments is not sent it, and is
  reported as such; if no connected client's declaration takes them, the
  call is a validation error. The agent is told about the most recent
  declaration of each tool name.
- **Delivery.** The call goes to every client that takes it when each of
  those declares `deliver: "all"` (a notification); otherwise to one of them,
  a client showing the calling session first. If that client cannot be sent
  to, or disconnects before answering, the next one is tried. A client that
  was reached and did not answer within 15 seconds is not followed by
  another, since it may still act.
- A connection that closes ends its waiting calls at once
  (`disconnected before answering`) and is not waited out. An answer from a
  connection the call was not sent to is ignored.
- A call only reaches clients connected at that moment. With none, `Device`
  fails with `no_device` and says nothing was delivered, so the agent can use
  another channel.
- **Queue.** A tool declared with `"queue": true` is kept for a client that
  offers it and is not connected, and sent when a client of that name next
  connects, as a `client_call` with `queued_at` (when the agent made it). The
  agent's result says `Queued for <client>` and that nothing has been shown
  yet. Each client name holds at most 20 calls for at most 7 days, in
  `<data_dir>/surface/client-queue.json` (private: it holds what the agent
  wanted to say). Nobody waits for a queued call's answer. A call that goes
  to one client is not queued when a connected client takes it.
  A call is also kept for a client that was sent it and did not answer in
  time, or whose connection closed first (a phone the system suspended still
  counts as connected until a ping goes unanswered). That client may have
  acted on it, so delivery is **at least once**: the repeat carries the same
  `call_id`, and a client should skip a `call_id` it has already carried out.
  The queue is per client name, not per device: with two devices of one name,
  the first to connect takes it, and nothing is queued for the name while
  either is connected and answering.
- **Tool policy.** Every call is classified `device.call.<tool>` (target: the
  tool name) and recorded like other outward actions, so `conduit policy
  report` shows them and a `tool_policy` entry for `device.call` or one tool
  applies, including to cron, heartbeat and automation-token turns. `list`
  and `describe` are not actions.
- Declarations are saved in `<data_dir>/surface/client-tools.json`, so the
  agent knows a tool exists while no client is connected. At most eight
  client names are kept (the same for node types); the least recently
  declared one that is not connected makes room for a new one, and a
  connected client's declarations are never dropped. With eight connected, a
  ninth is refused.
- The list in the `Device` description is the one known when the gateway
  started. Tools declared since are named in the turn's Display note while
  that client is attached, and `list` and `describe` are always current.

### Gateway status

`GET /api/status` (owner tokens, because it names the host) is for a client
that wants to show how the gateway is doing without knowing any thresholds:

- `status`: `healthy`, `degraded` (a check is `warn` or `crit`) or `draining`.
- `build` (version, commit, date, Go) and `tools` (optional tools compiled in,
  such as `tailnet`).
- `uptime_seconds` of the gateway process; `host.uptime_seconds` of the machine.
- `host`: hostname, OS, arch, kernel, CPUs, load averages, memory total and
  available, and total and free space on the filesystem holding the data
  directory. Read from `/proc` and `statfs` on Linux; on other systems only
  the OS, arch, CPUs and hostname are filled.
- `checks`: `load` (five-minute load per CPU over 1 warns, over 2 is critical),
  `memory` and `disk` (under 15% available warns, under 5% is critical), and
  `ai` when AI calls failed in the last hour. A check whose number could not
  be read is left out. Each has a `detail` line written for a person.
- `process` (memory, goroutines), `sessions`, `requests` (turns completed and
  failed since start) and `tokens` (AI tokens over the last hour and day).

The thresholds are rules of thumb for a small single-purpose host
(`internal/hoststat`). `/metrics` and `/prometheus` remain the detailed views.

### Node types a client adds

The built-in node types are compiled into the gateway. A client can add
presentational ones of its own, so a new way of showing data needs a client
release only. It lists them in `client_hello`:

```json
"nodes": [{
  "type": "rating",
  "summary": "a score out of five, shown as stars",
  "notes": "Use for a review or a quality score.",
  "props": [
    {"name": "label", "kind": "string", "required": true},
    {"name": "value", "kind": "number", "required": true, "min": 0, "max": 5},
    {"name": "style", "kind": "enum", "values": ["stars", "dots"]}
  ]
}]
```

The gateway validates scenes against the declaration, lists the node in the
agent's index and answers `describe` for it, exactly as for a built-in node
(`surface/client_nodes.go`).

- What can be declared is narrow on purpose: a leaf node whose properties are
  `string`, `text`, `number` (optional `min`/`max`), `bool`, `enum`,
  `strings`, `numbers`, or `objects` (a list whose `item` fields are the
  scalar kinds). Every node still gets `id`, `tone`, `href` and the layout
  properties from the gateway. Links, html, images, actions, checklists and
  containers stay built in, because the gateway checks or acts on them. A
  declaration cannot replace a built-in type. Property names are lower case
  (`[a-z][a-z0-9_]{0,31}`), and the names every node already has (`type`,
  `id`, `tone`, `href`, `children`, the layout properties) and `source`
  (the live device binding of the built-in metric, gauge and spark, see
  "Live values") are reserved: a declaration that uses one is refused.
  A saved declaration that no longer passes these checks (for example one
  saved before `source` was reserved) stays in the file but is left out,
  and the gateway logs one warning per declaration at startup naming the
  client and node type; the client must declare it again without it.
- Only an owner connection's list is used: the summaries and notes reach the
  model. They are cut to one line, 100 and 600 characters.
- Declarations are kept per client name and saved in
  `<data_dir>/surface/client-nodes.json`, so a scheduled turn with no client
  connected still knows the nodes and a saved tile that uses one survives a
  restart. A hello replaces what that client name declared before; a hello
  without `nodes` withdraws it. When two clients declare the same type, the
  most recent declaration defines it. At most eight client names are kept;
  a connected client's declarations are never dropped to make room.
- A client must skip node types it does not know. A scene drawn for one client
  may be shown by another.
- The tool description is built when the gateway starts, so it lists what was
  declared before then. A type declared since is named in the turn's Display
  note while that client is attached, and `describe` and validation always use
  the current list.


### Text and Markdown

- `markdown` holds prose with structure, up to 20,000 characters in one
  node: headings, bullet and numbered lists, block quotes, fenced code,
  tables, rules, and inline bold, italic, code and links. The client
  typesets it natively. Images are not loaded.
- `text` is one line or label, shaped with `style`, `size` (`xs` to `xl`),
  `weight`, `italic` and `align`.

### Forecast and compact readings

`forecast` shows the days (or hours) ahead side by side: `days` of
`{label, icon?, high?, low?, detail?}`, laid out by the client in equal
columns that wrap on a narrow tile. `metric` takes `size: "s"` for a compact
reading, meant for a grid of several (humidity, wind, sunrise, ...). The
schema notes give the agent a recipe for a weather tile built from one
metric, a grid of small metrics and a forecast, and tell it not to assemble
those from rows of `icon` and `text` nodes.

### Rings, spans and range charts

Three additions for dashboards of goals and of time, made for health
pages and usable by any scene. A client says it draws them by declaring
`surface.health.v1` in `client_hello`.

`rings` is one to three concentric rings, outermost first, each a value
against a goal:

```json
{"type": "rings", "size": "m", "rings": [
  {"label": "Move", "value": 460, "goal": 500, "unit": "kcal", "tone": "crit"},
  {"label": "Exercise", "value": 30, "goal": 30, "unit": "min", "tone": "ok"},
  {"label": "Stand", "value": 11, "goal": 12, "unit": "h", "tone": "info"}]}
```

A ring fills to `value / goal` and goes round again past the goal. A goal
of 0 draws an empty ring. Values and goals are never negative. `size` is
`s` or `m` (default).

`spans` draws stretches of time on labelled lanes: a night's sleep stages,
shifts, outages.

```json
{"type": "spans",
 "from": "2026-01-05T22:30:00-08:00", "to": "2026-01-06T06:30:00-08:00",
 "lanes": [{"id": "rem", "label": "REM"}, {"id": "deep", "label": "Deep", "tone": "accent"}],
 "spans": [{"lane": "deep", "from": "2026-01-06T02:45:00-08:00", "to": "2026-01-06T03:45:00-08:00"}],
 "ticks": ["10:30 PM", "2:30 AM", "6:30 AM"]}
```

One to six lanes, top to bottom, with unique ids. `from` and `to` are the
edges of the axis; every time is RFC 3339 with an offset. Up to 200 spans,
each on a lane that exists; a span that runs past the axis is cut to it.
Up to 8 `ticks`, which the client spreads evenly under the axis, the
first at `from` and the last at `to`. The node is display only: nothing
in it can be tapped.

`chart` gains two things. `kind: "range"` draws a band per point: each
series gives `low` and `high` of the same length, and may give `values`
as the middle line. `reference: {value, label?}` draws one horizontal
line across a chart of any kind, for a goal, a baseline or a limit.

**Older clients.** A client that did not declare `surface.health.v1` is
sent a copy of the scene made of nodes it has always known. The stored
scene is not changed.

| Stored | Sent instead |
|---|---|
| `rings` | A `grid` with one `gauge` of style `ring` per ring: `min` 0, `max` the goal (or the value, when it is past the goal) |
| `spans` | A `kv` with one pair per lane: its label and the total time on it, such as "4 h 33 min" |
| `chart` with `kind: "range"` | A `line` chart with a low, a middle (when `values` was given) and a high series |
| `reference` on a chart | Left out |

The node that stands in keeps the original's `id`, `tone`, `href` and
layout properties. The same applies to the canvas, pinned widgets, the
home screen and a member's home screen.

### Media controls

Three additions for a player, and for anything else that has a level, a
position in time or a row of round buttons. A client says it draws them
by declaring `surface.media.v1` in `client_hello`; the gateway lists it
in `gateway_info.supports` whenever the surface is on
(`surface/media_nodes.go`, `gateway/rich_client_media_nodes.go`).

**Slider.** A leaf the user drags to a value. It lives only in a tile or
sheet the gateway draws from a plugin's view ([plugins.md](plugins.md),
Sliders, playheads and icon buttons) and gives the value to one of that
plugin's tools, with no agent turn:

```json
{"type": "slider", "id": "vol-kitchen", "label": "Kitchen volume",
 "value": 34, "min": 0, "max": 100, "step": 1, "tone": "accent",
 "plugin": {"tool": "volume", "args": {"room": "Kitchen", "level": "{{input.value}}"}}}
```

| Property | Meaning |
|---|---|
| `id` | Required, at most 58 characters, unique in the tile: the client names the slider by it |
| `value` | Required number, between `min` and `max` |
| `min`, `max` | Default 0 and 100; `max` is above `min` |
| `step` | Default 1, above 0. Steps count from `min` |
| `label` | Optional: read to assistive technology, and shown by the legacy form |
| `plugin` | Required `{tool, args}`: at most 16 arguments (strings, numbers, booleans, nulls), of which at least one is the whole string `{{input.value}}`. No other template is taken, and the template may not sit inside other text |

A client draws a thin-line slider with the value beside it. It sends
nothing while the user drags, and one frame when they let go:

```json
{"type": "surface_slider", "scope": "home", "widget_id": "plugin.acme.now",
 "node_id": "vol-kitchen", "value": 41, "request_id": "..."}
```

`widget_id` is the plugin tile or an open sheet the connection holds.
The gateway reads the slider from the stored tile, clamps `value` to
`[min, max]`, snaps it to a step, checks the tool policy as a
non-interactive tap (class `plugin.<plugin>.<tool>`) and calls the tool
once with origin `tap` and principal `owner`; every `{{input.value}}`
argument is that number, as a JSON number. The slider's tile is then
drawn again. Owner home connections only; bounded like a button
(30 then 10 a second per connection, with the other row frames).

It is answered with `surface_ack` `{action_id: <node id>, widget_id,
request_id, ok: true}`, or with an `error_response` that echoes
`request_id` and `widget_id`:

| Code | When |
|---|---|
| `forbidden` | Not an owner home connection |
| `invalid_request` | Malformed `widget_id`, `node_id` or `scope` |
| `bad_input` | `value` is missing or not a number |
| `unknown_item` | No such tile, slider, or a sheet this connection does not hold |
| `rate_limited` | Too many frames |
| `plugin_refused` | The plugin or tool is unavailable, or the tool policy does not allow it from a tap |
| `plugin_failed` | The call failed; the message is the plugin's own reason when it gave one |

A draining gateway answers with the same notice as a refused button.

**Client behaviour.** Until the answer arrives the client keeps showing
the value the user set. When the scene changed, the `widget.put` of the
redraw is sent before the `surface_ack`, so at the answer (ack or error)
the client lets go of the held value and shows what the tile says: after
an error that is the old value, and after an ack whatever the plugin set,
which may differ from what was asked (a limit).

**Playhead.** A `progress` node takes `playhead`, so the client moves the
bar itself between redraws:

```json
{"type": "progress", "value": 0.46,
 "playhead": {"position_ms": 108000, "duration_ms": 235000, "playing": true,
              "as_of": "2026-01-06T03:10:00Z"}}
```

`position_ms` and `duration_ms` are whole numbers from 0 to 86,400,000,
`playing` a boolean and `as_of` the moment the position was read, RFC
3339 in UTC (`Z`); all four are required, and so is `value` still. A
client with the capability shows elapsed (`1:48`) and remaining (`−2:07`)
time under the bar and, while `playing`, draws `position_ms + (now −
as_of)`, kept inside `[0, duration_ms]`, about once a second. An `as_of`
that its own clock puts in the future counts as now. Not `playing`, the
bar stands at `position_ms`. Any scene may use it.

**Icon and round buttons.** An `action` node takes `icon`, one of `play`,
`pause`, `stop`, `next`, `previous`, `heart`, `heart-fill`,
`playlist-add`, `speaker`, `speaker-mute`, `shuffle`, `move`, `group`,
`plus`, `minus`, and `style: "round"`: an icon-only round button whose
`label` is its accessibility label. With `on: true` it is drawn filled,
for the main button of a row. `style: "square"` is unchanged. Any scene
may use them.

```json
{"type": "action", "action_id": "pause", "label": "Pause", "icon": "pause",
 "style": "round", "on": true,
 "plugin": {"tool": "transport", "args": {"action": "pause"}}}
```

**Older clients.** A client that did not declare `surface.media.v1` is
sent a copy of the scene made of nodes it has always known
(`surface.LegacyMediaOp`). The stored scene is not changed.

| Stored | Sent instead |
|---|---|
| `slider` | A horizontal `stack`: an `action` labelled "−", a `text` with the label and the value ("Kitchen volume 34"), an `action` labelled "+" |
| `playhead` on a `progress` | Left out: the bar stands still at `value` |
| `icon` on an `action` | Left out |
| `style: "round"` on an `action` | Left out, and `on` with it: a plain button with the label |

The two buttons of a slider have the action ids `<slider id>.minus` and
`<slider id>.plus` and carry the slider's `plugin` call with a fixed
number: the slider's value less or plus `big`, kept inside the range,
where `big` is a twentieth of the range rounded to a whole number of
steps, and at least one step. A tap on one is an ordinary
`surface_event`, answered like any plugin button; the gateway takes the
value from the stored slider at that moment, not from the frame. No
button in the scene may have either id (the put is refused). The row
keeps the slider's `id`, `tone`, `href` and layout properties.

The legacy form is applied wherever a scene goes out, composed with the
forms for `surface.health.v1`, `surface.flap.v1` and `surface.list.v2`:
the canvas and pinned widgets of a session, the home screen (ops and
snapshots), a member's home screen, and the `surface_sheet` that opens a
sheet.

### Tile details, thumbnails and compact charts

Additions that let a page of tiles read like a designed page rather than
a stack of lists. A client says it draws them by declaring
`surface.rich.v1` in `client_hello`; the gateway lists it in
`gateway_info.supports` whenever the surface is on
(`surface/rich_nodes.go`, `gateway/rich_client_rich_nodes.go`).

| Where | Addition | A client without `surface.rich.v1` is sent |
|---|---|---|
| a widget | `detail`: a string of at most 40 characters, drawn at the right of the tile's header, quieter than the title. Set only on tiles and sheets the gateway draws from a plugin's view (the view's `detail`) | the widget without it |
| a widget | `column`: 1 to 4. On a page that holds only one plugin's tiles, and wide enough for the highest column named, the tiles are stacked in columns instead of rows: each tile goes under the others of its column, in the page's order, and the columns share the width equally. When any tile of the page has no `column`, or the pane is narrower than that, the page is laid out as before. Set like `detail`, from the view's `column` | the widget without it |
| `list` item | `image` `{url, alt}` (the agent may give `path` instead): a square thumbnail before the title. The gateway stores the picture and adds `media`, `media_type`, `w`, `h`, as for an `image` node | the row without it |
| `list` item | `lead`: at most 16 characters before the title, and before the thumbnail when there is one, in its own column (a time) | `lead` as the `meta` when the row has none, else at the start of the subtitle |
| `list` item | `value` and `value_detail`: at most 24 characters each, at the right of the row, the value over the quieter detail ("420 kcal" over "18 g P"). `value_detail` needs `value`. A row may have a `meta` too; it is drawn above them | `value · value_detail` as the `meta` when the row has none, else at the end of the subtitle |
| `action` | `sheet` `{view, args}`: the button opens one of the plugin's sheets, like a list row's `sheet`. Plugin tiles and sheets only; not with `plugin`, `mqtt`, `form` or `confirm` | a `list` with one row per button (`id` the button's `action_id`, `title` its label, the same `sheet`); buttons side by side share one list, whose id is `sheets.<first action_id>` |
| `action` | `image` `{url, alt}` (the agent may give `path` instead): the button is drawn as that picture, square with rounded corners, filling the width it is given, with its `label` under it on at most two lines: a cover to tap. `alt` is read to assistive technology with the label. The gateway stores the picture as for an `image` node. Not with `style`; with `plugin`, `sheet`, `mqtt`, `form` and `confirm` it behaves as the button it is. A picture a plugin names that cannot be fetched is left out and the button is drawn plain (a small one, `size: "s"`, becomes a small round play button: see Compact tiles) | the button without `image` |
| `text` | `style: "chip"`: a small boxed label in the node's tone | `style: "label"` |
| `icon` | `name` also takes the action icons (`speaker`, `speaker-mute`, `play`, …) and the food and training symbols: `flame`, `fork`, `drop`, `cup`, `pill`, `scale`, `target`, `calendar`, `dumbbell`, `trophy`, `timer`, `chart-up`, `bolt`, `leaf` | the node left out |
| `metric`, `kv` pair | `icon` takes every name an `icon` node does (the weather symbols, the action icons, the food and training symbols), not only the weather symbols | the `icon` left out unless it is a weather symbol |
| `list` item | `icon` takes every name an `icon` node does, beside the list icons | the `icon` left out unless it is a list icon |
| `metric`, `icon` | `tone` (accepted on every node, always) colours a metric's value and an icon | unchanged: older clients ignore it |
| `list` item | `tone` (always accepted) colours the row's icon and its `value` | unchanged: older clients ignore it |
| `gauge` | `center` `{value, label?}`: the text inside a ring, in place of the number ("860" over "kcal left") | the gauge without it; one that has no `label` is labelled "860 kcal left" |
| `chart` | `kind: "dots"`: one dot per point | `kind: "line"` |
| `chart` | series `kind` (`line`, `area`, `bar`, `dots`): that series drawn its own way over the chart's (bars for the days, dots for a second reading). Not in a `range` chart | the series in the chart's kind |
| `chart` | `highlight`: the index (from 0) of the one point drawn in each series' tone; the others are drawn quieter | every point alike |
| `chart` | `axis: false`, `legend: false`: leave out the axis labels and grid, the legend | both drawn |
| `progress` | `tone` (accepted on every node, always) colours the bar | unchanged: older clients ignore it |

A client with both `surface.rich.v1` and `surface.sheet.v1` opens a
button's sheet by sending `surface_sheet_open` with `action_id` (the
button's) and no `node_id` or `item_id`. A client without
`surface.rich.v1` opens the row it was sent in the usual way, with the
list's id and the row's id: the gateway finds the button behind it.

The legacy form is applied wherever a scene goes out, innermost of the
forms for `surface.media.v1`, `surface.health.v1` and `surface.flap.v1`,
so a gauge that stands in for a ring or a line chart that stands in for a
range carries none of these properties either.

### Compact tiles

Additions that let a tile say a lot in little room: a Rooms tile of one
line per room, a line of links instead of a row of buttons, a shelf of
eighteen small covers. A client says it draws them by declaring
`surface.compact.v1` in `client_hello`; the gateway lists it in
`gateway_info.supports` whenever the surface is on, and in a plugin's view
request (docs/plugins.md), so a plugin draws them only for a gateway that
takes them (`surface/compact_nodes.go`, `gateway/rich_client_compact.go`).

| Where | Addition | A client without `surface.compact.v1` is sent |
|---|---|---|
| `action` | `style: "link"`: inline text in the accent colour with no box, with `plugin` or `sheet` like any button; `tone: "muted"` makes it quieter | a plain button with the same label |
| round `action` | `size: "s"`: a round button about 28 points across. `on` is a ring around it; `fill` is its inside: `solid` (filled in the tone), `dim` (a faint wash of the tone), absent (an outline). The `label` is the hover help on a Mac and shown on a long press on iOS, so it says the state and what a tap does ("Kitchen: idle. Click to start music here.") | a round button of the usual size, filled in (`on`) only when `fill` was `solid` |
| `action` with `image` | `size: "s"`: the picture alone, no label under it and no minimum size (a grid of six across); the `label` is the hover help and what assistive technology reads. `badge`: at most 12 characters drawn on the picture's corner ("DRAFT"); only with `image`. When a plugin's picture cannot be fetched the gateway sends a small round button with the `play` icon in its place (`style: "round"`, `size: "s"`, the same `label`, no badge), which keeps to its grid cell where a plain button would be as wide as its label | the usual picture button with its label under it, without the badge |
| `stack` (`axis: "h"`) | `wrap: true`: the children keep their own size and go onto another line when the row is full (a line of artist links). Only on a row | the row without it |
| `text` | `lines`: 1 to 6, the most lines it is drawn on, cut with an ellipsis | the text on as many lines as it needs |
| `list` | `image_size: "s"`: row thumbnails of 36 points instead of 40 | the usual thumbnails |
| `slider` | `width` (a layout property every node takes) is the width of the slider with its number: a mini slider in a row | the slider as wide as its place |
| `grid` | `columns` with `min_cell` together: `columns` is the most there are and `min_cell` the narrowest one gets, so six small covers sit six across on a wide tile and fewer on a narrow one (without this, `min_cell` alone decides) | unchanged: the client fits as many `min_cell` columns as the width allows |

The legacy form is applied wherever a scene goes out, innermost of every
other legacy form (`surface.LegacyCompactOp`, `compactOp` inside
`layoutOp`), so a link that opens a sheet still becomes, for a client
without `surface.rich.v1`, the row of a list that opens it.

### Bars and limits

Amounts against what they are measured by: a day's vitamin D as food and
supplement against what is recommended, a month of it as stacked bars. A
client says it draws them by declaring `surface.bars.v1` in `client_hello`;
the gateway lists it in `gateway_info.supports` whenever the surface is on,
and in a plugin's view request (`surface/bars_nodes.go`,
`gateway/rich_client_bars.go`).

| Where | Addition | A client without `surface.bars.v1` is sent |
|---|---|---|
| `list` item | `bar`: {`parts`: 1 to 4 of {`value`, `tone`}, `marks`: up to 3 of {`at`, `tone`}, `label`}. A thin bar under the row's text; the parts fill it one after the other, the marks are ticks across it. `value` and `at` are shares of its width, 0 to 1, and the parts add up to at most 1. `label` says it in words for assistive technology | the row without it |
| `chart` (`kind: "bar"`) | `stacked: true`: the bars of a point on top of each other. No value below 0 | one series, the total of each point |
| `chart` | `limit`: {`value`, `label`}, a second line across the chart beside `reference`, drawn as a warning | the chart without it |

### Forms for a message

A button's `form` (docs/plugins.md, A board to write on, and forms) may ask
for a message such as a mail. A client says it draws the additions by
declaring `surface.forms.v1` in `client_hello`; the gateway lists it in
`gateway_info.supports` whenever the surface is on, and in a plugin's view
request (`surface/action_form.go`, `gateway/rich_client_forms.go`).

| Where | Addition | A client without `surface.forms.v1` is sent |
|---|---|---|
| `text` field | `multiline: true`: a box of several lines, up to 10,000 characters. Send the line breaks as `\n`; the gateway keeps them and trims the ends | a line of text (500 characters) |
| `text` field | `content: "email"`: mail addresses, so no capitals and no autocorrection | a line of text |
| form | `submit`: what the button that sends the form says, up to 24 characters | the form without it |

A client should keep what was typed until the gateway answers with a
`surface_ack`, and offer it again after an `error_response`.

### Tile sizes, page layouts and rules

Three additions let the owner keep a clean grid without tiles stretching
or wandering as the window changes width. A client says it draws them by
declaring `surface.layout.v1` in `client_hello`; the gateway lists it in
`gateway_info.supports` whenever the surface is on
(`protocol/messages_surface_layout.go`, `gateway/rich_client_layout.go`).
A client without it is sent every frame as before: the fields below are
left out (`surface.LegacyLayoutOp`, applied innermost of the other
legacy forms), and the tiles are where the rules and drags put them,
since the stored page, order, column and span are the effective ones.

**Tile sizes** (`surface/tile_size.go`). A home tile may carry:

| Field | Values | Meaning |
|---|---|---|
| `width` | `fixed` (absent = fill) | the tile keeps its natural width (its span of the client's grid columns) instead of stretching to fill the row |
| `max_width` | 160 to 4000 points (absent = none) | the tile is never drawn wider |
| `max_height` | 120 to 4000 points (absent = none) | the tile is never drawn taller: a long list scrolls inside the tile |
| `compact` | `hide` (absent = show) | on a narrow window the client may leave the tile out |

The agent gives them on a Widget `put` (owner's home only; a put that
gives none keeps the tile's, and each key is merged on its own); a
plugin gives them in its view result, exactly as it wants them on every
draw (docs/plugins.md). Values out of range are clamped and the put is
told so, never refused.

**Page layouts** (`surface/page_layout.go`). A page in `home.pages` may
carry `layout`:

```json
{"id":"music","name":"Music","layout":{"kind":"master","side":"leading","ratio":0.6,"hero":"plugin.spot.now"}}
{"id":"energy","name":"Energy","layout":{"kind":"columns","widths":[0.5,0.25,0.25]}}
```

`grid` (the default, sent as no `layout`), `master` (one tile, `hero`
or the page's first, beside the others; `side` leading|trailing, `ratio`
0.5 to 0.75, default 0.6) or `columns` (2 to 4 columns, each at least
0.1, summing to 1; a tile's `column` picks its column). The agent sets it
with the Widget `page_layout` action; a plugin entry's `page_layout` sets
it on the page the gateway makes for the plugin.

**Rules and the user's own placement** (`surface/home_rules*.go`). Rules
are standing wishes the agent keeps for the owner, in the manner of a
tiling window manager's window rules:

```json
{"id":"spot-on-music","match":[{"plugin":"spot"},{"id":"weather"}],
 "exclude":[{"id":"plugin.spot.now"}],
 "set":{"page":"Music","order":10,"span":2,"width":"fixed","max_height":520}}
{"id":"music-layout","page":"Music","layout":{"kind":"columns","widths":[0.4,0.3,0.3]}}
```

A tile rule's `match` is a list of matchers of which any may match, each
all of {`id` glob with `*` and `?`, `plugin`, `page` the tile is on};
`exclude` has the same shape and any match keeps the rule off. `set`
gives placement properties (`page`, `order`, `column`, `span`) and size
properties (`width`, `max_width`, `max_height`, `compact`). A page rule
gives a page's layout. Rules apply in order (at most 64): a later rule
overrides a property an earlier one set. A rule is checked when it is
written and refused with the reason.

A drag in a client is the user's own choice and is kept over rules and
later puts until it is reset. Precedence, per placement property: the
user's drag > rule > the plugin's view or the agent's put > what the tile
had > default; per size property: rule > view or put > none (drags never
change size). One evaluation applies this wherever a tile is written,
reset, or a rule changes (`evaluateTile` in home_rules_eval.go). A new or
changed rule moves the tiles it matches at once (a tile moved to another
page goes to its end unless the rule gives an order) and sends a
`widget.put` for each tile that changed and a `home.pages` op when a
page's effective layout did. Removing a rule moves nothing back; sizes it
gave revert to the tile's own.

A layout client is sent `overridden` on a tile the user placed by hand:
the properties they chose, in the order page, order, column, span, so it
can offer "Reset to default":

```json
{"id":"news","title":"News","slot":"home","order":30,"page":"main","span":2,
 "width":"fixed","max_width":480,"max_height":520,"compact":"hide",
 "overridden":["page","order"],"updated_at":"…","root":{…}}
```

Frames:

- `surface_place` (owner home connections) moves a tile to another page:
  the user's own page and order, the tile at the end of the page. A
  layout client may add `order_ids` (the page's tile ids in the order it
  now shows them, at most 64; ids the gateway does not know or that are
  on another page are skipped) and `column` (1 to 4, the column of a
  columns page the tile was dropped in). Every listed tile gets order 10,
  20, 30, … as the user's own, `column` becomes the user's own column of
  `widget_id`. Built-in tiles get placement-only entries. Answered with a
  `widget.put` for each changed tile, or a home snapshot when nothing
  changed. From other clients the two keys are ignored.
- `surface_reset` `{"scope":"home","widget_id":"news"}` or
  `{"scope":"home","page":"main"}` (exactly one; owner home connections
  that declared `surface.layout.v1`; through runControl) drops the user's
  own placement of the tile, or of every tile on the page, so the rules
  and the tiles' own places apply again. Always answered: puts for the
  tiles that moved, else a home snapshot. Refusals are `error_response`
  `invalid_request` or `forbidden`.

The agent manages rules with the Widget actions `rules`, `rule_set`
`{rule, position?}`, `rule_remove` `{id}`, `rule_explain` `{id}` (each
property's value and where it comes from: `override`, `rule <id>`,
`put`, `view` or `default`) and `reset` `{id | page}`. All are the
owner's; changes need a live owner turn, never a scheduled one. A put
that names a page, order, column or span the user chose keeps the user's
value and is told "the user placed this tile by hand; `reset` it to let
this apply". The owner can read rules from a shell with
`conduit home rules list` and `conduit home rules explain <tile id>`,
which read gateway.db and change nothing.

Storage: `surface_home_widgets.size` (a tile's own size, migration 30),
`surface_home_pages.layout` (a page's own layout, migration 31),
`home_rules` (one row per rule: id, pos, match JSON, set JSON,
updated_at) and `surface_home_widgets.overrides`
(`{"set":{…},"was":{…}}`: the user's choices and the base values they
hide, kept current by later writes, migration 32). A saved value that
cannot be read is left out with a warning in the log, never failing the
home screen.

**Rolling back** past migrations 30 to 32: an older binary ignores the
new columns and the rule table. Tiles stay where they were last drawn
(the stored columns hold the effective place), rules stop applying, and
its next home save writes rows without sizes and overrides, so after a
return to the newer binary a plugin's tiles get their sizes back at the
next draw, the agent's tiles at their next sized put, and drags are kept
as the tiles' own places (with nothing left to reset).

### Checklists

A `checklist` node is a to-do list: `items` of `{id, label, done?, detail?,
href?}`. On a home tile the client draws a checkbox per item and the user
ticks them off; each tick is a `surface_check` frame the gateway applies
without an agent turn. The agent is not told, so the schema notes ask it to
read the tile before rewriting it and to keep each item's `done`. On a
canvas or a pinned widget the list is shown and cannot be ticked.

### Lists

A `list` node is rows the user reads and opens, like a mail list
(`surface/list_node.go`):

```json
{"type": "list", "id": "inbox", "empty": "Inbox zero", "max_rows": 5,
 "actions": [
  {"id": "read", "label": "Read", "local": true, "icon": "envelope-open", "tone": "info",
   "effect": "set", "set": {"unread": false}, "alt_label": "Unread", "alt_icon": "envelope"},
  {"id": "archive", "label": "Archive", "local": true, "icon": "archive", "tone": "ok", "effect": "remove"}
 ],
 "leading": ["read"], "trailing": ["archive"],
 "items": [
  {"id": "m1", "ref": "msg-0001", "title": "Acme Billing", "subtitle": "Invoice for January",
   "preview": "Your invoice is attached.", "meta": "9:41", "unread": true,
   "detail": "The whole message, as markdown."}
 ]}
```

| Property | Meaning |
|---|---|
| `items[]` (required) | `id` (unique in the list) and `title`, plus optional `title_style` (`mono`: the title in the monospaced face, for a row that is board text), `subtitle`, `preview` (two lines), `meta` (short, right-aligned), `unread`, `flagged`, `badge`, `icon`, `tone`, `href`, `detail`, `ref`, `leading`, `trailing`. |
| `items[].detail` | Markdown the client shows in a sheet when the user holds a row (a click on the Mac). Up to the long-text limit (20,000 characters); it travels inline in the tile. |
| `items[].ref` | The agent's handle for the object behind the row, such as a message id: 1 to 200 characters of letters, digits and `_ . : @ = -`. |
| `actions[]` | `id` (unique), `label`, optional `icon`, `tone`, `effect` (`remove`, `keep` or `set`), `confirm`. `set` is `{unread?, flagged?}` (booleans), required with effect `set` and refused without it; `alt_label` and `alt_icon` name a `set` action on a row already in that state. Exactly one handler is required (see Row actions): `local: true`, `mqtt` `{topic, payload}`, `chain` `"name"`, `agent: true`, or, in a plugin's tile only, `plugin` `{tool, args}`. `undo: false` skips the 5 second undo window. A list with actions needs a node `id`. |
| `leading`, `trailing` | Action ids shown by a swipe to the right and to the left, at most 3 each, the first being the full-swipe default. Every id must name a declared action. On an item they replace the list's for that row; `[]` means none. A list that declares actions and names neither side shows its first 3 actions on the trailing side, in the order declared. |
| `items[].tap` | An action id run when the user taps the row's icon. |
| `items[].signifiers`, `struck`, `indent` | A journal row: up to 3 icons drawn before the row's own, a line through the title, and a nesting depth of 0 to 2. |
| `menu` | Up to 8 more action ids for the menu a held row shows, after those of its sides. On an item it replaces the list's for that row; `[]` means none. |
| `slider` | Up to 5 action ids, in order: the stops of the row's slider (see More gestures). |
| `actions[].pending_icon` | With effect `keep` only: the icon the row shows in place of its own while the action waits and runs. |
| `actions[].options` | 1 to 8 choices `{label, args?}` the user is given after the gesture, for an action with a `plugin` handler. The chosen `args` are laid over the plugin's. |
| `actions[].input` | `{placeholder?}`: the user is asked for a line of text before the action runs, for a `plugin` action whose args use `{{input.text}}` (see Typed text and buttons). |
| `compose` | `{placeholder?, icon?, plugin: {tool, args}}`: a line the user types into under the rows, in a plugin's tile only (see Typed text and buttons). |
| `empty` | Shown when there are no rows. |
| `max_rows` | 1 to 50 (default 6; the client uses 4 on a phone). A longer list scrolls inside its own box, as it does past the layout prop `height`. |

#### More gestures

A swipe is one way to run a row's action. A list may offer three more
(`surface/list_gestures.go`); each runs a declared action through the
same queue, with the same frame, undo window and refusals:

- **Tap.** An item's `tap` names the action a tap on its icon runs. In a list with no journal bullets a client may take a tap anywhere on the row (a row that is a switch).
- **Hold.** The menu of a held row lists the actions of its sides, then
  those of `menu` (the item's own, else the list's).
- **Slider.** With `slider`, the user drags the row's icon along the row.
  The stops are the slider's action ids that the row offers some other way
  (a side, its tap, its menu), in the slider's order; letting go on a stop
  runs it, letting go at the start runs nothing. A row with no stop has no
  slider.

A row offers an action when one of its sides, its `tap` or its hold menu
names it; `slider` alone offers nothing. An action with `options` is sent
with the index of the user's choice: `"option": 1` in
`surface_item_action`. The gateway lays that choice's `args` over the
action's plugin `args` before it fills the templates in. A frame without
`option` for such an action, with one out of range, or with one for an
action that has no options, is refused with `bad_option`.

While a `keep` action waits and runs, its row shows the action's
`pending_icon` in place of its own icon (the overlay's `pending` names
the action). In a plugin's tile the gateway draws the tile again from the
plugin before the row stops waiting, so the row goes from the waiting
icon straight to its new look, and a finished plugin action leaves no
`done` mark on the row: the tile itself shows what happened.

#### Typed text and buttons

In a plugin's tile ([plugins.md](plugins.md), Home tiles) a tap can give
one of the plugin's tools a line of the user's own text, or call it from
a button, still with no agent turn (`surface/list_input.go`,
`gateway/list_actions_input.go`):

- **Compose line.** A list's `compose` is a text field under its rows.
  The client sends the line in `surface_compose`
  `{scope: "home", widget_id, node_id, text, op_id}` and is answered with
  a `surface_item_result`, like a row action. The gateway queues the call
  as the row `_compose` of that list (no real row can have that id): the
  line's `pending`, and its `failed` with the plugin's reason, reach the
  client as that row's `item.state`. There is no undo window. A client
  clears its field when the line is sent and puts the text back if it
  fails. `icon` (one of the list icons) is the bullet every line typed
  there becomes: a client that shows a bullet beside the field, guessed
  from how the line starts, shows this one instead.
- **An action that asks for text.** For an action with `input`, the
  client asks the user for a line and sends it as `text` in
  `surface_item_action`.
- **Buttons.** An `action` node with `plugin` `{tool, args}` (fixed
  arguments, no templates) calls the tool when tapped. The tap is an
  ordinary `surface_event`; it is answered with `surface_ack` once the
  call has succeeded and the changed tiles are drawn, or with an
  `error_response` that carries the tap's `request_id` and `widget_id`
  (`plugin_refused`, `plugin_failed` with the plugin's own reason,
  `rate_limited`). `style: "square"` asks for a small square
  button (a tracker's day) and `on: true` draws it filled in.
- **Sliders and round buttons.** A `slider` gives a number to a tool the
  same way, in its own `surface_slider` frame, and a button may show an
  `icon` and be round: see Media controls.

Typed text is cleaned before it is used: control and invisible format
characters are dropped (a tab or line break becomes a space) and the ends
trimmed. Empty text, or more than 500 characters, is refused with
`bad_input`, as is `text` on an action without `input`. The text only
ever becomes the value of a plugin argument that names `{{input.text}}`;
braces in it are not expanded again.

#### Sheets

A row of a plugin's tile may carry `sheet` `{view, args}`
([plugins.md](plugins.md), Sheets): a tap on it opens another view of
the same plugin over the home screen (`surface/list_sheet.go`,
`gateway/plugin_sheets.go`). A client that draws sheets declares
`surface.sheet.v1` beside `surface.list.v2`; `gateway_info.supports`
lists it on a gateway that answers. Owner connections that are shown the
home screen only.

| Frame | Direction | Body |
|-------|-----------|------|
| `surface_sheet_open` | client → gateway | `{scope: "home", widget_id, node_id, item_id, request_id}`: the row, on one of a plugin's tiles or on a sheet this connection holds open. No view and no arguments: the gateway reads them from the row it stored. A client with `surface.rich.v1` opens a button's sheet with `{scope: "home", widget_id, action_id, request_id}` instead (Tile details, thumbnails and compact charts). |
| `surface_sheet` | gateway → client | Always sent in answer. `{request_id, ok: true, sheet_id, widget, item_states?}` with the sheet as it stands, encoded as in a home `widget.put`; or `{request_id, ok: false, code, message}`. |
| `surface_sheet_close` | client → gateway | `{sheet_id}`. Not answered. |

Codes: `forbidden` (the connection did not declare the capability or is
not an owner home connection), `invalid_request`, `unknown_item` (the
tile is gone or hidden, or the sheet is not open on this connection),
`no_sheet` (the row opens nothing), `busy` (4 sheets are open already),
`rate_limited` (the row-action bucket of the connection), `draining`,
`unavailable` (the plugin is off, failed to load, or does not mark the
view as a sheet).

The sheet's id is `plugin.<plugin>.<view>.<12 hex>`, the same for the
same view and arguments. While a connection holds it open the sheet is a
home widget to that connection alone: later changes arrive as ordinary
home ops (`widget.put`, `item.state`) for that id, its rows take
`surface_item_action`, `surface_item_undo`, `surface_compose` and button
taps exactly like a tile's, and a home `snapshot` sent to that connection
holds its open sheets. A client must not draw a widget with a sheet id
among the tiles. The op that removes a sheet is sent to the connection
that closed it last. Connections that do not hold a sheet are not sent
its ops and see a gap in the home revision, which they repair with a
`surface_sync` as for a row state they were not sent. A sheet is closed
for a connection when it disconnects; after a reconnect the client opens
it again from the row.

Clients with the capability also draw the `edit` icon, start the field
of an action's `input` with the item's `input_text` when it has one
(else the row's title), and ask an action's `confirm` before running it.

**Older clients.** A client declares `surface.list.v2` beside
`surface.list.v1` when it knows everything in More gestures and in this
section. A home client that does not is sent each list in a form it can
draw and run (`surface/list_legacy.go`): the `bujo-*` icons become the
nearest older icon (`check`, `reply`, `clock`, `trash`, `flag`, `star`,
`eye`) or are left out, and an action with `options` or `input` is taken
off the sides of the rows, so the client never offers a swipe that would
be refused. The stored tile is not changed. Buttons with `plugin` work on
any client, since the tap is a `surface_event`.

#### Row actions

On the owner's home screen the user runs a declared action on a row: a
swipe, or the same action from the row's menu or detail sheet. No agent
turn is involved (`gateway/list_actions*.go`). Row actions work only on a home tile
(`Widget` `put`, slot `home`). Anywhere else (a session canvas drawn with
the `Canvas` tool, a pinned session widget, a household member's tile) a
list is read-only: rows show and a click opens the detail sheet, but no
action is offered, there is no swipe and no undo. An agent that expects
the user to act on rows must put the list as a home tile; the node's
`describe` text, the index line and the `lists` guide say so, and a
`Canvas` or session `Widget` write whose scene holds a list with
`actions` succeeds with a note in the tool result saying the actions are
ignored there.

**Handlers.** Every action carries exactly one handler. None of them
raises an approval prompt: what would need one is refused. Only `agent`
starts an agent turn, and never one per swipe. When a handler succeeds
the gateway writes the effect into the stored tile (`remove` takes the
row out, `set` writes the flags, `keep` only marks the row while it
waits).

| Handler | What runs |
|---|---|
| `local: true` | Nothing but the effect: a local action changes the tile and never the mail or ticket behind it. |
| `plugin: {tool, args}` | Only in a tile the gateway draws from a plugin's view (`plugin.<plugin>.<view>`), where every action is `local` or `plugin`: one call of that plugin's tool, origin `tap`, never retried; a tool failure shows the plugin's reason on the row. See [plugins.md](plugins.md), Home tiles. |
| `mqtt: {topic, payload}` | One publish (`gateway/list_actions_handlers.go`). Topic and payload may contain `{{item.id}}`, `{{item.ref}}` and `{{op_id}}`, written exactly so; any other `{{` is refused, and an action that uses `{{item.ref}}` needs a `ref` on every item. All three values have id-like alphabets, so a row cannot widen a topic or break out of a JSON payload, and the filled-in publish is validated again for each row. |
| `chain: "name"` | The saved chain of that name (`<workspace>/chains`), with the variables `item_id`, `ref` and `op_id`. |
| `agent: true` | The agent, later: the action waits and is handed over in one background turn per tile (below). |

Which to pick: `local` for pure display state; `agent` for anything that
must happen at the source (the default for something new: no step by the
owner, but slower and it costs a turn); `chain` when it must be instant,
which needs the owner's approval once.

An `mqtt` action runs under exactly the rules of a tap on an action node
with an `mqtt` binding: `mqtt.publish_allowed`, a topic exempt from
approval, a tool policy that allows `home.mqtt.publish` (`ask` and
`deny` both refuse), the zigbee2mqtt guard and the same rate limits.
They are checked when the action arrives, where a failure refuses it
with `not_allowed`, `unavailable` (broker down) or `rate_limited` and
queues nothing (there is no turn to fall back to), and again, apart
from the rate limit, when it runs. A publish that fails or is not
confirmed is **not** sent again: the row is marked failed and the user
retries.

A `chain` action runs only a chain the owner approved, and the approval
is bound to the chain's content (`internal/tapchain`): the SHA-256 of the
chain as the runner reads it, so whitespace and key order do not matter
and any change to a step, a parameter, a variable or the description
does. One gate is asked when a tile that names a chain is written, when a
swipe arrives and again just before the chain runs; a name is never
enough. A chain whose file changed after approval is refused at all three
(`not_allowed` for a swipe; a queued swipe fails with "Its chain needs
your approval again") until the owner approves the new content. Approvals
are rows in the gateway database (`tap_chain_approvals`, migration 26),
never files in the workspace.

An approval is given in two ways:

- **By prompt.** A home `Widget` `put` or `patch` in the owner's own live
  turn that names a chain without a matching approval raises an approval
  (kind `list.chain.approve`, through `approvalgate`, like `home.share`).
  The prompt is written by the gateway from the file: the tile, the
  chain's name and its own description (marked as such), every step with
  its tool and parameters (400 characters per step and 12 steps, saying so
  when cut) and the content hash. On yes the approval is stored and the
  tile written; if the file changed while the prompt was open, nothing is
  stored or written. A turn nobody can answer (a scheduled refresh, a
  wake, a turn resumed after a restart) is never prompted: its put
  succeeds when every chain it names is approved, and is refused with the
  reason otherwise.
- **By the CLI.** `conduit chain approve <name>` prints the steps and asks
  (`--yes` to skip), `conduit chain approved` lists the approvals and
  whether each file still matches, `conduit chain revoke <name>` removes
  one. Approve and revoke are refused in the agent's shell and by the Bash
  tool's protect list.

So new behaviour for a list action needs no gateway release: the agent
writes `chains/<name>.json`, puts the tile, and the owner approves once.

The config key `surface.list.tap_chains` (the name-only allowlist of the
first version) no longer decides anything. It is still parsed, still
refused by `update_config`, and a non-empty list logs a warning at start;
it can be removed. **After upgrading, a chain that was only listed there
needs one approval**, by prompt or with `conduit chain approve`; until
then tiles that name it keep loading and their action is refused when
swiped. Open decision: any enabled tool may be a step, as before; a
"classified tools only" rule would break plain file-writing chains and was
not added.

**Actions the agent handles** (`gateway/list_actions_agent.go`,
`list_actions_agent_store.go`). An `agent: true` action is taken like any
other: the row changes at once, Undo works, the op id makes a resend
harmless. It then waits in `surface_item_actions` (tier `agent`); the
worker never runs it, and it does not hold up the tile's other actions.
`urgency` on the action is a deadline, not a priority:

| `urgency` | The agent is run for the tile no later than | Config (`surface.list.agent`) |
|---|---|---|
| `now` | 5 seconds after the undo window, so a burst of swipes is one batch | `now_seconds` |
| `soon` (default) | 5 minutes after it | `soon_seconds` |
| `lazy` | the tile's next scheduled refresh, or 24 hours | `lazy_seconds` |

When the earliest deadline on a tile comes, the gateway runs **one**
background turn for that tile with everything of the tile that is past
its undo window, oldest first, whatever its urgency (at most 50 in one
turn; the rest goes next). The turn is the owner's, in a session of its
own, never in a chat session, and not interactive (source `cron`, like a
tile refresh): a tool that needs approval is refused by its own gate and
the policy table's `ask` becomes `deny`. That is intended. The agent is
told to resolve such an action as failed with a reason the user can read,
or to handle it when the user next talks to it.

The prompt is written by the gateway: the tile's id and title, the list's
`action_instructions` (an optional string on the list node, up to 2000
characters, in which the agent says what each of its actions means; it is
the only memory that turn has of why the list exists), the waiting
entries (op id, list, item, ref, action, effect, time), and the rows'
title and subtitle from the stored tile inside the untrusted-content
envelope.

The agent ends each action with `Widget` action `resolve` and
`results: [{op_id, status: "done"}]` or `{op_id, status: "failed",
reason}`. `done` writes the effect into the stored tile and ends the
wait; with a `reason` (optional, one line, 120 characters) it also says
what was done, and a row that stays in view shows it (`done` and `note`
in its item state, below). `failed` brings the row back with the failed mark, the agent's
reason (one line, 120 characters) and Retry, like a failed chain.
`resolve` is idempotent ("already done"), refuses an op that is not an
agent action, and works from any owner turn that may write the home
screen, so the agent can also clear the queue while chatting; `Widget`
action `pending` lists what waits (for tile `id`, or all). What a turn
leaves unresolved is handed over again a minute later, three times at
most, and then failed with "The agent did not handle it". Until the
hand-over the user's Undo still takes an action back.

Limits: one turn per tile at a time, two tiles at once, and at most
`surface.list.agent.turns_per_hour` turns in an hour over all tiles
(default 12, at most 120); what is over waits. These four settings are
a cost limit and the owner's alone: `update_config` refuses
`surface.list.agent` in any form, `KeyRisk` flags it, and a value out of
bounds (`now_seconds` 1 to 600, `soon_seconds` 10 to 86400,
`lazy_seconds` 60 to 604800, `turns_per_hour` 1 to 120; 0 or absent is
the default) fails config validation. No turn starts while the gateway
drains, a turn in flight at a stop is cancelled, and its batch is handed
over again after the restart (the attempt counts). While an action
waits, a row that stays in view carries the quiet waiting mark
(`pending` in its item state, beside the flags of a `set`); a removed
row just stays gone. The `list_actions` status check counts these apart
("N waiting for the agent") and warns when one is more than 10 minutes
past its deadline. The frames are unchanged, so the capability is still
`surface.list.v1`.

A chain that runs the `Chain`
tool is not accepted. Each step is judged by the tool policy table
before it runs, as a turn nobody can answer (origin `tap`): anything but
`allow` fails the action for good, whatever the step's `on_error`, and
a tool that wants approval is refused by its own gate. A step has 30
seconds and the chain 2 minutes. A step that fails for another reason
fails the attempt; the whole chain is run again after a backoff, three
attempts in all, then the row is marked failed. **A chain run from a tap
must therefore be safe to repeat** (`op_id` is the same on every
attempt, for chains that can deduplicate).

`urgency` is refused as an unknown field, and an action with no handler
is refused with a message saying that actions handled by the agent are
not available yet: nothing is accepted that would do nothing.

**Operations.** `GET /api/status` carries a `list_actions` check: `warn`
when the oldest waiting action has waited more than 10 minutes, `crit`
when an action failed and its row still shows it or the worker has made
no pass for several minutes; the detail holds counts and ages only. The
housekeeping task `list_actions_retention` deletes finished entries
(done, failed, cancelled) older than 7 days; it is report-first like
every new deletion (`maintenance.scheduler.tasks.list_actions_retention.policy: "on"`).

**Frames.** `gateway_info.supports` lists `surface.list.v1` on an
owner's connection to a gateway that takes row actions, and
`surface.list.v2` when it also takes `option`, `text` and
`surface_compose`. A client that
declared `surface.list.v1` (it counts on an owner connection that also
declared `surface.home.v1`) sends:

| Frame | Direction | Meaning |
|---|---|---|
| `surface_item_action` | client → gateway | `{scope: "home", widget_id, node_id, item_id, action, op_id, option?, text?}`. `op_id` is a UUID the client makes for this one gesture; `node_id` is the list's `id`; `option` is the index of the choice picked, for an action with `options`; `text` is the line the user typed, for an action with `input`. |
| `surface_compose` | client → gateway | `{scope: "home", widget_id, node_id, text, op_id}`: a line typed into the list's `compose` line (see Typed text and buttons). Answered with a `surface_item_result`. |
| `surface_item_undo` | client → gateway | `{op_id}`: take the action back. It works until the action starts. |
| `surface_item_result` | gateway → client | `{op_id, ok, state?, entry_state?, undo_ms?, code?}`. Every action and undo frame is answered with one. |

`state` is `queued` (accepted; `undo_ms` is how long it can still be
undone, 5000, or absent for an action with `undo: false`), `duplicate`
(this `op_id` was already taken: nothing changed, and `entry_state` is
where that entry stands now: `queued`, `claimed`, `done`, `failed` or
`cancelled`) or `cancelled` (the answer to an undo that worked, or to
one repeated). So a client that got no answer, because the connection
dropped, sends the same frame with the same `op_id` after it reconnects
and the action runs once.

A refusal has `ok: false`, a `code` and no other effect:

| Code | Meaning |
|---|---|
| `forbidden` | Not a home connection that declared `surface.list.v1` (the owner's, or a member's with a plugin of their own). |
| `invalid_request` | A malformed id, an `op_id` that is not a UUID, or a scope other than `home`. |
| `unknown_item` | No such tile, list or row, or the row is already removed. |
| `unknown_action` | The list declares no such action. |
| `not_offered` | The action is declared but on neither side of this row, and is not its `tap` or in its hold menu. |
| `bad_option` | The action has `options` and the frame's `option` is missing or names none of them, or the action has none and the frame carries one. |
| `bad_input` | The action has `input`, or the frame is a `surface_compose`, and the text is missing, empty once cleaned or longer than 500 characters; or the action has no `input` and the frame carries `text`. |
| `busy` | A remove is already waiting on the row. |
| `rate_limited` | Over 30 at once, then 10 a second, on this connection. |
| `draining` | The gateway is restarting. An undo, and a resend of a known `op_id`, are still answered. |
| `too_late` | Undo only: the action has started or finished. |
| `unknown_op` | Undo only: no such `op_id`. |
| `unavailable` | The queue cannot be read or written, or the action's chain cannot be run (its file is gone or invalid). |
| `not_allowed` | The owner's config or tool policy does not let this action run from a tap. |
| `needs_approval` | The action's chain is not approved for taps as it now stands: the approval was revoked or the chain's file changed. Approving the chain again cures it. An action already taken when that happened fails on its row with the reason "Its chain needs your approval again". |

Frames are bounded like `surface_dismiss` (the connection's control
slots) and validated before anything is read.

**The queue.** An accepted action is a row of `surface_item_actions`
(gateway migration 25). One worker runs the entries, strictly in the
order they were queued and one of a tile at a time, each no sooner than
its undo window allows; a later entry never passes an earlier one of the
same tile. A handler that fails is tried 3 times with a growing pause,
then the entry is `failed`. A claimed entry holds a 10 minute lease; an
entry whose lease ran out, or that was in flight when the gateway
stopped, is queued again, so a handler runs at least once. The worker
stops with the gateway and what is queued waits in gateway.db for the
next start.

**The overlay.** How a row looks while its action waits, and after, is
the gateway's to say, and it is kept beside the tile, never in it. The
agent's tile is not rewritten to say a row is waiting, and a put cannot
set any of this. For every row with entries that still count the gateway
derives an item state:

```json
{"widget_id": "inbox", "node_id": "inbox", "item_id": "m1",
 "hidden": true, "flags": {"unread": false},
 "pending": "remind", "failed": "archive", "reason": "It did not go through", "op_id": "…",
 "done": "triage", "note": "Replied and filed under Receipts"}
```

`hidden`: do not show the row (a remove waits or was done). `flags`:
show these instead of the tile's. `pending`: the id of a `keep` action
the row waits on. `failed`, `reason`, `op_id`: the action that failed,
a short generic sentence (never the handler's error) and its op.
`done`, `note`, `op_id`: an action that was carried out away from the
tile and left the row in view (the agent's, whatever but a remove; a
`keep` run by a chain or a publish), with what the agent said it did
(`note`, the agent's actions only, may be absent). The row shows it for
an hour, or until its next action or the agent's next put settles it;
it is never sent together with `failed`, and a client that does not know
the fields shows the row as the tile has it. A row with no state is as
the tile has it.

List clients get the states in two ways, both on the home revision
sequence:

- every home `snapshot` carries `item_states` for all tiles, and every
  home `widget.put` carries `item_states` for that tile. A put replaces
  what the client held for that tile; an absent list means none.
- a change to one row is the home op `item.state`
  `{widget_id, node_id, item_id, state}`, where an empty `state` means
  the row has none. With `"commit": true` in the state the gateway also
  wrote `hidden` or `flags` into the stored tile (a local action ran),
  and the client does the same to its copy of the tile: the tile itself
  is not sent again.

`item.state` takes a home revision and goes only to clients that
declared `surface.list.v1`. A home client without it therefore sees a
gap at its next home op and asks for a snapshot, which is how it learns
of a row the gateway removed.

**Against the agent's next put.** The agent refreshes a list by putting
it again from its source, which may not know yet what the user did. So
a finished `remove` keeps hiding its row, and a finished `set` keeps
showing its flags, until the put agrees (the row is gone, the flags
match) or an hour has passed; then the entry is settled and the tile
alone decides. A row id therefore has to stay with the thing it shows.
Entries on a row the put no longer has are settled at once; a waiting
entry is never settled by a put. A put the gateway makes itself to store
a small change by the user (a tile closed, moved or ticked) says nothing
about rows and settles nothing. Removing the tile cancels what waits on
it.

A `set` action toggles: when the row, as shown, already has exactly the
action's `set` values, the opposite values are written (the client
offers it under `alt_label`). A new action on a row with a failed one
replaces the failure: that is the retry.

**Record.** Every accepted and refused action and undo is one policy
decision record: tool `surface_item_action`, origin `tap`, class
`surface.list.action`, target `<widget>/<node>/<item>`, and a purpose of
`result=… action=… op=… tier=… client="…"`. Ids only: a row's title,
preview, detail and ref are text from outside and are never logged.

A list's actions are not `action` nodes: they never appear in a scene's
action ids and a tap on one never becomes a turn. The usual limits apply
(500 rows, 256 KiB of JSON per op, about 50 rows with 4 KB bodies). The
node is built in, so a household member's tiles may use it. Icons for
actions and items are a closed list of their own (`surface.ListIcons`):
`archive`, `trash`, `clock`, `bell`, `flag`, `envelope`, `envelope-open`,
`reply`, `pin`, `check`, `star`, `folder`, `mute`, `eye`, `more`, `undo`,
and the bullets and marks of a journal: `bujo-task`, `bujo-done`,
`bujo-migrated`, `bujo-scheduled`, `bujo-struck`, `bujo-event`,
`bujo-note`, `bujo-priority`, `bujo-inspiration`, `bujo-explore`.

### Actions that publish MQTT directly

An `action` node is a button. By default a tap is an ordinary user turn
(see Wire protocol). An action may instead carry a fixed MQTT publish:

```json
{"type": "action", "action_id": "office_lamp", "label": "Lamp",
 "mqtt": {"topic": "home/office/lamp/set", "payload": "{\"state\":\"TOGGLE\"}"}}
```

`topic` is one exact topic: non-empty, at most 256 bytes of UTF-8, no `+` or
`#` anywhere, no leading `$`, no control characters (NUL included), no
leading or trailing white space. `payload` is a non-empty string of at most
4096 bytes of UTF-8 (JSON goes in as a string), as for the MQTT tool. No
other keys: the publish uses `mqtt.qos` from config, which the MQTT client
raises to at least 1 (as for the MQTT tool) so the broker always acknowledges
it, and a direct publish is never retained. A bad `mqtt` object is a scene error at put or patch time, naming
the node and the property.

#### When a tap is a direct publish

A tap on such an action is published straight to the broker, with no agent
turn, no stored message and nothing in the transcript, when all of these
hold:

- the tap comes from an owner connection (any other token's tap is a turn);
- every node the user can see with that `action_id` (canvas, pinned widgets,
  and home tiles for clients shown the home screen; hidden or dismissed
  tiles do not count) carries the same `mqtt`;
- MQTT is enabled in config (`mqtt.enabled`), so the gateway has an MQTT
  service; this does not depend on the `with_mqtt` build tag, which only adds
  the MQTT tool;
- `mqtt.publish_allowed` is true and the topic is exempt from approval
  (`mqtt.approval.required` false, or an `mqtt.approval.exempt` filter
  matches it), the same rule under which the MQTT tool publishes without
  asking;
- the tool policy table (`tool_policy`) does not answer `ask` for class
  `home.mqtt.publish`.

If any of these fails, the tap is an ordinary turn as before, and the model
publishes through the MQTT tool, where approval applies. There is no approval
prompt outside a session. MQTT not enabled at all is in this group: the tap is
a turn.

The tool policy table is enforced on this path even while the tool policy is
otherwise in shadow mode (this path has no earlier behaviour to keep): `deny`
refuses the tap, `ask` makes it a turn, `allow` (the default when nothing is
configured) publishes. With `tool_policy.mode: off` there is no table and the
path behaves as `allow`; the approval exemption still applies.

#### How a direct publish is answered

Once a tap is a direct publish it never becomes a turn:

| Outcome | Answer |
|---|---|
| Published: the broker acknowledged it (the MQTT client publishes at QoS 1 or more, so a `surface_ack` always means a broker acknowledgement, not delivery to the device) | `surface_ack {action_id, widget_id?, request_id?, ok: true}` |
| Gateway draining (checked when the tap arrives and again just before sending) | the usual "Gateway is restarting" `system` frame |
| MQTT is enabled but the broker is not connected | `error_response` code `mqtt_unavailable`. Not a turn: the tool would fail the same way, after a model call |
| The tool policy says `deny` for `home.mqtt.publish` | `error_response` code `mqtt_refused` |
| Refused by the gateway's publish guard (with home devices and a zigbee2mqtt source: see "Raw MQTT actions and home devices") | `error_response` code `mqtt_refused` |
| More than 5 taps at once on one topic (then 1 a second), or 20 at once across all topics (then 5 a second) | `error_response` code `rate_limited` |
| The publish failed, or was not confirmed within 3 seconds | `error_response` code `mqtt_failed`. After a timeout the command was not confirmed and may still reach the device; the client should not retry automatically |

The rate limit is per topic, so several buttons driving one device share one
allowance; a topic refused by its own limit does not use up the shared one.
Nothing is queued or retried.

#### Audit

Every direct publish, sent or refused, writes a log line (topic, action id,
client name, result, payload size; never the payload). It is also recorded in
the tool policy decision log (`<data_dir>/logs/policy-decisions.jsonl`, see
`conduit policy report`) as class `home.mqtt.publish` with origin `tap` and
tool `surface_action`. In that record `decision` is the policy table's answer,
not the outcome; the outcome is in `purpose`, which reads
`result=<outcome> action=<action id> payload_bytes=<n> topic_bytes=<n> client="<name>" topic="<topic>"`.
The fields the gateway chooses come first; the client name and the topic come
last, quoted with Go `%q` escaping (`strconv.Unquote` gives them back), so
neither can pose as a gateway field. The topic there is exactly as published
(the record's `target` is lower-cased, as for every record). `purpose` is
clipped at 300 characters, which can only cut the end of a long topic;
`topic_bytes` shows its full length. A tap the policy sent to a
turn is recorded with `result=turn_policy_ask`. A tap that was never a direct
publish (a non-exempt topic, say) is not recorded here. With
`tool_policy.mode: off`, or when the decision log cannot be opened, only the
log line is written.

#### Operator note

A direct publish happens only for topics you exempt, so exempt exact topics,
one per device command:

```json
"mqtt": {
  "enabled": true,
  "broker_url": "tcp://broker.example:1883",
  "topics": ["home/#"],
  "publish_allowed": true,
  "qos": 1,
  "approval": {"exempt": ["home/office/lamp/set"]}
}
```

An exempt entry is an MQTT topic filter, and the exemption applies to the
MQTT tool as well, so the model may publish there without asking too. A
filter such as `zigbee2mqtt/+/set` exempts every device under it, locks and
garage doors included. `*` is not a wildcard: it matches only a level that is
literally `*`. To keep a device's taps as turns while its topic stays exempt
for the tool, or to block taps entirely, use `tool_policy` class
`home.mqtt.publish` (`ask` or `deny`).

### Home devices

With `home.enabled` the gateway keeps a registry of home devices (lights,
switches, fans, covers, locks, alarm panels, thermostats, sensors) built
from zigbee2mqtt, from plain MQTT topics and from Home Assistant (see "Home
Assistant" below), shows their live state in `entity` nodes and lets
the owner control them with a tap, without an agent turn. The registry,
sources and safety policy are `internal/entities`; the wiring is
`internal/gateway/rich_client_entities*.go`. With `home.enabled` unset
nothing is built and the gateway behaves exactly as without the feature.

#### Config

```json
"home": {
  "enabled": true,
  "zigbee2mqtt": {"base_topic": "zigbee2mqtt", "max_devices_bytes": 0},
  "mappings": [
    {"id": "sensor.water_flow", "name": "Water flow", "topic": "acme/water/state",
     "path": "flow", "unit": "L/min", "stale_after": "10m"},
    {"id": "binary_sensor.shed_door", "name": "Shed door", "topic": "acme/shed/door",
     "binary": {"on": "open", "off": "closed"}}
  ],
  "control": {
    "tiers": {"direct": ["light", "switch", "fan"], "confirm": ["cover", "climate", "valve"]},
    "entities": {"switch.coffee_plug": {"tier": "confirm"}},
    "allow": ["lock.front_door"],
    "rate": {"per_entity_burst": 5, "per_entity_per_minute": 60, "global_burst": 20, "global_per_minute": 300}
  }
}
```

| Key | Meaning |
|---|---|
| `enabled` | Turns the feature on. Requires `mqtt.enabled` when `zigbee2mqtt` or `mappings` is configured, or when there is no enabled `home_assistant` source (startup fails otherwise). Home Assistant alone needs no MQTT. |
| `zigbee2mqtt` | The zigbee2mqtt source. `base_topic` (default `zigbee2mqtt`, no wildcards), `max_devices_bytes` (cap on the retained `bridge/devices` list, 0 = 8 MiB), optional `name` and `priority` (when two sources report one id, the higher priority wins). Absent or `null`: no zigbee2mqtt source, mappings only. |
| `mappings` | Plain MQTT topics turned into read-only sensors: `id` (`sensor.*` or `binary_sensor.*`), `name`, `topic` (one exact topic), `path` (dot path into a JSON payload; empty = the whole payload), `unit`, `device_class`, `binary` (`on`/`off` values, required for `binary_sensor`), `area` (optional room name sent with the entity, cleaned like a name), `stale_after` (a Go duration; after it without a message the sensor shows unavailable). At most 500. |
| `home_assistant` | The Home Assistant source: see "Home Assistant" below. |
| `control.tiers` | Which domains are `direct` (a tap acts at once), `confirm` (every tap asks first) or `locked` (asks first, and only entities on `allow` can be controlled at all). A list given replaces that tier's default (`direct`: light, switch, fan, media_player; `confirm`: cover, climate, valve; `locked`: lock, alarm_control_panel, button). `scene`, `script` and `automation` are in no default list and are `confirm` whenever no list names them, so replacing the `confirm` list does not weaken them; name them under `direct` or `locked` to change that (see "Scenes and scripts"). `lock`, `alarm_control_panel` and `button` (a UniFi Access door, see "UniFi Access doors") are always locked: listing them anywhere else is a startup error. Sensors take no tier. |
| `control.entities` | Per-entity tier overrides, weaker or stricter, except that locks and alarms can only be `locked`. |
| `control.allow` | Locked-tier entities that may be controlled (still with a confirmation; an alarm's disarm also asks for its code). |
| `control.rate` | Command limits, per entity and for all entities together (defaults shown). Confirmation requests are limited separately per connection. |

The whole policy, every mapping and the Home Assistant section are checked
when the config is loaded, so a bad one fails at startup with the offending
key named. `home.enabled`, everything under `home.control` and everything
under `home.home_assistant` are refused by `update_config` (like
`tool_policy`): the agent cannot add a lock to `allow`, make a garage door
`direct`, point the Home Assistant URL (and with it the token and every
command) at another host, trust another CA or widen which devices are
taken, whatever it is told; the owner edits them in the config file. The
other `home` keys are ordinary device-control settings (flagged as sensitive
in the approval prompt).

The gateway subscribes to `<base_topic>/#` and to every mapping topic even
when `mqtt.topics` does not list them; a filter already covered by
`mqtt.topics` (for example `#`) is not subscribed twice. These extra
subscriptions are feed-only: a message that only they match goes to the
home device sources and nowhere else, so the MQTT tool's buffer, retained
store, device list and reported subscriptions, and the MQTT event rules
(`mqtt.events`, even a rule on `#`), see exactly what `mqtt.topics` makes
them see (zigbee2mqtt traffic cannot take the slots of
`buffer_max_topics`, and neither the agent nor a rule sees it unless the
owner subscribes to it). A message `mqtt.topics` also matches is handled
as before, and reaches the sources once too. A shared subscription in
`mqtt.topics` (`$share/<group>/zigbee2mqtt/#`, or EMQX's
`$queue/zigbee2mqtt/#`) counts as its filter without the prefix, as the
broker matches it.

When an owner filter only partly overlaps a feed filter (owner
`zigbee2mqtt/+/availability`, feed `zigbee2mqtt/#`), the broker may send a
matching message once per subscription (MQTT 3.1.1 allows it; Mosquitto
sends one). The gateway cannot tell such copies apart, so the MQTT tool and
the event rules then see the message twice, as they would with two
overlapping filters of their own; the home sources are unaffected, since
every message they read carries a whole new value and applying it twice
changes nothing. Subscribe to the whole base topic, or to nothing under it,
to avoid the overlap. The subscriptions and the sources are set up before the MQTT
service connects, and the broker replays retained messages on every
(re)connect, so the device list and the last states are back after a
restart.

zigbee2mqtt retains a device's state only when the device's `retain` option
is on, so after a restart the gateway knows most devices and not their
state: such an entity is sent with `state: "unknown"` and `available: true`
until the device next reports. To shorten that, the zigbee2mqtt source asks
once for the state of each device that can answer: one message
`{"<property>": ""}` on `<base>/<name>/get`, which makes zigbee2mqtt read
the value from the device and publish its state as usual. A get only reads.
It is sent only when all of this holds:

- `mqtt.publish_allowed` is on (a read-only gateway publishes nothing);
- the entity is a light, switch, fan or cover whose state (or position) the
  device declares readable on request (zigbee2mqtt access bit 4), it is
  controllable under `home.control`, and its state is still unknown;
- the device runs on mains (it neither reports a battery nor names one as
  its power source), has no lock, and zigbee2mqtt has not reported it or
  the bridge offline.

Battery devices, sensors and locks are never asked and stay `unknown` until
they report. Each device is asked at most once per run of the gateway (again
only after zigbee2mqtt reported it offline and then online, or when the ask
could not be sent), one device at a time, four a second, at `mqtt.qos`
raised to at least 1 and never retained. The asks are not taps or agent
commands: they are not audited and count against no command limit. Turning
`retain` on for a device in zigbee2mqtt makes its state survive a restart
with no ask at all.

Commands need `mqtt.publish_allowed`. Without it every entity is read-only:
it is sent with `controllable: false`, clients draw it without controls, and
a command is answered `not_controllable`. Commands go through the same MQTT
connection as the MQTT tool, with `mqtt.qos` (raised to at least 1 so the
broker acknowledges), never retained. `mqtt.approval` does not apply to
taps: the tiers are their safety policy. It does apply to the agent's
direct-tier commands (see "The Home tool").

#### The entity node

```json
{"type": "entity", "entity": "light.kitchen_ceiling", "label": "Ceiling", "show": "auto"}
```

`entity` is required: `^[a-z_]+\.[a-z0-9_]+$`, at most 96 characters.
`label` (optional) replaces the device's name on screen; `show` is `auto`
(default), `toggle`, `slider`, `value` or `buttons`. It is a leaf and takes
the common props (`id`, `tone`, layout). An id the gateway does not know is
still a valid scene; it is sent as unavailable. The agent's guide `home`
says when to use `entity` rather than an `action` with `mqtt`.

Icon, style and controls (home contract v1.8). Three optional properties
say how the client draws the device. The gateway only validates them (each
is one of a closed list, anything else is refused) and stores the scene as
written; what they look like is the client's.

```json
{"type": "entity", "entity": "switch.coffee_machine", "label": "Coffee", "icon": "cup", "style": "tile"}
```

- `icon` replaces the picture the client picks from the device's kind. One
  of `bulb`, `pendant`, `plug`, `cup`, `tv`, `speaker`, `sofa`, `bed`,
  `car`, `garage`, `door`, `lock`, `shield`, `thermo`, `fan`, `blinds`,
  `drop`, `bolt`, `washer`, `tree`, `gauge`, `sparkles`, `play`
  (`surface.EntityIcons`). The client owns the artwork and still colours
  it by the device's state. A client that does not know a name draws its
  automatic icon.
- `style` is how much room the device takes: `auto` (default), `rows`,
  `dense`, `tile` or `pill`.
  - `rows`: a full row with the device's controls.
  - `dense`: one short line: icon, name, state and a small control (a
    switch, a lock chip, a thermostat's − and +, a cover's up, stop and
    down, a scene's play button, an alarm's HOME and AWAY, a binary
    sensor's dot). A light's or fan's line is itself the level slider.
  - `tile`: a square for a wall display: icon, state, name, and a level
    bar for a dimmable device. A tap is the device's primary action;
    press and hold opens a card with the full controls. Put tiles in a
    `grid`.
  - `pill`: a chip: icon, short label, value. A tap is the primary action
    (toggle, run, lock or unlock, open or close); press and hold opens the
    card when the device has more than one option. A sensor does nothing
    on a tap. Put pills in a `stack` with `axis` `"h"`.
  - `auto`: the client picks `rows`, `dense` or `pill` from the room the
    node gets. It never picks `tile`.
- `control` picks the controls of a full row: `default` (the row is the
  level slider; a thermostat is a drag scale from its lowest to its
  highest setting with the reading and the target marked; a cover has up,
  stop and down buttons) or `classic` (a bar under the row, a − / +
  stepper, OPEN / STOP / CLOSE).

None of them changes what a tap sends or who may send it: every style
sends the same `entity_command` frames as a row, the tiers, confirmations
and codes below apply unchanged, and a thermostat drag sends one command
when it is released. A client older than v1.8 ignores the three properties
and draws its usual row.

#### Who is shown what

A client gets entity state only when it is an owner connection, renders the
surface (`surface.v1`) and declares `"entities"` in `client_hello.capabilities`,
or a household member's connection with home on and devices granted, which
is shown only the granted ones ("Member home screen and devices").
Other connections never receive device names or states and cannot send
commands (their commands are answered `denied`). A client is shown the
entities on the visible nodes of the home screen (home clients; hidden and
dismissed tiles do not count) and of the ONE session the connection has
open now, its active session (canvas and pinned widgets that are not
hidden). The active session is the one the connection last switched to
(`session_switch`), created, attached in `client_hello` or chatted in;
sessions it only watches (`session_switch` action `watch`) do not count, so
a rich client with several threads moves its active session with the thread
on screen. A change of active session sends a snapshot. On those scenes,
the entities of `entity` nodes are shown for state and for commands;
entities a metric, gauge or spark only references through `source` (see
"Live values") are shown for state only, and a tap on one is answered
`not_shown`.

Tokens without an explicit role count as owner (see `conduit token
set-role`). When such a token declares `entities`, the gateway logs a
warning once per connection: tag the token so that only a token you meant
to be an owner can switch devices.

#### `entity_state` (gateway to client)

```json
{"type": "entity_state", "snapshot": true, "entities": [
  {"id": "light.kitchen_ceiling", "domain": "light", "name": "Kitchen ceiling",
   "state": "on", "attributes": {"brightness": 62, "color_temp_k": 3000},
   "capabilities": ["on_off", "brightness", "color_temp"],
   "available": true, "controllable": true, "tier": "direct",
   "ts": "2026-01-01T10:00:00Z"}
]}
```

A snapshot (`snapshot: true`) is everything the client is shown; the client
drops what is not in it, so an empty set is sent as `"entities": []`. It is
sent after `client_hello`, after `surface_sync`, after a resync of the
registry, when the active session changes, and whenever the set of entities
the client is shown changes (a scene op on its active session or on the
home screen, a tile hidden, dismissed or removed). Otherwise changes go out as deltas
(`snapshot` absent: merge by `id`), only with the entities that client is
shown. An entity that disappears from the registry arrives as a placeholder:
`state: "unknown"`, `available: false`, `controllable: false`, `name: ""`.

Each client gets at most one `entity_state` frame per 250 ms (four a
second), holding the latest state of every entity that changed in that
time. Frames are queued without blocking. A client whose send buffer is
more than half full is skipped for the tick and owed a snapshot, so entity
frames never take the room its other frames need (a full buffer closes the
connection on any other frame); a change it missed brings a catch-up
snapshot, at most one a second. It is never disconnected for entity
traffic, but while its buffer stays over half full it gets no state, so
the client may briefly revert an optimistic control until it drains. No
frame exceeds 512 KiB. A larger snapshot is sent in parts, nothing
dropped: a `snapshot: true` frame with the home tile entities first, then
the active session's (each group in id order), as far as fits, and the
rest as deltas on the following ticks; a new snapshot restarts the
sequence. A warning is logged once per client. A delta that large becomes
a snapshot. In a narrow race a
delta can briefly show an older state than the snapshot just before it; the
newer state follows on the next tick.

#### Live values

A `metric`, `gauge` or `spark` can show a device's reading instead of a
value written into the scene (home contract v1.3):

```json
{"type": "metric", "label": "Flow", "source": {"entity": "sensor.water_flow"}}
{"type": "gauge", "label": "Hallway", "min": 10, "max": 30, "source": {"entity": "climate.hallway", "attribute": "temperature"}}
{"type": "spark", "label": "Power", "source": {"entity": "sensor.desk_plug_power"}}
```

- `source.entity` is required when `source` is present and follows the
  entity node's id rule. `source.attribute` is optional: 1 to 40
  characters of `a-z`, `0-9` and `_` (the registry's own attribute-key
  rule, so any attribute an entity carries can be named); without it the
  node shows the entity's `state`. Any other key in `source` is refused.
  Only these three built-in node types take `source`; a client-declared
  node cannot have a property of that name.
- With a valid `source` the node's own value (`value` for metric and
  gauge, `values` for spark) is optional; when given, the client shows it
  until the reading arrives or while the entity is unavailable. Without
  `source`, validation is exactly as before.
- Display only. The referenced entities are shown for state (in the
  snapshot and in deltas, under the same visibility rule as `entity`
  nodes: visible home tiles plus the active session), never for commands:
  a tap on an entity only a `source` names is `not_shown`, and the raw MQTT
  guard and the Home tool are unaffected. Only an `entity` node makes a
  device controllable.
- The entity's `unit` describes its `state` only; a node bound to an
  attribute shows no unit unless the node sets `unit`.

Rounding (home contract v1.7). `metric`, `gauge`, `spark` and `entity`
take an optional `sig_digits`: a whole number from 1 to 15 (a fraction, a
string or a number outside the range is refused). The client rounds any
value that is a finite number to that many significant digits when it
draws it; the gateway only validates the property, sends readings in
`entity_state` as they are and stores the scene's own value as written.

```json
{"type": "metric", "label": "Attic", "sig_digits": 3, "source": {"entity": "sensor.attic_temperature"}}
```

- What is rounded: a live `source` reading (state or attribute, sent as a
  number or as a numeric string) and the node's own value. A metric's
  `value` is a string and is rounded only when the whole string is a
  number; `"SW 18"`, `"85%"` and `"16:16"` are left as they are.
- How: half away from zero, never in scientific notation, and digits left
  of the decimal point are never dropped (12345 at 3 is `12300`). Zeros
  are kept so the width holds while a reading ticks: 1.5 at 3 is `1.50`,
  11 at 3 is `11.0`, 9.996 at 3 is `10.0`, 0.0123456 at 2 is `0.012`, and
  0 at 3 is `0.00`.
- `metric`: the value text. `gauge`: the number drawn, not the dial, which
  follows the exact value. `spark`: the latest value shown beside the
  line; the line uses the readings as they are. `entity`: a sensor's
  numeric state in the row's readout. What assistive technology reads is
  what is drawn.
- Without `sig_digits` nothing changes. A client older than v1.7 ignores
  the property and shows the value unrounded.

History. For an entity a visible `spark` is bound to by its state (no
`attribute`), a snapshot's entry carries `"history": [numbers]`, oldest
first, at most 120 points: the numeric readings of the state the gateway
has seen. Deltas never carry it, nor do entries for attribute bindings,
and it is omitted when empty. The gateway records a reading only when the
state parses as a finite number, the entity is available, and the value
differs from the last one recorded. Recording starts when a spark first
references the entity (from the reading at that moment) and continues
while one does: the sparks on visible home tiles (also while no client is
connected, so a kiosk that reconnects finds its trend) and on each
entities client's active session, refreshed at least once a second. That
periodic refresh reads only scenes already in memory: it never loads a
session or the home screen from the database, so a session not in memory
(or a home screen not yet loaded since the start) contributes no sparks
until a snapshot brings it in. A snapshot is also sent when a spark bound
to the state is added for an entity the client is already shown (or a
spark moves from an attribute to the state), so its history arrives at
once; removing one sends nothing. An
entity no longer referenced is kept 15 minutes, so a tab switch does not
lose it, and then dropped. At most 256 entities are tracked; beyond that
the least recently referenced one that is not currently referenced makes
room, and when all are referenced the extra sparks get no history (they
still get live values). History is in memory only: after a restart every
series starts again from the current reading. It counts toward the
512 KiB frame cap: an entry that fits only without its history is sent
without it, never dropped, and the parts of an oversized snapshot sent as
deltas carry none.

Areas. An entry may carry `"area": "Kitchen"`: the room the source puts
the entity in, cleaned like names (controls and invisible characters
removed, at most 80 characters) and omitted when unknown. Home Assistant
gives the entity's own area, else its device's; renaming an area in Home
Assistant reaches clients as a delta after the registry refresh that the
area event triggers. Mappings take an optional `area`; zigbee2mqtt
devices have none. The Home tool's `list` filters on it (`area`, exact
name) and shows it, like names, inside its untrusted-output envelope.

With no `source` in any scene and no area, `entity_state` frames are byte
for byte what they were before.

#### `entity_command` (client to gateway) and `entity_result`

```json
{"type": "entity_command", "request_id": "ec_1", "entity": "light.kitchen_ceiling",
 "action": "turn_on", "value": {"brightness": 40}}
```

```json
{"type": "entity_result", "request_id": "ec_1", "entity": "light.kitchen_ceiling", "ok": true}
```

`request_id` is 1-64 characters of letters, digits, `_ . : -`. `action` is
one of `turn_on`, `turn_off`, `toggle`, `set`, `open`, `close`, `stop`,
`lock`, `unlock`, `arm`, `disarm`, `run` (scenes and scripts only, no
value). `value` is absent or a JSON object of at
most 8 members, each a number, a bool or a string of at most 64 bytes, and
at most 1 KiB in all. A frame outside these bounds is answered `invalid`
(with `request_id` and `entity` echoed only when they are usable, `""`
otherwise). Checks, in order:

| Check | Answer |
|---|---|
| Home devices are off | `unavailable` (nothing recorded) |
| More than 20 frames at once on this connection, then more than 5 a second (the allowance belongs to the connection and ends with it) | `rate_limited` (nothing recorded; a rate-limited debug line) |
| Not an owner connection with the `entities` capability | `denied` (nothing recorded; a rate-limited debug line) |
| Malformed frame | `invalid` |
| Gateway draining (checked on arrival and again before acting) | `unavailable`, nothing sent |
| The entity is not on an `entity` node of a scene the client is shown (a `source` reference does not count) | `not_shown` (before anything about the entity is looked up) |
| The tool policy table answers `deny` for `home.<domain>.<action>` (`home.light.turn_on`) | `denied` |
| It answers `ask` | `denied`, with a message to ask the assistant: a tap has no turn to ask in |
| Unknown or unavailable device, or broker not connected | `unavailable` |
| Not controllable (sensor, locked and not allowed, read-only) | `not_controllable` |
| Action or value does not suit the device | `invalid` |
| Confirm needed, rate limits | see below |
| Publish failed | `failed` |
| No answer within 3 seconds (Home Assistant: 5, 9 for a scene, 20 for a lock, door, cover, alarm panel or thermostat, 40 for a thermostat mode and temperature change: see "Home Assistant") | `unavailable`, "No answer in time; it may still have gone through.", with `"no_answer": true` (v1.6), audited `timeout_unknown` |

`no_answer` (contract v1.6) is `true` only on that last row: the outcome is
unknown and the device may still act. It is only ever sent with `ok: false`
and `code: "unavailable"`, and is omitted otherwise, so other frames are
byte for byte what they were. A client shows "No answer in time. It may
still have gone through." instead of its text for `unavailable` ("Device
offline"), drops any optimistic state as for a failure and waits for
`entity_state`; without the field (older gateways) nothing changes.

The policy table is enforced here even while the tool policy is otherwise in
shadow mode, as for direct MQTT publishes; with `tool_policy.mode: off` it
does not apply. Both `ask` and `deny` refuse a tap, so a
`tool_policy.default` of `ask` refuses every tap; at startup the gateway
logs one warning when the table refuses any home class and names the fix,
`"home": "allow"` in `tool_policy.classes`. `allow` only lets the tap
reach the commander: the confirm and locked tiers, the allow list and the
disarm code still apply.

Two-step commands. Every command on a `confirm` or `locked` entity, and every
`unlock`, is first answered

```json
{"type": "entity_result", "request_id": "ec_2", "entity": "cover.garage_door", "ok": false,
 "needs": "confirm", "prompt": "Open “Garage door” (cover.garage_door)?", "confirm_token": "ct_..."}
```

and carried out when the client re-sends the same entity, action and value
with a new `request_id` and that `confirm_token`. `disarm` always answers
`needs: "code"`, and the re-send carries the typed `code` as well. A token is
bound to the connection, the device, the action and the value, is single use
and expires after 60 seconds; a mismatch or an expired token gets `needs`
again with a fresh token. Tokens of a connection are dropped when it closes.
`prompt` is written by the gateway from the registry's name and the id,
never from the node's label.

`arm` (contract v1.2) asks for a confirmation like every locked-tier command
and is carried out without a code. When the panel answers that it needs a
code to arm (a Home Assistant panel with `code_arm_required`), the result is
`needs: "code"` with the prompt `Enter the code to arm “House alarm”
(alarm_control_panel.house)` and a fresh token bound to the same
connection, device, entity, action and value; the re-send with that token
and the typed `code` is carried out with the code. A changed value or an
expired token starts over with a fresh confirmation.

A code is used only with a token issued by a `needs: "code"` step for that
connection, device, entity, action and value. A code sent with a
confirmation token, or with none, is ignored: an arm then runs as a plain
confirmed arm (no code reaches the panel) and a disarm is asked for its
code again. A code token is never accepted as a confirmation, nor for
another action.

After 5 wrong codes in 10 minutes for one alarm (disarm and arm-with-a-code
count together) every command to it that carries a code is refused
(`rate_limited`) for 5 minutes: disarm, and an arm that needs a code. An
arm on a panel that needs no code is never blocked. Only a successful
disarm clears the count (a panel may accept any code on arm). At most one
command with a code runs per alarm at a time (another is `rate_limited` at
once, its token kept), and each reserves its attempt in the count before
it runs, given back unless the code was wrong, so the limit holds however
slow the panel is and however many connections try. The code is used for
that one command only: it is never logged, audited or stored, and the
frame's own `String`/`LogValue` leave it out.

Rate limits: per entity 5 commands at once then 60 a minute, 20 at once and
300 a minute across all entities (configurable under `control.rate`);
confirmation requests 10 at once then 30 a minute per connection. A refused
command is `rate_limited`.

The state change itself arrives as `entity_state`, not in the result.

#### Audit

Every decision from a capable owner connection, refused or carried out,
writes a log line (entity, action,
tier, result, client; the underlying error at warn for failures; never a
value or code) and a record in the tool policy decision log with class
`home.<domain>.<action>` (`home.invalid` for a frame without a valid entity
or action), origin `tap`, tool `entity_command` and target the entity id.
`decision` is the table's answer; the outcome leads `purpose`:
`result=<outcome> action=<action> tier=<tier> entity="<id>" client="<name>"`,
gateway fields first and the entity id and client name last, `%q`-quoted.
Outcomes are `ok`, `needs_confirm`, `needs_code`, `wrong_code`,
`code_lockout`, `timeout_unknown` (no answer in time: the device may have
acted), `busy` (too many slow Home Assistant commands in flight on the
connection), `draining`, `policy_deny`, `policy_ask` or a result code.
Frames over the per-connection rate and frames from connections that may
not command are not recorded, so a client cannot push real decisions out of
the log; the rate bounds how many invalid frames an owner can get recorded.
The code and the confirmation token are `entities.Secret` values in both the
frame and the commander's request: printing, logging or encoding either
struct shows `[redacted]`.

#### The Home tool (agent)

The `Home` tool lets the assistant see the registry and, with approval
where the tier asks for it, operate devices. It is registered only with
`home.enabled` and, like every tool, is off unless the owner lists it:

```json
"tools": {"enabled_tools": ["Canvas", "Widget", "Home"]}
```

Actions: `list` (filters `domain`, `area`, `controllable_only`, `query` on
name or id; `limit` default 50, max 200; sorted by id; says how many
matched and how many were returned), `get` (`entities`: 1-20 ids, each the
contract's `entity_state` entry), `act` (`entity`, `command`, optional
`value`: the contract's actions and values except `disarm`; the tool's own
`action` parameter picks the tool action, so the device action is
`command`) and `describe` (static help: commands and values per domain, the
tiers and what needs approval, and that an `entity` node is the way to put
a control on screen). Output is one JSON object per line and the whole
result is wrapped in the untrusted-content envelope
(`tools.untrustedOutputTools`): device names, areas and sensor text come
from the broker and are data, not instructions.

`act` is checked in this order (`internal/tools/home/home_act.go`): a
malformed request, then `disarm` (always refused: the user disarms in the
app, with the code), then the command is validated and frozen against the
registry (`Commander.Prepare`: unknown, offline, not controllable and
invalid commands are refused and nothing is sent; `toggle` becomes the
explicit `turn_on`/`turn_off` it means now), then the tier:

| Tier | Interactive turn | Non-interactive turn (cron, heartbeat, sub-agent, automation token) |
|---|---|---|
| `direct`, topic exempt in `mqtt.approval` | sent at once (not for a turn resumed after a restart or any wake: those need approval) | refused (needs approval, which fails closed) |
| `direct`, not exempt | owner approval | refused (approval fails closed) |
| `confirm` | owner approval, exemptions ignored | refused (approval fails closed) |
| `locked` (on `control.allow`) | owner approval, exemptions ignored | refused before asking |
| `locked` (not on `allow`) | `not_controllable` | `not_controllable` |
| `run` (a scene or script), any tier | owner approval, exemptions ignored | refused before asking |

"Exempt" is the MQTT tool's own check (`MQTTServiceStatus.PublishNeedsApproval`)
on the topic the command compiles to (`<base>/<friendly name>/set`); only
zigbee2mqtt commands have one, so entities of any other source always need
approval. The exemption only spares a live conversation the prompt (a
turn resumed after a restart keeps the owner's interactive origin but
never takes this shortcut, nor does any wake): the
same settings also serve the owner's own taps, and an owner who exempted
topics for tap buttons must not find that a scheduled job, a wake, a
sub-agent or an MCP client can switch those devices. A non-interactive
`Home act` therefore never executes anything; scheduled device control is
what the MQTT tool, with its own exemptions, is for. Approval is the MQTT tool's: `approvalgate`, a prompt in the
originating chat answered `YES <code>`, no approver or a non-interactive
turn fails closed. The prompt's text is `Commander.Prepare`'s description,
written from the registry's name and id, a fixed verb and the validated
value, never from model text. What runs after approval is the frozen
command (entity, explicit action, value) for the device it was checked
against: `entities.Request.Identity` makes the commander refuse
(`unavailable`) if the id now names another device, and it re-checks
availability, controllability, the value and the rate limits, which apply
to the agent as to taps.

Results say what happened to the command: `SENT` (it went to the device;
its new state arrives as usual, so the model is told to check before
saying it changed), `NOT RUN YET` (awaiting approval), `NOT SENT` with the
reason (`unavailable`, `not_controllable`, `invalid`, `denied`,
`rate_limited`, `refused_noninteractive`) or `NOT CONFIRMED` (`failed`).

Each call is classified for the tool policy as `home.<domain>.<command>`
with the entity as target, the class a tap on the same control has (shadow
mode, like every tool). Every `act` outcome is audited by the tap path's
audit with origin `agent`: tool `Home`, the turn's origin and session key
in the decision record's own `origin` and `session_key` fields, and
`purpose` = `result=<outcome> action=<action> tier=<tier> origin=agent
approved=<bool> entity="<id>"`. Outcomes are those of taps plus
`needs_approval`, `refused_noninteractive`, `refused_no_approver` and
`refused`.

When home devices are on and a client attached to the turn's session
declared `entities`, the Display note gets one fixed line saying so (no
entity names): live controls are `entity` nodes, and, only when the Home
tool is registered and in `enabled_tools`, that it lists and operates
devices.

After an approval, the person who approved is told "Command sent: <the
gateway's description>. The device has not confirmed it yet."; the model
was already told, in the pending result, to check the device's state
before saying it changed. Numbers in a value are rounded before the
description is written (whole numbers for brightness, percentage,
position and colour temperature, one decimal for temperatures; a
brightness, percentage or position strictly between 0 and 1 becomes 1, so
"dim to minimum" never turns a light off), so the value that runs is
exactly the one shown. A prepared command always
carries the device's identity; an agent request without one is refused.

A `Chain` result quotes its steps' output and errors, so it is enveloped
as untrusted when any step of `Home` or another tool with third-party
output (or a nested `Chain`) left either, skipped or not.

#### Raw MQTT actions and home devices

An `action` node's fixed MQTT publish (see "When a tap is a direct
publish") would otherwise get around the entity tiers. With a zigbee2mqtt
source the direct path fails closed under the configured base topic: the
publish goes out only when `entities.Z2M.CheckRawPublish` allows it
(`internal/entities/z2m_raw.go`, called by
`gateway/rich_client_entities_guard.go`; the phase-0 hook is
`actionMQTT.guard(topic, payload)`). All of these must hold:

- the topic is `<base>/<friendly name>/set` (a JSON object payload) or
  `<base>/<friendly name>/set/<property>` (the bare value; one path
  segment);
- a device list has arrived, the device is in it and every entity derived
  from it is in the registry (a device the registry holds only in part,
  because it was full, cannot be judged);
- no entity of the device, read-only or not, has a tier other than
  `direct` (a lock whose state is read-only, or a cover beside a light,
  refuses the whole device);
- the device has at least one commandable entity, and every commandable
  entity is controllable (a lock not on `allow` is not; nothing is while
  `mqtt.publish_allowed` is off). Sensors (a plug's power meter, a
  switch's temperature, a battery) are not commandable and do not count;
- every key set is a property those entities govern (their settable
  `state`/`state_<gang>`, `brightness`, `color_temp`, `position`), or
  `transition`. Anything the entity model does not map refuses: a garage
  opener's `trigger`, a thermostat's `occupied_heating_setpoint` or
  `system_mode`, `power_on_behavior`, `child_lock`; so does a payload that
  is not one JSON object. Values are not range-checked here (zigbee2mqtt
  and the device do that), only keys.

Everything else under the base topic is refused: bridge requests
(`<base>/bridge/...`: permit joining, removing or renaming devices),
devices zigbee2mqtt has not announced or the source derives nothing from,
`/get`, state and availability topics (a message there would forge the
state the entity controls show, or be stored and applied when the device
is announced), and everything before the first device list. The client
gets `mqtt_refused`, told to use the device's own control; the audit
record's `result=` is the precise reason: `guard_no_device_list`,
`guard_bridge`, `guard_unknown_device`, `guard_not_set_topic`,
`guard_partial_registry`, `guard_non_direct`, `guard_no_commandable`,
`guard_not_controllable`, `guard_unmapped_key` or `guard_invalid_payload`.
Topics outside the base topic are left to the exemption gate as before.
The guard covers one zigbee2mqtt instance, the one at
`home.zigbee2mqtt.base_topic`; another instance on another base topic is
outside it.

#### Health

`GET /api/status` has a `home` check while home devices are on:
`crit` when the MQTT broker is disconnected (only when MQTT is in use:
zigbee2mqtt or mappings are configured, or no Home Assistant source is
enabled, `HomeConfig.NeedsMQTT`) or the registry's dispatcher
has stopped; `warn` when, under the same condition, the MQTT sources are
read-only (`mqtt.publish_allowed` off) or when a
zigbee2mqtt source is configured and no device list arrived within 60 s of
startup; `ok` otherwise (also during those first 60 s, with "waiting for
the zigbee2mqtt device list"). The detail has counts only (entities,
available, controllable) and the age of the last message on the sources'
topics, never a device name.

With Home Assistant configured the check also covers it (with both sources
the level is the worse of the two, and the detail has a part per source,
`mqtt: ...` and `home assistant: ...`): `crit` when Home Assistant rejected
the token, the source failed to start or its transport stopped, it has not
connected within 60 s of startup, or its WebSocket has been down for more
than 60 s; `warn` when states come from the REST fallback (read-only), a
registry change has waited more than 30 s for a refresh, registry elements
were dropped, or the URL is plain `http`. `read_only` is named in the
detail but does not warn. Its detail has counts only:
entities taken, skipped by reason, zigbee2mqtt devices Home Assistant also
knows, reconnects; never a name or the URL's host. Without MQTT sources the
broker is not part of the check.

#### When the broker is down

Sources keep the last state they saw; zigbee2mqtt's own availability and
bridge state mark devices unavailable when it reports them. A command while
the broker is not connected is answered `unavailable` and nothing is queued
or retried. Mapped sensors with `stale_after` turn unavailable when their
topic goes quiet. After a reconnect the retained messages bring the state
back; the state the gateway already held is kept meanwhile, so nothing turns
`unknown` over a reconnect.

#### Home Assistant

A Home Assistant source reads entities over Home Assistant's WebSocket API
and calls its services for commands (`internal/entities/ha` decides,
`internal/haclient` talks to Home Assistant, the wiring is
`internal/gateway/rich_client_entities_ha*.go`). It needs no MQTT.

```json
"home": {
  "enabled": true,
  "home_assistant": {
    "enabled": true,
    "url": "https://homeassistant.example.com:8123",
    "token": "${HA_TOKEN}",
    "zigbee": "zigbee2mqtt",
    "domains": ["light", "switch", "fan", "cover", "lock", "climate", "alarm_control_panel", "binary_sensor", "scene", "script", "sensor"],
    "exclude": ["sensor.*_linkquality"],
    "include_diagnostic": false,
    "max_entities": 2000,
    "read_only": false
  },
  "control": {"allow": ["lock.front_door", "alarm_control_panel.house"]}
}
```

| Key | Meaning |
|---|---|
| `enabled` | Turns the source on. |
| `url` | `http` or `https` with a host, no user info, query or fragment, e.g. `https://homeassistant.example.com:8123`. Write it literally in config.json, not as `${HA_URL}` (which would be expanded): the URL decides where the token and every command are sent, and config.json is protected from the agent's file tools (only `update_config`, which refuses this key, changes it), while an environment variable or the `secrets_file` is not. An `http` URL sends the token and every command unencrypted: the gateway logs one warning at startup and the health check warns. |
| `token` | A Home Assistant long-lived access token. Write `${HA_TOKEN}` and put the value in the environment or `secrets_file`. Required when enabled. The gateway never writes the config file from its parsed copy, so the file keeps exactly what you wrote; a token equal to the redaction marker `[redacted]` is a startup error. |
| `ca_file` | Extra PEM CA for a Home Assistant with a private CA. Certificates are always verified. |
| `zigbee` | `zigbee2mqtt` (default): entities of devices Home Assistant discovered from zigbee2mqtt are skipped, so the zigbee2mqtt source stays their command path and no Zigbee device appears twice. `home_assistant`: they are taken; only allowed without `home.zigbee2mqtt` (both would show every Zigbee device twice, under two ids; startup fails naming both keys). |
| `domains` | Narrows the domains taken (default: all of light, switch, fan, cover, lock, climate, alarm_control_panel, binary_sensor, button (UniFi Access doors only), scene, script, automation, sensor). |
| `exclude` | Entity id globs (`a-z 0-9 _ . *`) never taken. |
| `include_diagnostic` | Also take `entity_category: diagnostic` entities. |
| `max_entities` | At most this many entities (default 2000, at most 4000), taken in domain order (light, switch, fan, cover, lock, climate, alarm_control_panel, binary_sensor, button, scene, script, automation, sensor), then by id. |
| `read_only` | Show states only: the source is built without a command path, so every Home Assistant entity is `controllable: false`. |
| `priority`, `name` | Registry priority and source name. With `priority` 0 (the default) the source ranks below the MQTT sources, so an id both report keeps zigbee2mqtt or a mapping as its command path. |

Skipped: disabled and hidden entities, `entity_category: config` (and
`diagnostic` unless `include_diagnostic`), excluded ids, ids the registry
cannot hold, and with `zigbee: zigbee2mqtt` every entity of a
zigbee2mqtt-discovered device. When Home Assistant's registries could not
be read completely, entities whose registry entry or device is missing are
not taken (fail closed). The health detail counts each reason and how many
zigbee2mqtt devices Home Assistant knows; nothing joins the two sources'
ids.

Commands need the WebSocket. While it is down the gateway polls
`GET /api/states` every 30 s so tiles are not blind, but every Home
Assistant entity is then `controllable: false` (only the socket delivers
the registry events that tell when an id moved to another device).
Reconnects use backoff from 1 s to 60 s with a full resync. A token
Home Assistant rejects (`auth_invalid`) stops the source for good: it is
logged once at error, the health check is `crit`, and nothing retries
until the config is fixed and the gateway restarted (Home Assistant bans
clients that keep failing).

Registry changes: when Home Assistant reports that an entity (or its
device) changed in its registry, that entity takes no commands
(`unavailable`) until the registries have been fetched again, normally
within seconds. If a refresh does not land within 30 s the health check
warns.

Alarm codes. `disarm` always asks for the code; `arm` asks for it when the
panel needs one (see the two-step commands above). A failed disarm that is
not a transport failure, a missing service or a rejected token counts as a
wrong code, whatever Home Assistant said: an integration that rejects
codes with unstructured errors cannot be told apart from one that rejects
a wrong code, and counting it is what stops guessing. The trade-off,
stated plainly: with such an integration 5 failed disarms in 10 minutes
lock the alarm's coded commands (disarm, and an arm that needs a code) out
for 5 minutes even when nobody typed a wrong code. (For arm only Home
Assistant's structured wrong-code answer counts.) Only the gateway's taps are locked out: the
panel's own keypad and the Home Assistant app are unaffected. The agent
can never supply a code: its `disarm` is refused, and an `arm` that needs
a code is refused with the advice to arm it from the app.

Slow commands. Home Assistant answers a service call for a lock, cover,
alarm panel or thermostat only once the device has acted, which can take
many seconds. These commands get 20 s (the tap's and the agent's), and a
thermostat change of both mode and temperature, which is two service calls,
40 s; a scene, which waits for its member devices, 9 s; every other Home
Assistant command 5 s; zigbee2mqtt publishes keep 3 s. The gateway's
budgets and haclient's own call deadlines come from one table
(`ha.CallClassOf`). A command that gets no answer in time
is answered `unavailable` with "No answer in time; it may still have gone
through." and `"no_answer": true`, and audited `result=timeout_unknown`: the device may have acted. The client contract is unchanged: the client reverts an
optimistic state after 3 s without a confirming `entity_state`, and for a
lock, cover or alarm control it stops waiting for the `entity_result` after
10 s and shows "No answer from the gateway". The gateway sends the
`entity_result` as soon as Home Assistant answers, even after those 10 s;
the client then ignores it, and the state change still arrives as
`entity_state`, which the client applies whenever it comes. Slow commands (scenes included) have
their own bound of 4 in flight per connection, apart from the 8 shared by
the other control frames, so they can never fill that one; a fifth is
answered `rate_limited` instead of running on the connection's read loop.

Policy. Home Assistant entities go through the same tool policy classes
(`home.<domain>.<action>`), tiers, allow list, confirmations, codes and
rate limits as every other entity. For the Home tool they have no MQTT
topic, so the MQTT approval exemption never applies: every agent command
to them needs the owner's approval (and a locked one a live conversation).

##### Scenes and scripts

Home Assistant scenes (`scene.*`) and scripts (`script.*`) are entities
(home contract v1.5). They are taken like any other domain: in the default
`domains`, subject to `exclude`, `max_entities` (taken after the device
domains and binary sensors and before sensors) and the hidden, disabled and
category rules.

| Domain | `state` | attributes | capabilities |
|---|---|---|---|
| `scene` | always `idle` | `last_run` (RFC 3339 UTC, when known) | `run` |
| `script` | `running` (Home Assistant `on`) / `idle` (`off`) | `last_run` (RFC 3339 UTC, when known) | `run` |

A scene's Home Assistant state is the time it was last activated; when it
parses it becomes `last_run`, otherwise (`unknown`: never activated) it is
left out and the scene stays available. A script's `last_run` comes from
its `last_triggered` attribute. `unavailable` makes either unavailable. No
other Home Assistant attribute is passed on (not a scene's member
entities, not a script's fields or mode).

The only action is `run`, with no `value` (a value, and `turn_on`,
`turn_off`, `toggle` or anything else, is `invalid`; `run` on any other
domain is `invalid`). The gateway calls `scene.turn_on` or `script.turn_on`
with `entity_id` alone: never variables, a transition or any other data. A
script that is already running is still sent `run`; Home Assistant decides
by the script's own mode. A running script cannot be stopped from a tile.
`ok: true` means Home Assistant accepted the call: `script.turn_on` answers
once the script has started, not when it finishes, and `scene.turn_on` once
the scene's states have been applied, so it waits for the scene's devices
(a lock, a cover, one that does not answer). A scene gets 9 s (under the
client's 10 s busy release) and counts as a slow command (the per-connection
bound of 4 below); a script gets the ordinary 5 s. A scene that takes
longer is answered "No answer in time; it may still have gone through." Nothing is predicted: there is no
optimistic state, and a script's `running`/`idle` arrives as
`entity_state`.

Tier. Both domains are `confirm` by default: what a scene or script does is
opaque to the gateway, and it may move a lock or open a door. A tap answers
`needs: "confirm"` with the gateway's prompt, `Activate “Movie night”
(scene.movie_night)?` or `Run “Goodnight” (script.goodnight)?`, then the
usual token flow. They stay `confirm` when `control.tiers.confirm` is
replaced without naming them. The owner can make one `direct` (it runs on
the tap) or `locked` (read-only unless on `control.allow`):

```json
"control": {
  "entities": {"scene.movie_night": {"tier": "direct"}},
  "tiers": {"locked": ["lock", "alarm_control_panel", "script"]}
}
```

Policy classes `home.scene.run` and `home.script.run` (the startup warning
probes both when Home Assistant is configured); every outcome is audited
like any command. The agent (`Home` tool, `command: "run"`) always goes
through the owner's approval, whatever the tier (a `direct` scene
included), and is refused outright from a non-interactive turn. A
`metric`, `gauge` or `spark` may reference a scene or script through
`source` (display only, as for any entity).

Upgrade note: an existing install whose `home_assistant.domains` is unset
takes scene and script entities after upgrading. They reach a client only
when a scene node references them, so screens do not change by themselves,
and a client that does not know these domains draws them read-only. Near
`max_entities` they can displace sensors (not binary sensors). To
keep them out, list `domains` explicitly or add `scene.*` and `script.*` to
`exclude`.

##### Automations

Home Assistant automations (`automation.*`) are entities too (home contract
v1.9), under the same rules as scenes and scripts: in the default
`domains`, never granted to a member, `confirm` unless the config names the
domain or the entity otherwise.

| `state` | attributes | capabilities |
|---|---|---|
| `on` (enabled) / `off` (disabled) | `last_triggered` (RFC 3339 UTC, when known), `current` (runs under way) | `on_off`, `run` |

`turn_on`, `turn_off` and `toggle` enable and disable it; `run` triggers it
now (`automation.trigger`), all with `entity_id` alone. The agent's rules
for `run` apply to all of them: always the owner's approval, and never from
a non-interactive turn.

The gateway also asks Home Assistant for each automation's configuration
and keeps two lists of ids from it: what starts the automation and what it
acts on. Nothing else of the configuration is kept, logged or sent, and
the lists hold only entities the gateway itself takes. Only clients that
show the owner's house view are sent them ("House view" below). Home
Assistant tells configurations to administrators only: with another token
the gateway logs that once and the automations have no lists.

##### UniFi Access doors

Home Assistant's `unifi_access` integration has no lock entity. A door is a
button that lets the door open for the time set in UniFi Access, and a
binary sensor for its position. The gateway takes that button as the door
(home contract v1.10):

| | |
|---|---|
| `id`, `domain` | the button's (`button.*`), `button` |
| `name` | the door's, or the owner's own name for the button |
| `state` | `open`, `closed`, or `unknown` without a sensor that can be read. Never `locked`: Home Assistant does not know |
| `capabilities` | `unlock` |

`unlock` presses the button once (`button.press`, `entity_id` alone). It is
the only action, and nothing is predicted: an `ok` says that Home Assistant
took the press. A client says "Unlock sent" and then shows the state.

A door is treated as a lock, in code: tier `locked` whatever the
configuration says (naming `button` in a weaker tier is a startup error),
controllable only when its id is in `control.allow`, a confirmation for
every tap, never granted to a household member, and for the agent only with
the owner's approval in a live conversation. The policy class is
`home.button.unlock`.

No other button is taken: which one is a door goes by the entity registry
(platform, unique id and device), never by a name, and a button the
registry does not list is not one. The integration's switches for
evacuation and lockdown, which open or lock every door at once, are not
taken either, nor are its lock rules. A door's position sensor stays an
entity of its own, but the house view's picker offers the door only.

Upgrade note: a `home_assistant.domains` that is set needs `button` for
doors. The evacuation and lockdown switches were ordinary switches before
and are gone. A client that does not know the domain draws a door
read-only.

The custom integration `hass-unifi-access` goes by the same platform name.
There a door is a lock (`lock.*`), and it is taken as one:

| | |
|---|---|
| `state` | `locked` or `unlocked`, as Home Assistant has it |
| `attributes.door` | `open` or `closed` from the door's position sensor; absent when that is not known |
| `capabilities` | `unlock`, not `lock`: UniFi Access locks the door again by itself, and the integration ignores `lock` |

A client that sees `unlock` without `lock` offers only to unlock, also
while the door is unlocked. Everything else is as for any lock, and the
switches of this integration are not taken either.

A `cover` carries its `device_class` as an attribute from v1.10 on
(`garage`, `gate`, `blind`...), when Home Assistant gives one: a client
tells a garage door from a blind by it. Before that it had only the id to
go by.

### Icons

An `icon` node draws a symbol by `name` in the client's own artwork (`size`
`s` to `xl`, optional `label`; default colors unless `tone` is set).
`metric` and `kv` pairs take `icon` too, drawn beside the value. The names
are a closed list (`surface.WeatherIcons`), so an unknown one is refused
before it reaches a client: `clear-day`, `clear-night`,
`partly-cloudy-day`, `partly-cloudy-night`, `cloudy`, `fog`, `haze`,
`smoke`, `drizzle`, `rain`, `heavy-rain`, `showers-day`, `showers-night`,
`thunderstorm`, `snow`, `sleet`, `hail`, `wind`, `tornado`, `hurricane`,
`hot`, `cold`, `sunrise`, `sunset`, `humidity`, `umbrella`, `rainbow`,
`moon`.

A `list` node's actions and items take their icon from a second closed
list (`surface.ListIcons`, see Lists), not from this one.

### HTML

An `html` node carries the agent's own HTML and CSS (`value`, up to 100,000
characters; a fragment or a whole document) for layouts and interactive
screens the other nodes cannot express. It is as tall as its content, or
scrolls inside `height`.

- `scripts: true` lets the page's own inline scripts and event handlers
  run. Without it the page is static.
- `images` lists pictures as `[{name, path | url}]`. The gateway stores
  each one exactly as it does for an `image` node (sandbox check for
  `path`, SSRF guard for `url`) and fills in `media` and `media_type`. The
  markup shows one with `<img src="media:NAME">`; the client answers that
  address from the gateway's media store with its own token. They count
  toward the limit of 24 pictures per scene.

The gateway bounds the size and passes the markup through unchanged.
**Containment is the client's job**, and a client that renders `html` must
do all of this (Aegis does):

- nothing is fetched from the network, with or without scripts: a content
  policy of `default-src 'none'` that allows only inline styles, `data:`
  and `media:` images, `data:` fonts and, when `scripts` is set, inline
  scripts. No `connect-src`, so no fetch, XHR, WebSocket or beacon; no
  frames, no `<base>`, no form submission;
- page scripts are off entirely unless `scripts` is set;
- no navigation: every navigation after the first load is refused. A link
  to an `http`/`https` address opens in the user's browser; from a page
  with scripts the user is asked first, with the full address shown,
  because a script can follow a link by itself and the address could
  carry what is on the page;
- no bridge from the page to the app or the agent, no camera or
  microphone, no cookies or storage shared with anything else.

What scripts can still do: use the device's CPU and memory, and read
whatever the agent put in that page. So a page with `scripts` should not
embed text copied from an untrusted source as markup.

The client supplies the page's starting look (transparent background, its
own text color and font) and CSS variables for its theme: `--text`, `--dim`,
`--faint`, `--accent`, `--info`, `--ok`, `--warn`, `--crit`, `--line`,
`--panel`. A client without a web view shows a placeholder.

```json
{"type": "html", "scripts": true,
 "images": [{"name": "chart", "path": "charts/restarts.png"}],
 "value": "<style>.card{border:1px solid var(--line);padding:12px}</style><div class=\"card\"><img src=\"media:chart\"><button onclick=\"this.textContent='3 of 3 pods ready'\">Show status</button></div>"}
```

### Links

Any node takes `href`: a full `http` or `https` address the client opens
in the user's browser when the node is activated. A `link` node is a line
made for it (`label`, `href`, optional `detail` for the source or date).
`timeline` events, `status_list` items and `kv` pairs take their own
`href`, a `table` takes `row_links` (one per row, `""` for none), and
Markdown links work as written.

```json
{"type": "link", "label": "Acme ships the alpha", "href": "https://news.example.com/acme-alpha", "detail": "Example News, today"}
```

The gateway rejects anything that is not absolute http or https (no
`file:`, `javascript:`, custom schemes, credentials in the host or
relative paths). A client must apply the same check before opening an
address and must hand it to the system browser, not load it itself.

### Images

An `image` node shows a picture: PNG, JPEG, GIF, WebP, TIFF or SVG, up to
20 MB. The agent gives `path` (a file inside its sandbox; relative paths
resolve from the workspace) or `url`, plus `alt`, an optional `caption`,
`fit` (`contain`, the default, or `cover`) and the usual layout properties
(`height` bounds it).

```json
{"type": "image", "path": "charts/latency.png", "alt": "p99 latency, last hour", "height": 320}
```

A scene is JSON and a picture is not, so the gateway copies the bytes into
its media store (`<data_dir>/media`, files named by the hash of their
content) and sends the client a node carrying `media` (the store id),
`media_type` and, when it can read them, `w` and `h`. The client fetches
`GET /api/media/<id>` with its token.

- A `url` is fetched by the gateway through the same SSRF guard as
  WebFetch, at the time of the tool call. The client is never sent to an
  address the agent chose.
- The type is read from the bytes, not from a file name or header.
  Anything that is not one of the six types is refused.
- An SVG is delivered as a picture: the response carries a sandboxing
  Content-Security-Policy, and a client must render it as an image (no
  scripts, no external loads).
- Fetching needs a valid token and the id. The id is a content hash, so
  it cannot be guessed without having the picture, but any token that
  learns an id can fetch that picture.
- Stored files that are older than 7 days and not used by a saved home
  tile are deleted when the gateway starts.

**Plugin tiles.** The `image` nodes of a tile or sheet the gateway draws
from a plugin's view are resolved the same way when the tile is drawn
(`surface.ResolvePluginImages`, `gateway/plugin_tiles_images.go`), by
`url` only: the client receives `media`, `media_type`, `w` and `h` and
fetches from the gateway, as for any picture. A `path`, or a `media` id
the plugin wrote itself, is not taken. A picture that cannot be shown is
replaced by a `text` node of style `caption` holding its `alt` (keeping
its `id`, `slot`, `span` and `grow`), or left out when it has no `alt`;
the tile is never an error tile for it. The gateway remembers what each
address gave (256 addresses, a day; a failure for a minute), so a redraw
fetches nothing and an unchanged tile is not sent again. The pictures of
home tiles and of sheets held open are kept by the media sweep.

### Cameras

A `camera` node shows one UniFi Protect camera: its current picture,
refreshed while the node is on screen, and its live view on a tap. It works
in a chat canvas, a home tile and a saved view.

```json
{"type": "camera", "camera": "cam0000000000000000000001", "label": "Front door", "refresh_seconds": 10}
```

| Property | | |
|---|---|---|
| `camera` | required | The camera's id, as `GET /api/cameras` and the UniFi tool's `cameras` action give it |
| `label` | optional | The caption. Without it the client shows the camera's name |
| `refresh_seconds` | optional | How often the picture is fetched again while visible, 2 to 3600. The client's default is 10 |

The gateway is the only party that talks to the NVR. A client talks to
these routes with its token, on whichever listener it already uses (plain,
TLS or tailnet). All of them need an owner token, or the token of a household
member the owner gave the cameras switch (below).

| Route | Response |
|---|---|
| `GET /api/cameras` | `{"cameras": [{"id", "name", "state", "online", "model", "offline_since", "last_detection"}], "console": {"ok", "cause", "since"}}`, by name. `state` is the NVR's word in lower case (`connected`, `connecting`, `disconnected`) |
| `GET /api/cameras/<id>/snapshot` | A JPEG of the current picture, `Cache-Control: no-store`. The gateway reuses one for `snapshot_cache_seconds`. `width=320`, `640` or `1280` asks for a smaller one, never enlarged. `quality=high` asks for a new one in the best quality the camera gives, before every other request, with `width` also `1920`, `2560` or `3840`: the picture to show while a live view starts. A camera without one gives the ordinary picture, and so does an older gateway |
| `GET /api/cameras/<id>/live/index.m3u8` | The live stream as HLS (fMP4). The playlist names the other files under the same path |
| `GET /api/cameras/<id>/live/<quality>/index.m3u8` | The same in `high`, `medium` or `low`, whatever `cameras.quality` says. Offered as `cameras.quality.v1` in `gateway_info.supports` |

`offline_since` (Unix milliseconds) is when the gateway first saw the camera
disconnected, left out when it does not know. `last_detection` is
`{"kind", "at", "active"}`: the last person, vehicle, animal or package the
camera recognized, when it began, and whether it is still under way. The
gateway reads it from the console's event feed. What it stores of that feed
is under "Detections" below; with `cameras.no_detections` it knows only what
came since it started.

#### Late pictures

The gateway asks the NVR for pictures through one queue for all cameras and
clients: evenly spaced, three at once at most, the camera with the oldest
picture first, four seconds for each, and a quick retry after a miss. It
starts at four requests a second; a 429 answer pauses it for as long as the
answer says and halves the rate, which then grows back slowly to at most
five. The camera list, the event feed and the start of a live view (which
goes first) use the same budget. A camera is
refreshed about every ten seconds until 30 seconds after the last request
for it. A client that leaves does not end the request it waited for.

A client that shows how old a picture is adds `stale=1`. It is then given
the last good picture however old it is, and these headers say the rest:

| Header | |
|---|---|
| `X-Camera-Captured-At` | When the picture was taken, in Unix milliseconds |
| `X-Camera-Age` | Its age in milliseconds, for a client whose clock differs |
| `X-Camera-State` | `ok`; `offline` when the NVR's camera list says so; otherwise why there is no newer picture: `rate_limited`, `timeout`, `auth`, `server_error`, `bad_picture` or `other`. An error carries it too |

With `stale=1` it is an error only when there is no picture at all. Without
it, a picture older than a minute and one of an offline camera are errors,
as they always were. `GET /api/cameras?stale=1` likewise answers with the
last list while the NVR is unreachable; `console` then has `ok` false, the
`cause`, and `since` when. Pictures are kept in memory only, 64 MiB at most.

The live route starts a relay on its first request: the gateway pulls the
camera's RTSPS stream from the NVR and repackages it, without transcoding,
as HLS. Its segments are half a second long, a quarter in the first second,
and most do not begin with a keyframe. A player therefore has something to
play a second after the first keyframe and is about two seconds behind the
camera, not several keyframe intervals. How long a new stream takes is mostly
the wait for that keyframe: up to five seconds with many cameras. One that is
already running is there at once, up to six seconds behind. Each
`index.m3u8` names a list of its own that begins at a keyframe. A segment that
is no longer kept answers 410: the player fell behind and should open the
stream again. Every start is logged with what it waited for (`address_ms`,
`handshake_ms`, `keyframe_ms`). The addresses of cameras whose pictures are
asked for are fetched ahead, after the pictures, and kept for an hour. The relay stops once nothing has asked for it for
`idle_timeout_seconds`, and all relays stop with the gateway. The video is
H.264 or H.265 as the camera sends it.

Each quality of a camera is a relay of its own and counts for `max_streams`.
A client that goes from one to the other without a gap has both for a
moment, and should stop asking for the one it left. At the cap, a relay that
nobody has asked for in eight seconds makes room for a new one; when every
relay is being watched the answer is 503, and a client that wanted a better
quality keeps the one it has.

The camera's sound is relayed with it when the camera sends AAC or Opus
(AAC is preferred when it sends both). Other audio codecs (G.711, for one)
would need transcoding, which the gateway does not do: such a camera, one
without a microphone and one with its microphone off in Protect play as
video only. The multivariant playlist's `CODECS` says which it is.
`cameras.no_audio` relays every camera without sound. Clients should start
a live view muted.

| Status | Meaning |
|---|---|
| 404 | No camera with this id |
| 409 | The camera is offline |
| 502 | The NVR did not answer, or the stream ended |
| 503 | Cameras are off in this gateway, the gateway is stopping, or `max_streams` relays are already running (`Retry-After`) |

The body names what went wrong in a sentence of the gateway's own: the NVR
answered too late, refused the key, limits requests, answered with an error
or sent no usable picture.

A token goes in the `Authorization` header, never in the address. A player
that cannot set headers on its own requests (AVPlayer among them) has to
fetch through the client's own HTTP stack.

A client that can draw the node declares the capability `cameras.v1` in
`client_hello`. The gateway lists `cameras.v1` in `gateway_info.supports`
when cameras are configured and the binary has the relay (build tag
`with_unifi`), and tells the agent about the node only while such a client
is attached. A client without the capability shows the node as an unknown
type. The agent places a camera with the node directly or with the UniFi
tool: `action=cameras` lists them, `action=show` with `camera` (id or name)
and `target` `chat` (the default) or `tile` puts one on the canvas or the
home screen. With `camera` `all`, or several separated by commas, it puts a
`camera_wall` there.

#### Camera wall

A `camera_wall` node is several cameras in one mosaic, one of them large.

```json
{"type": "camera_wall", "cameras": [{"camera": "cam0000000000000000000001", "label": "Front door"}, {"camera": "cam0000000000000000000002"}], "lead": "cam0000000000000000000001"}
```

| Property | | |
|---|---|---|
| `cameras` | optional | Up to 32 cameras: `camera` (the id) and `label` (a caption instead of the camera's name). Left out: every camera |
| `lead` | optional | The camera that stays large. Without it, that is the one with the latest `last_detection`, and the first one while there is none |
| `refresh_seconds` | optional | As for `camera` |

A client draws it by declaring `cameras.wall.v1`, which the gateway lists in
`gateway_info.supports` wherever it lists `cameras.v1`. Any other client is
sent a two-column `grid` of `camera` nodes in its place, the pinned lead
first. The client should hold a lead for at least 30 seconds before it
follows a newer detection. Members see it under the same rule as a `camera`
node.

#### Detections

The gateway stores what the console's event feed says the cameras
recognized, in `gateway.db`: camera, kind, start and end. The kinds are
`person` (faces too), `vehicle` (licence plates too), `animal` and
`package`. For each it takes one still a moment after it began, through the
same queue as every other picture; while the console limits requests the
still is skipped and the detection kept. Stills are JPEGs, 1280 pixels wide at
most, under `<data_dir>/camera-stills` (directory 0700, files 0600), a
directory the agent's file tools refuse.

| Config (`cameras`) | |
|---|---|
| `detection_days` | How long both are kept, 1 to 365 days (default 30) |
| `stills_mb` | Room for the stills (default 1024). The oldest go first, their detections stay |
| `no_stills` | Detections without stills |
| `no_detections` | Store nothing |

The housekeeping task `camera_detections_retention` deletes what is over
those limits once a day (docs/housekeeping.md). Backups hold the
detections, as part of `gateway.db`, and leave the stills out: they are
large, private and short-lived.

| Route | Response |
|---|---|
| `GET /api/cameras/detections` | `{"detections": [...], "next", "watched": [{"from", "to"}], "listening", "from", "to", "now", "days"}`, newest first |
| `GET /api/cameras/detections/<id>/still` | The JPEG, `width` as for a snapshot. 404 when there is none |

Query of the list: `from` and `to` (Unix milliseconds; without them the last
24 hours) find every detection that overlaps the period; `camera` and `kind`
take several, separated by commas; `limit` is 200 unless given, 1000 at
most; `before` takes the `next` of the page before. `next` is left out on
the last page. Times in the answer are Unix milliseconds.

```json
{"id": 41, "camera": "cam0000000000000000000001", "kind": "person", "kinds": ["person", "vehicle"], "start": 1767000000000, "end": 1767000012000, "still": true}
```

One console event is one detection, whatever kinds it names: `kinds` has all
of them, `kind` the first in the order above. `end` is left out while it is
under way. `end_unknown` says that the gateway lost the feed, or stopped,
before it heard the end: `end` is then when it last listened.

`watched` are the periods within `from` and `to` in which the gateway was
listening, or whose events it read from the console later (Recorded video,
below). It cannot know what happened outside them, so a client shows
those as not recorded, never as quiet.

A client declares `cameras.events.v1`. The gateway lists it in
`gateway_info.supports` while it stores detections, for the owner and for a
member with the recordings switch, and sends each of those connections a
frame when a detection is new or changed, or when it began or stopped
listening:

```json
{"type": "camera_event", "detection": {"id": 41, "camera": "...", "kind": "person", "kinds": ["person"], "start": 1767000000000, "still": false}}
{"type": "camera_event", "listening": false}
```

Frames are not repeated: after a reconnect the client asks for the list
again.

A `camera_timeline` node is a day of detections, a lane per camera:

```json
{"type": "camera_timeline", "cameras": [{"camera": "cam0000000000000000000001", "label": "Front door"}], "kinds": ["person", "vehicle"]}
```

| Property | | |
|---|---|---|
| `cameras` | optional | As for `camera_wall`. Left out: every camera |
| `kinds` | optional | The kinds to show at first. Left out: all four |

A client that did not declare `cameras.events.v1` is sent a line of text in
its place. The UniFi tool puts one there with `action=show`,
`view=timeline`.

Cameras are the owner's, and security devices: an automation token is
always refused, and so is a household member unless the owner turns the
member's cameras switch on:

```
conduit member set <name> --cameras on|off
```

It is off for every member until then, `conduit member list` shows it, and
a guest can never have it. No home entity or area grant covers a camera;
this switch is the only way. With it on, the member's token is served the
list, the snapshots and the live views (every camera the gateway relays, with sound), the member's
`gateway_info.supports` lists `cameras.v1`, and a `camera` node is drawn on
the owner's shared tiles and on the member's own home screen. Without it
the routes answer 403 and the node is shown as "Unavailable".

The switch is read from the registry on every request. Turning it off, or
disabling the member, refuses their next still and the next file of a live
view they have open, within a second or two; `gateway_info` and their home
screen are sent again without cameras. The relay itself runs on until it is
idle.

Looking back is a second switch, off until the owner turns it on, and only
of use with the first:

```
conduit member set <name> --recordings on|off
```

Without it the detections routes answer 403, `cameras.events.v1` is not
offered and a `camera_timeline` node is shown as "Unavailable", while live
views and current pictures work as before. The first page of each look back
is logged like a live view, with `action` `detections`.

Members share `max_streams` with the owner but leave one stream free: a
member cannot start the last one (with `max_streams` 1 there is nothing to
leave), and is answered 503 with `Retry-After`. Joining a stream that
already runs is always allowed.

Each live view a member opens is one line in
`<data_dir>/logs/principals.jsonl` (`event` `camera`, `action` `live`, the
camera id); stills and the list are not logged, a tile asks for them every
few seconds. Refused requests are logged with `reason` `off`, within the
per-member refusal budget.

The assistant places cameras for the owner only: the UniFi tool is not a
member tool. A member sees cameras on tiles the owner shares, or on a tile
of their own home screen that names the camera's id.

Configuration is the [`cameras`](../CONFIG.md#cameras) section. The first
live view of a camera may create an RTSPS stream for it on the NVR (the
integration API has no stream until one is asked for); the gateway logs
when it does.

#### Recorded video

The gateway plays what the console recorded. The integration API has no
recorded video, so this uses the console's own, undocumented API with a
local user of its own. Without that user everything else works and nothing
here is offered; when a console update changes that API, only this stops,
and the `cameras` line of `GET /api/status` says so.

1. On the console, add a local user that may only view, without a second
   factor.
2. Put its password in the gateway's `secrets_file`, such as
   `UNVR_PASSWORD='...'`, and set `cameras.username` and `cameras.password`
   (`"${UNVR_PASSWORD}"`). Keep the single quotes: without them systemd, a
   shell and the gateway read a backslash, `$` or `#` differently, and
   `conduit cameras probe` may sign in where the service is refused. Write no
   `export` in front: the gateway and systemd skip such a line.
3. Restart the gateway. `gateway_info.supports` then lists
   `cameras.footage.v1` wherever it lists `cameras.events.v1`: for the
   owner, and for a member with the recordings switch.

The gateway keeps one session. A sign-in the console refuses is tried
again only after 15 minutes, then ever more rarely; requests share the pace
of the other camera requests, those of a person waiting first.

| Route | |
|---|---|
| `GET /api/cameras/footage` | `{"state": "ok", "cameras": [{"id": "...", "from": 1767000000000, "always": true, "gaps": [{"from": ..., "to": ...}]}], "now": ..., "max_clip_ms": 300000}`. `from` is the oldest recording (0: none), `always` whether the camera records all the time, `gaps` what playback found missing. `state` is `ok`, `refused` (the console does not take the sign-in), `no_right` (it takes it, but the user may not see the cameras), `no_answer` or `unreadable`. A client takes a value it does not know for `no_answer`. One recording, size or picture the user may not see changes none of this: that request alone answers 403 |
| `POST /api/cameras/<id>/footage/play` | Starts a stream at a moment: `{"at": 1767000000000, "quality": "medium", "client": "a1b2"}`. `quality` is `high` (full size), `medium` or `low`; a console without smaller sizes gives the full one. `client` names the viewer: its new stream replaces its last one |
| `GET /api/cameras/<id>/footage/play/<session>/index.m3u8` | The stream, HLS with fMP4 segments, and the files it names |
| `DELETE /api/cameras/<id>/footage/play/<session>` | Ends it. It also ends 45 seconds after its last request (then 410) |
| `GET /api/cameras/<id>/footage/still?at=<ms>&width=640&client=a1b2` | A JPEG of that second, 320, 640 or 1280 wide. A newer request of the same `client` ends one that still waits with 409, so a client may ask while somebody scrubs |
| `GET /api/cameras/<id>/footage/still?at=<ms>&strip=1` | A small JPEG (320 wide) of the quarter of an hour that `at` is in, for something to show at once while somebody scrubs; `X-Camera-Captured-At` is its moment. Offered where the list has `strip_ms`, their distance. It gives way to every other camera request and may take many seconds the first time, so ask for one after the other. The gateway keeps them under `camera-stills/strip`, which backups leave out, for as long as the detections and no longer than the recording |
| `GET /api/cameras/<id>/footage/clip?from=<ms>&to=<ms>&quality=high` | The recording of up to 5 minutes as one MP4, its index first. It begins at the keyframe before `from`; `X-Camera-Captured-At` is when |

`play` answers once the first pictures are there:

```json
{"session": "...", "asked": 1767000000000, "start": 1767000000000, "skip": 1.4,
 "accuracy_ms": 250, "width": 3840, "height": 2160, "codec": "h264", "audio": true}
```

`start` is later than `asked` when nothing was recorded then: the stream
goes on at the next recording. `skip` is where `start` lies in the stream,
in seconds: it begins at the keyframe before. The client seeks there before
it shows anything (AVPlayer does not start a list that goes on and has
`EXT-X-START`), and only then plays faster than 1x. Each segment carries `EXT-X-PROGRAM-DATE-TIME`, the clock
time of its first picture; a period without a recording is an
`EXT-X-DISCONTINUITY` after which that time has moved on. The playlist is a
window of about 45 seconds that moves with the viewer: a step beyond it is a
new `play`. 404 means nothing was recorded there or later, 425 that the
moment is less than about 12 seconds ago.

The stream is made of short exports, remuxed without transcoding. An export
starts at the keyframe before the time asked for and its file does not say
when that was. The pictures it repeats from the one before are found by
comparing them, so joins lose and repeat nothing. The clock time is an
estimate: a file that is longer than asked is taken to have begun that much
early, which each join then confirms or corrects. `accuracy_ms` is how far it
may be off until then. At most four streams run at once, and nothing is kept
on disk; a clip waits in a temporary file while it is sent.

With the user set, the gateway also reads the console's past events, back to
the oldest recording or `detection_days`, slowly and once: the periods it
was not listening in then count as `watched`. The picture of such a
detection is the console's own, fetched when somebody first looks at it.

A member's stream and saved clip are logged like a live view, with `action`
`play` and `clip`.

`conduit cameras probe` measures what a console gives. The owner runs it on
the server; it is refused from the agent's shell. It signs in once and asks,
one request every two seconds and at most 18, for the cameras, the events of
the last 24 hours, 5 stills from the past, 3 exports of 10 seconds, and then
the export after the first one, one in a smaller size, a time-lapse and the
picture of a detection. For each it prints the status, the time to the first
byte and in all, the size, and the codec, resolution, length and start the
file states, and how the two exports join. Cameras are numbered in the
order of `GET /api/cameras`; the report holds no name, address or token.
Nothing is written to disk, unless `--save DIR` is given: then the stills
and clips can be opened and the clock in the picture compared with the time
asked for.

### Split-flap boards

A `flapboard` node is a split-flap message board, drawn flap by flap. It is
display only: nothing in it reaches a board. It works in a chat canvas, a
home tile, a pinned widget and a saved view, for the owner and for members.

```json
{"type": "flapboard", "rows": 3, "cols": 15, "device": "note",
 "cells": [[8, 5, 12, 12, 15, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0],
           [0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0],
           [63, 64, 65, 66, 67, 68, 69, 0, 0, 0, 0, 0, 0, 0, 62]],
 "caption": "You · since 9:41 AM"}
```

| Property | |
|---|---|
| `rows` | Required, 1 to 6. |
| `cols` | Required, 1 to 22. |
| `cells` | Required: `rows` arrays of `cols` character codes, whole numbers 0 to 71. |
| `device` | `note` (default) or `flagship`: what code 62 draws. |
| `caption` | A line under the board. |
| `detail` | Markdown for the sheet a tap opens. |

The scene carries character codes, never text, so every client draws
exactly what the board shows and no client has to wrap anything to draw
it. The codes are the board maker's:

| Code | Flap |
|---|---|
| 0 | blank |
| 1-26 | A-Z |
| 27-35, 36 | 1-9, then 0 |
| 37-42 | `!` `@` `#` `$` `(` `)` |
| 43, 44, 46, 47, 48 | `*` `-` `+` `&` `=` |
| 49, 50, 52, 53, 54 | `;` `:` `'` `"` `%` |
| 55, 56, 59, 60 | `,` `.` `/` `?` |
| 62 | a heart (`note`) or a degree sign (`flagship`) |
| 63-69 | a flap filled red, orange, yellow, green, blue, violet, white |
| 70, 71 | black, filled |

Codes 45, 51, 57, 58 and 61 are unused and drawn blank.

**Drawing it.** A client that draws the node declares the capability
`surface.flap.v1` in `client_hello`; the gateway lists it in
`gateway_info.supports` whenever the surface is on. When a put or patch
changes the cells, each changed cell flips through the codes in ascending
order, wrapping from 71 to 0, until it reaches its new code; cells stop
independently. A client animates only a node that is on screen: a change
that arrived off screen flips when the node next appears. With Reduce
Motion the client cross-fades instead.

**Older clients.** A client that did not declare `surface.flap.v1` would
skip the node, so it is sent the board as text instead
(`surface.LegacyFlapOp`): one `text` node of style `mono` with a line per
row (a filled square for a color, a heart or degree sign for 62), in a
`stack` with the caption under it when there is one. The text keeps the
node's `id` and layout properties, so a later patch by id still lands. The
stored scene is never changed, and the same rule applies to every op that
carries a scene: canvas, pinned widgets, the home screen and a member's
home screen.

**Compose.** In a plugin's tile a board may carry `compose`: a field
under the board in which the owner writes a message, and up to four
buttons that give it to one of the plugin's tools.

```json
{"type": "flapboard", "id": "draft", "rows": 3, "cols": 15, "cells": [[0, 0], "..."],
 "compose": {"placeholder": "Write a message", "text": "DINNER AT 7", "align": "center", "rev": 12,
   "actions": [
     {"id": "send", "label": "Send", "style": "primary",
      "plugin": {"tool": "send", "args": {"text": "{{input.text}}", "align": "{{input.align}}"}}},
     {"id": "discard", "label": "Discard", "confirm": "Discard this draft?",
      "plugin": {"tool": "draft_set", "args": {"text": ""}}}]}}
```

| Property | |
|---|---|
| `placeholder` | Shown in the empty field, at most 80 characters. |
| `text`, `align` | The draft as the plugin holds it: at most 500 characters, and `left` (default) or `center`. |
| `rev` | The draft's revision, a whole number. The client keeps what the user is typing to itself and takes `text` and `align` again only when `rev` changes. |
| `actions[]` (required, 1 to 4) | `id`, `label`, `plugin` `{tool, args}`, and optional `style` (`primary` or `plain`), `confirm` (asked first) and `form` (see Forms). |

The board must have an `id`. While the user types, the client draws what
the board would show in the node's place: it wraps the text itself, by the
plugin's own rules, and flips the flaps as the text changes. `cells` is
what the client shows before anything is typed and when the draft is
taken again. The plugin stays the authority: a tool may refuse a message
the client thought would fit, and its reason is shown.

A button sends `surface_board_action`
`{scope: "home", widget_id, node_id, action, text, align, form?, op_id}`,
with real line breaks between the lines of `text`. The gateway cleans each
line as it does any typed text, drops empty lines at the end and joins the
rest with the two characters `\n`, so the tool is given one line; the
result is at most 500 characters. It becomes `{{input.text}}`, and `align`
becomes `{{input.align}}`; `{{op_id}}` and a form's fields may be used
too, the row templates may not. An action whose arguments do not use
`{{input.text}}` runs whatever the field holds, empty included. The call
is queued like a list's compose line: once, with no undo window, judged by
the tool policy as a tap, answered with a `surface_item_result`. How it
stands is the item state of the row `_compose` of the board's node, where
a failure carries the plugin's reason. Refusals use the row action codes:
`forbidden` for a client without `surface.list.v1` and `surface.flap.v1`,
`unknown_item`, `unknown_action`, `bad_input` (text empty or too long, an
`align` that is neither value, a form value that is missing or wrong),
`not_allowed`.

**Forms.** In a plugin's tile, an action that calls a tool with `plugin`
may ask for a few values first with `form`: on an `action` node, a list's
row action and a compose action.

```json
{"type": "action", "action_id": "quiet", "label": "Quiet hours",
 "form": {"title": "Quiet hours", "fields": [
   {"name": "from", "label": "From", "kind": "time", "default": "22:00"},
   {"name": "repeat", "label": "Repeat", "kind": "choice", "default": "daily",
    "options": [{"value": "once", "label": "Once"}, {"value": "daily", "label": "Every day"}]},
   {"name": "note", "label": "Note", "kind": "text", "optional": true}]},
 "plugin": {"tool": "settings_set",
            "args": {"quiet_from": "{{form.from}}", "repeat": "{{form.repeat}}", "note": "{{form.note}}"}}}
```

`fields` is 1 to 6 of `{name, label, kind, options?, default?,
placeholder?, optional?}`; `title` heads the sheet. `kind` is `time` (a
time of day, sent as 24-hour `HH:MM`), `choice` (one of 1 to 8 `options`
`{value, label}`, sent as the `value`) or `text` (a line; `optional: true`
lets it be empty). Every field must be used as `{{form.<name>}}` in the
arguments, and no argument may name a field the form lacks. On an `action`
node these are the only templates allowed. A list action takes `form` or
`options`, not both.

The client shows the fields in a sheet and sends the values as `form`, an
object of name to string: in `surface_item_action` for a row action, in
`surface_event` for a button, in `surface_board_action` for a compose
action. The gateway checks every value against its field and refuses
`bad_input` when one is missing, wrong, or sent for an action without a
form. A value only ever becomes the value of the argument that names it.

**Older clients and these.** `compose` and `form` are covered by
`surface.flap.v1`. A client without it is sent the board as text with no
field, and is not offered an action it could not run: a button with a
form is left out, and so is a row action with one, with its id taken out
of every side, menu, slider and tap.

### Images from the user

A rich client sends a picture in two steps:

1. `POST /api/media` with the image as the raw body (the owner, and members who are not
   guests: `gateway_info.features.media_upload`; optional `X-Filename`). The answer is
   `{id, media_type, bytes, width, height, path}`.
2. A `chat_message` frame with `attachments: ["<id>", ...]` (up to 6) next to its
   `text`, which may be empty.

The turn then runs like a Telegram photo: a provider that takes images
gets the picture, a text-only provider gets a transcription from the
vision side call, and the transcript stores a `[Photo]` marker instead of
the bytes. Each upload is also copied to `uploads/<day>/<id>.<ext>` in the
workspace and named in the message, so the agent can open, convert or show
it with its tools. TIFF and SVG are not vision input: the agent gets the
file path only. Uploads are not cleaned out of the workspace.

A member's picture is recorded as theirs and is not copied to the
workspace: `path` is empty, and the message names it by the first 12 digits
of its id, which their `Image` tool takes. Attaching an id that is not
recorded for them is refused as unknown. At most 200 in 24 hours (429).

Both need `surface.enabled`; `GET /api/voice/capabilities` reports
`media: true` and `max_image_bytes` when the store is up.

### Data a device uploads to a plugin

A client that collects data for a plugin (a phone reading its health
store, say) posts it straight to the plugin, with no chat frame and no
agent turn:

```
POST /api/plugins/<name>/ingest      (owner tokens only)
```

The body is a JSON object in whatever shape the plugin's ingest tool
takes; the answer is the plugin's own `data`, or `{"error", "code"}`. A
client should treat the codes this way:

| Code | Do |
|------|----|
| `rate_limited`, `draining`, 502 `plugin_failed`, no answer | Keep the batch and send it again later (honour `Retry-After`). The plugin treats a repeated batch as nothing new. |
| `too_large` | Split the batch. |
| `invalid_request`, 422 `plugin_failed` | Do not send the same body again: it will be refused again. Report it. |
| `not_allowed`, `not_found` | Stop uploading and tell the user: the token is not an owner token, the gateway's tool policy refuses uploads, or the plugin is not installed. |

The plugin's tiles on the home screen are redrawn after an upload that
changed them, and reach the client as ordinary home ops. The full
contract is in [plugins.md](plugins.md), Ingest.

### Knowing whether a canvas is attached

The `Canvas` and `Widget` tools are registered whenever the surface is
enabled, so having them says nothing about whether anyone is looking. Each
turn the gateway checks which rich clients are attached to that turn's
session and, if there is one, adds a `Display` section to the system prompt:
which client, that the canvas is available, and whether the home screen is
(and, with home devices on and an `entities` client attached, one line
saying so). A turn from Telegram, the TUI or a scheduled job gets no such section, and
its prompt is byte-identical to before. The section is dynamic, so it does
not invalidate the cached static prompt.

The client's name in that section is what it sent in `client_hello`, and is
used only if it is a plain identifier (letters, digits, `. _ -`, at most 40
characters); anything else is dropped rather than shown to the model.

### Home screen

A rich client opens on a home screen of tiles. The client ships built-in
tiles (`weather`, `calendar`, `markets`, `news`, `system`); the agent
arranges the screen through the `Widget` tool, so the user customizes it by
asking:

- `put` with `slot: "home"` and a built-in id fills or redesigns that tile.
- `put` with `slot: "home"` and any other id adds a tile.
- `order` sorts tiles, lowest first. A `put` without it keeps the tile's
  order (so a refresh does not undo the user's move); a tile that never had
  one sorts where the client puts it by default.
- `span` makes a tile 1 to 4 columns of the client's home grid wide
  (default 1). A `put` without it keeps the width. A client with fewer
  columns than the span shows the tile at full width.
- `put` with `hidden: true` takes a tile off the screen; `remove` brings a
  built-in tile back to its default.

**The home screen belongs to the gateway, not to a session.** Home tiles
are stored in `surface_home_widgets` (gateway DB, migrations 15, 16, 18, 19 and 20), so they
survive a restart and a session change; every owner connection that declares
`surface.home.v1` is shown them, whatever session it is on; and any turn can
update them, including a scheduled one. A session's own widgets (any other
slot) are saved with the session's surface.

Who may change it: a live owner turn, or one of the gateway's own scheduled
turns (`cron`, `heartbeat`). A non-owner token's turn, or a turn of unknown
origin, is refused. Non-owner connections are never sent the home screen.

#### Pages

The home screen is an ordered list of 1 to 16 **pages**, laid out side by
side in the client. A page has an `id` (lowercase letters, digits, `_`, `-`,
up to 32) and a `name` (up to 24 characters, cleaned of control and
invisible characters; unique, ignoring case; never another page's id, nor a
number, since a reference would then always mean that page or that
position). Its **number** is its 1-based
position: people and the agent say "page 2", and the client's digit keys
select pages 1 to 9 by number (later pages are reached through the page
strip, the View menu or the arrow keys). Ids are stable; numbers change when
pages move.

- An install that never made a page has exactly one, `{id: "main", name:
  "Home"}`, and nothing is written for it until the list changes, so it
  behaves exactly as before pages existed.
- Every home tile is on one page. A tile with no page recorded (every tile
  from before pages, and a client's built-in tiles that were never placed)
  is on the first page. When another page becomes the first (added or moved
  to position 1), every tile stays where it was: saved tiles get the old
  first page recorded (nothing is sent, their page did not change), and each
  built-in tile with no home widget gets a placement-only entry on the old
  first page at its default order, sent before `home.pages`.
- `order` sorts tiles within their page. Hidden and dismissed tiles keep
  their page.
- **End of a page** (where `surface_place`, `place` without `order`, and a
  page removal put a tile) is the highest order on that page + 1, counting
  a tile with no stored order where clients sort it: the built-in tiles at
  10, 20, 30, 40, 50 (`weather`, `calendar`, `markets`, `news`, `system`),
  any other tile at 1000. On the first page the built-in tiles with no home
  widget count too. When that would pass 1000 (a non-built-in tile with no
  stored order sorts at 1000), the page's tiles are first renumbered 10, 20,
  30, ... in their current order (their `widget.put`s go out first) and the
  moved tiles follow them, so a move never makes two tiles share an order.
- Removing a page moves its tiles to the end of the first remaining page,
  in the order clients draw them (stored order, else the default below,
  then id). Removing the first page moves the built-in tiles with no home
  widget too. The last page cannot be removed.

A page is named, in the tool and in a `put`, by a **reference** tried in
this order: its id (exact), its number, its name (exact, any case). So `"2"`
is page number 2 even when another page is named "2"; ids made by the
gateway never consist of digits alone (a page named "2" gets the id
`page-2`), so an id and a number do not collide.

The `Widget` tool (same authority as any home change; `pages` needs none):

| Call | Effect |
|---|---|
| `{action: "pages"}` | `[{number, id, name, tiles}]`, tiles being the ids of the saved tiles on each page, in order |
| `{action: "page_set", name: "Energy"}` | Adds a page (id `energy`, made unique with `-2`, `-3`, ...) at the end; with `number: 1` at the front. A tenth page is refused |
| `{action: "page_set", page: "2", name: "Power", number: 1}` | Renames page 2 and moves it to the front (either part alone works) |
| `{action: "page_remove", page: "Energy"}` | Removes the page; its tiles go to page 1 |
| `{action: "put", slot: "home", id: "water", page: "Energy", root: ...}` | Puts the tile on that page. Without `page` an existing tile keeps its page and a new tile goes to page 1 |
| `{action: "place", id: "weather", page: "2", order: 3, span: 2}` | Moves a tile without restating its scene. Without `order`, a tile that changes page goes to the end of it. A tile already there is reported as such and nothing is sent |
| `{action: "list"}` | Each home tile carries `page`, `page_number` and `page_name`; `home_pages` lists the pages |

Errors name the pages (`pages are 1 Home (main), 2 Energy (energy)`).

**Placement-only entries.** `place` also works for a built-in tile id
(`weather`, `calendar`, `markets`, `news`, `system`) that has no home widget:
the gateway stores a row with no scene (`root` is JSON `null`) holding only
the tile's page, order and span, and the client keeps drawing its own
content there. Such an entry is never validated, refreshed, counted for
home devices or actions, or shown to a client without pages; `put` with a
scene replaces it (keeping its page), and the agent's `remove` deletes it
(the built-in tile goes back to page 1). A `surface_dismiss` for it is not
applied: closing a built-in tile stays each device's own choice, so the
sender gets a home `snapshot` and the placement stays. `place` on any other
unknown id is an error. Moving a tile that has a scene (any tile the agent
put, a built-in id included) sends the whole widget, scene and all, with its
new page, order and span; a put with `"root":null` is only ever sent for a
built-in id with no stored scene.

The Display note lists the pages in one line, `- Home pages: 1 Home, 2
Energy, 3 House.`, when a home client is attached and there is more than one
page. With one page the note is unchanged.

Home device state is pushed for tiles on every page (swiping is instant);
hidden and dismissed tiles still do not count.

**Wire.** A client that shows pages declares `surface.home.pages.v1` beside
`surface.home.v1`. To it:

- The home `snapshot` carries `pages`, in order, never empty, and every
  widget carries `page`:

  ```json
  {"type":"surface_op","id":"so_1","timestamp":"2026-01-01T00:00:00Z","session_key":"","scope":"home",
   "op":"snapshot","rev":4,
   "widgets":[
     {"id":"water","title":"Water","slot":"home","order":1,"page":"energy","updated_at":"2026-01-01T00:00:00Z","root":{"type":"metric","label":"Flow","value":"3"}},
     {"id":"weather","slot":"home","order":2,"page":"energy","span":2,"root":null}],
   "pages":[{"id":"main","name":"Home"},{"id":"energy","name":"Energy"}]}
  ```

- Every `widget.put` carries `page`. A placement-only entry is a
  `widget.put` whose widget has `"root":null`:

  ```json
  {"type":"surface_op","id":"so_2","timestamp":"2026-01-01T00:00:00Z","session_key":"","scope":"home",
   "op":"widget.put","rev":5,"widget":{"id":"calendar","slot":"home","order":1,"page":"main","root":null}}
  ```

- `{"op":"home.pages","rev":N,"pages":[...]}` (scope home) is sent when the
  list changes. When a removal moved tiles, their `widget.put` ops come
  first, so the client never holds a tile whose page it does not know.
- `surface_place` `{scope: "home", widget_id, page: "<page id>"}` moves a
  tile (see Wire protocol).

**What an older client sees.** It shows every tile on one screen, sorted by
`order` (and its own default for tiles without one), so tiles from
different pages interleave by their orders. A home client without the capability gets
the frames it always got, byte for byte: no `pages`, no `page`, no
placement-only entries, never `home.pages`. Both kinds of client share one
home `rev` sequence. Where an older client must not see an op (`home.pages`,
or a placement-only entry being added, moved or removed) it is sent a home
`snapshot` at that op's `rev` instead, so it never sees a gap and never
resyncs in a loop. A tile moved between pages reaches it as an ordinary
`widget.put` (possibly with a new `order`); it keeps showing every tile on
one screen.

Pages are stored in `surface_home_pages` and each tile's page in
`surface_home_widgets.page` (NULL = the first page), migration 19. A page
change saves the list and the tiles in one transaction. A saved tile whose
page no longer exists loads on the first page. A saved row with no scene
whose id is not a built-in tile's is dropped at load (the gateway logs the
ids once), so it never reaches a client as a tile nothing can draw.

#### Refresh

A home tile can keep itself current. `Widget put` takes `refresh_every` and
`refresh_instructions`:

| `refresh_every` | Meaning |
|---|---|
| `5m` `10m` `15m` `20m` `30m` | Every N minutes |
| `1h` `2h` `3h` `4h` `6h` `8h` `12h` | Every N hours |
| `1d` | Once a day, shortly after 06:00 in the scheduler's time zone |
| five-field cron | For example `0 7 * * 1-5`; at most every 5 minutes |
| `off` | Stop refreshing |

The gateway turns the interval into a cron expression (spread over the hour
by a hash of the tile id, so tiles do not all fire together) and keeps one
in-process scheduler job per tile, id `home-refresh-<tile id>`. The job's
prompt asks the agent to fetch the data described by `refresh_instructions`
and `put` the tile again. It has no target, so its reply goes nowhere.

- The schedule lives with the tile: hiding or removing the tile, or `off`,
  removes the job. A `put` without `refresh_every` leaves it as it is, so
  the refreshing turn does not need to restate it.
- The schedule is saved with the tile and the job is re-created at startup
  if the scheduler's own file has lost it.
- The jobs are ordinary cron jobs: they appear in the `Cron` tool and get
  the scheduler's failure tracking.
- Every refresh is a full agent turn with its token cost. Five tiles on
  `30m` is 240 turns a day.

### Refreshing the home screen

An owner client can ask for the home screen's tiles to be drawn again
now, with what their owners hold at this moment. The gateway lists
`surface.refresh.v1` in `gateway_info.supports` for owner connections
when it draws plugin tiles; a client declares nothing and may send, once
it has seen that:

```json
{"type": "surface_refresh", "scope": "home", "page": "energy",
 "request_id": "r-17"}
```

`page` is the id of a home page and narrows the refresh to the tiles on
it (a tile with no page is on the first). `plugin` narrows it to one
plugin's tiles. With neither, every tile is refreshed. What happens:

- Plugin tiles in scope are drawn by running their views. The ones whose
  scene changed arrive as ordinary home ops before the answer. Sheets the
  connection holds open are drawn too.
- The connection is sent an `entity_state` snapshot again. Entities are
  pushed as they change, so this only mends a client that missed one.
- Tiles the agent draws, in a turn or on a schedule, are not touched:
  drawing one is a model turn.

A tile drawn within the last 3 seconds is not drawn again. Each
connection may ask 5 times at once and then once every 2 seconds.

Always answered, once the draws are done:

```json
{"type": "surface_refreshed", "request_id": "r-17", "ok": true,
 "drawn": 4, "fresh": 1, "failed": ["plugin.acme.broken"]}
```

`drawn` counts the views that were run, `fresh` the tiles left alone,
and `failed` names the drawn tiles that now show an error. A refusal has
`ok: false` and a `code`:

| Code | When |
|---|---|
| `forbidden` | Not an owner home connection |
| `invalid_request` | Malformed `page`, `plugin` or `scope` |
| `rate_limited` | Asked too often |
| `draining` | The gateway is restarting |
| `unavailable` | The gateway draws no plugin tiles |

A draw can take as long as the slowest plugin's timeout. A client should
show that it is waiting and give up on its own after about half a
minute; the tiles still arrive when they are drawn.

### Saved views

A **view** is a named composition the agent shows again without restating
its layout: after the first time only the data that changed is sent, which
costs far fewer tokens than a new `set` or `put`. There are three kinds:

| Kind | Saved by | Holds |
|---|---|---|
| `canvas` | `Canvas save` | the canvas of the calling conversation (title and scene) |
| `tile` | `Widget save {id}` | one home tile: scene, title, `span`, and its refresh schedule and instructions if it has them |
| `page` | `Widget save_page {page}` | every visible tile of one home page (not hidden, not dismissed, not a placement-only entry): id, order, span, scene, refresh; plus the page's name |

A view has a `name` (lowercase letters, digits, `_`, `-`, starting with a
letter or digit, up to 40; unique across kinds), a `description` (up to 200
characters, cleaned like a page name), its scene(s) and its **fields**.
Views belong to one person, like the home screen: the owner's in
`surface_views` (gateway DB, migration 20), each member's own in
`surface_member_views` (migration 36; "Member home screen and devices"). At
most 64 per person, each at most 1 MiB as stored (its JSON, scenes
included).

**Opening a view costs no tokens.** Neither the agent nor a client opening a
view runs a model turn by itself: a view is shown with its latest saved
data. To get fresh data, ask the agent; it fetches the data and calls
`Canvas show name=… data=…` (or `Widget show`), which also keeps that data
in the view. A canvas view has no refresh schedule; a tile or page view
keeps its tiles' own refresh settings.

**Fields** are the nodes that carry data: `{id, type, note}`, where `id` is a
node id of the scene (in a page view `<tile id>/<node id>`), `type` the
node's type when it was saved, and `note` what goes there (up to 200
characters). Given as `fields: ["power", {"id": "flow", "note": "litres per
minute"}]`; every id must name a node, else the error lists the node ids
present. Left out, the fields are every node with an `id` that holds data: a
leaf node (not `stack`, `grid`, `panel`, `template`, `spacer` or `divider`)
with at least one of its own properties. A page view takes each tile's own
fields (below) when it has them, else derives them; at most 128 fields.

**Data.** `show` takes `data: {"<field id>": {<props>}}`. Each prop replaces
the node's prop of that name and `null` removes it (a shallow merge: an
object or array value replaces the whole prop); `id` and `type` cannot be
changed. An unknown field id is refused with the list of fields. The merged
node is validated on its own (an error names `data.<field>.<prop>`), then
the whole scene by the ordinary schema. Only the pictures the data names are
imported: an `image` field given a new `path` or `url` (its old source and
media are dropped first), the entries of an `html` field whose `images` the
data replaced, and a picture under a changed node that has no media yet. A
picture that already has media is never fetched again, so a picture whose
source is down cannot fail a data update. A show with data writes the merged
scene back into the view, so the next show without data starts from it,
unless the view was saved again (or forgotten) while the show ran: then the
newer view is kept and the result carries a warning.

| Call | Effect |
|---|---|
| `Canvas {action: "save", name, description?, fields?}` | Saves this conversation's canvas; replaces a canvas view of that name, refuses a view of another kind with that name, a 65th view and a view over 1 MiB |
| `Canvas {action: "show", name, data?}` | Sets this conversation's canvas from the view through the ordinary `canvas.set`. The result is one line and the field list, never the scene |
| `Canvas {action: "views"}` | One line per view: name, kind, description, fields (a page view also its page name) |
| `Canvas {action: "forget", name}` | Removes the view |
| `Widget {action: "save", id, name, description?, fields?}` | Saves home tile `id` as a tile view. Without `fields` a tile that has fields keeps them |
| `Widget {action: "show", name, id?, page?, order?, data?, refresh_every?, refresh_instructions?}` | Puts the tile on the home screen with an ordinary home `put` (tile id defaults to the saved one; without `page`/`order` an existing tile keeps them and a new one goes to page 1). Under its saved id the view's refresh schedule comes with it; under another id no schedule is set (no second recurring job) unless `refresh_every` is given (instructions default to the view's). An existing tile with that id keeps its own schedule. The result says `Refresh: <every>.` or `No refresh schedule.` |
| `Widget {action: "save_page", page, name, description?}` | Saves the visible tiles of `page` (id, number or name) |
| `Widget {action: "show_page", name, page?, data?}` | Puts the view's tiles on `page`, by default the page whose name is the view's saved page name, made (at the end) when missing. Everything is checked first under the home lock (each tile's scene, encoded size, order, width and schedule, the page, and the tile limit counting the view's tiles beside the page's own), so a refused show changes nothing. Then the view's tiles are put and, only after all of them are, the page's own tiles that the view does not hold are removed; a built-in tile's placement there stays. Tiles of the view that exist on another page move to the target. Each step is an ordinary home op (`home.pages` if the page is made, `widget.put`s, then `widget.remove`s). Near the tile limit the show is refused with the number of tiles to remove first. A failure after the first change (not expected once the checks passed) is reported as `partial`, saying what was done |
| `Widget {action: "put", slot: "home", ..., fields}` | Gives a home tile fields (`[]` clears them). A put without `fields` keeps the tile's fields whose node is still in the new scene |
| `Widget {action: "patch", slot: "home", id, data}` | Merges `data` into the fields of a home tile that has them (refused without `slot: "home"`, and for a tile without fields). Pictures are imported first; the merge is then done under the home lock on the tile as it is, so a move, resize or retitle made meanwhile is kept. Sent as a `widget.put` |

Who may use them: the same rule as home changes (a live owner turn or the
gateway's own scheduled turns).

**Refresh of a tile with fields.** A home tile that has fields (from a view,
or `put` with `fields`) gets a refresh prompt that names the fields and asks
for `Widget patch` with `data`, new values only, instead of reading the tile
and putting it again. A change of fields re-creates the tile's refresh job,
including a `node_id` patch that replaces or removes a field's node (the
field is dropped); fields dropped at load reach the job when the gateway
re-creates the jobs after start.

**Validation.** A view is checked when saved, again at every show (the
schema may have changed), and at load: a saved view whose scene no longer
validates, whose field names a node that is gone, whose name or kind is not
valid, or that is over 1 MiB is left out, its name logged once, and its row
deleted (as a home tile that no longer validates is gone after the next home
save), so rows that are never loaded do not pile up beside the 64 that are.
A stored `refresh_instructions` key from an earlier build is ignored. A home tile's field whose
node is gone is dropped at load.

**Fields never reach a client.** Home frames are byte-identical with or
without fields.

**Wire.** A client that lists views declares `surface.views.v1` in
`client_hello`. Only an owner surface connection gets the capability; any
other client is sent nothing new.

- After `client_hello` (right after the home snapshot) and whenever the list
  changes (a view added, forgotten, or its description changed; not when a
  show only changes data), the gateway sends every such client:

  ```json
  {"type":"surface_views","id":"sv_1","timestamp":"2026-01-01T00:00:00Z",
   "views":[{"name":"energy","kind":"canvas","description":"Power and flow now"},
            {"name":"water","kind":"tile","description":""}]}
  ```

  `views` lists every kind, sorted by name, and is `[]` (never null) when
  there are none. `description` is always present.

- The client opens a canvas view with:

  ```json
  {"type":"surface_view_show","request_id":"vs_1","name":"energy","session_key":"tui_example"}
  ```

  `session_key` is required: an empty key is refused with `no_session`,
  never taken as the connection's active session (a client showing several
  conversations cannot know which one the gateway thinks is active; a
  thread with no session yet must get one first). `request_id` is optional:
  1 to 64 characters of `A-Z a-z 0-9 _ . : -`, the rule of
  `entity_command`. When present it is echoed on the reply, so a client
  matches replies by id alone and may have any number of opens in flight.
  The gateway sets that session's canvas from the view's latest saved data
  and starts no agent turn, so opening a view costs no tokens. For fresh
  data the user asks the agent. Handled like `surface_place` (owner only,
  bounded per connection).

  Every `surface_view_show` gets exactly one reply.

  - Success: the requesting connection is made to watch the session, as
    `session_switch` `watch` does (same access check), the canvas is set,
    and the requester gets the ordinary `surface_op` `canvas.set` for that
    session (as does every other connection watching it) and then:

    ```json
    {"type":"surface_view_shown","id":"vsd_1","timestamp":"2026-01-01T00:00:00Z",
     "request_id":"vs_1","name":"energy","session_key":"tui_example"}
    ```

    `request_id` is omitted when the request had none.

  - Failure: an `error_response` to the requester with `request_id` echoed
    (omitted when the request had none or it was malformed), `session_key`
    as sent (omitted when empty), and one of these codes:

    | `code` | When | Followed by |
    |---|---|---|
    | `views_not_allowed` | The connection lacks `surface.views.v1` (not an owner surface connection, or never declared it) | nothing |
    | `invalid_request` | Malformed view name or `request_id` | nothing |
    | `no_session` | `session_key` empty | nothing |
    | `forbidden` | The token cannot access that session, or it does not exist (one answer for both) | nothing |
    | `view_not_found` | No view of that name, or it is not a `canvas` view | a fresh `surface_views` |
    | `view_not_shown` | The view exists but could not be applied (validation, size, storage), or the connection already watches the most sessions it may (16) | a fresh `surface_views` |

    ```json
    {"type":"error_response","id":"err_1","timestamp":"2026-01-01T00:00:00Z",
     "session_key":"tui_example","code":"view_not_found",
     "message":"There is no saved canvas view of that name","request_id":"vs_1"}
    ```

    A client removes a menu entry only on `view_not_found` and hides the
    feature only on `views_not_allowed`. Unlike `session_switch` `watch`,
    which forgets the oldest session at the cap, a view show refuses rather
    than close a conversation the client is showing. A failed show may
    leave the session watched. Other frames' `error_response` never carry
    `request_id`.

### Wire protocol

All frames share the existing envelope (`type`, `id`, `timestamp`).

| Frame | Direction | Purpose |
|---|---|---|
| `chat_message` | client → gateway | The existing chat frame; rich clients may add `attachments: [media id, ...]` (see Images from the user). |
| `client_hello` | client → gateway | `{client, version, capabilities:["surface.v1"], session_key?, templates?, nodes?, tools?}`. Capabilities: `surface.v1` (the surface), `surface.health.v1` (draws `rings`, `spans`, range charts and reference lines: see Rings, spans and range charts), `surface.media.v1` (draws `slider`, a progress bar's `playhead`, and icon and round buttons: see Media controls), `surface.rich.v1` (draws a tile's header `detail`, row thumbnails and columns, buttons that open sheets, chips, a ring's centre text and compact charts: see Tile details, thumbnails and compact charts), `surface.home.v1` (the home screen), `surface.home.pages.v1` (the home screen as pages; see Pages), `surface.views.v1` (saved views; see Saved views), `surface.list.v1` (actions on list rows of home tiles; see Row actions), `surface.sheet.v1` (rows of a plugin's tile that open a sheet; see Sheets under Lists), `session.info.v1` (`session_info`), `entities` (home device state and commands; owner connections, and a member's with home on, home devices running and at least one grant: see Member home screen and devices), `shared.v1` (the household space and Relay: see Household space and Relay), `threads.v1` (the synced thread list: see Threads). Clients that never send it get the plain chat protocol. |
| `surface_op` | gateway → client | `{session_key, scope?, op, rev, ...}`; `op` is `canvas.set`, `canvas.patch`, `canvas.clear`, `widget.put`, `widget.patch`, `widget.remove`, `widget.clear` or `snapshot`, and on the home scope `home.pages` (clients with `surface.home.pages.v1` only) and `item.state` (clients with `surface.list.v1` only; they also get `item_states` on a home `snapshot` and `widget.put`: see Row actions). |
| `surface_sync` | client → gateway | Ask for a `snapshot` (`scope: "home"` for the home screen). Send it after learning the session key and whenever `rev` skips. |
| `surface_event` | client → gateway | `{action_id, widget_id?, request_id?}`: the user activated an `action` node. |
| `surface_ack` | gateway → client | `{session_key?, action_id, widget_id?, request_id?, ok: true}`: a tap on an action with `mqtt` was published directly and made no turn (see Actions that publish MQTT directly). Clients that do not know it ignore it. |
| `surface_check` | client → gateway | `{scope: "home", widget_id, item_id, done}`: the user ticked or unticked an item of a `checklist` on a home tile. Applied at once, without an agent turn: the tile is stored with that flag changed (schedule, width and place kept) and every home client gets the `widget.put`. Owner connections only. An unknown tile or item is answered with a home `snapshot`. |
| `surface_dismiss` | client → gateway | `{scope: "home", widget_id}`: the user closed a home tile. Applied at once, without an agent turn. A tile with a refresh schedule keeps it and is marked `dismissed` (a `widget.put` with `dismissed: true`): clients hide it until its next change, which clears the flag. A tile without a schedule is removed (`widget.remove`). A placement-only entry (see Pages) is not dismissed: the sender gets a home `snapshot`. Owner connections only. An unknown id is answered with a home `snapshot`. |
| `surface_place` | client → gateway | `{scope: "home", widget_id, page}`: the user moved a home tile to the page with that id. Applied at once, without an agent turn: the tile goes to the end of that page (see End of a page), its content and content timestamp are kept, and every home client gets the `widget.put` (an older client a snapshot when the tile is placement-only). A built-in tile with no home widget gets a placement-only entry. A tile already on that page changes nothing and the sender gets a home `snapshot`, so every `surface_place` is answered by a put or a snapshot. Owner connections only, bounded like `surface_dismiss`. A malformed tile or page id is refused with an error; an unknown tile or page id (a page name or number is not an id) is answered with a home `snapshot`. |
| `surface_item_action`, `surface_item_undo`, `surface_item_result` | both | Actions on the rows of a `list` on a home tile, for clients with `surface.list.v1`: see Row actions under Lists. |
| `surface_compose` | client → gateway | A line typed into a list's compose line in a plugin's tile, for clients with `surface.list.v2`: see Typed text and buttons under Lists. |
| `surface_sheet_open`, `surface_sheet`, `surface_sheet_close` | both | A row of a plugin's tile opens another view of the plugin, for clients with `surface.sheet.v1`: see Sheets under Lists. |
| `surface_slider` | client → gateway | `{scope: "home", widget_id, node_id, value, request_id?}`: the user let go of a `slider` in a plugin's tile or sheet, for clients with `surface.media.v1`. Answered with a `surface_ack` whose `action_id` is the node id, or an `error_response`. See Media controls. |
| `surface_board_action` | client → gateway | A button under a board's compose field in a plugin's tile, for clients with `surface.flap.v1`: see Compose under Split-flap boards. Answered with a `surface_item_result`. |
| `surface_views` | gateway → client | `{views: [{name, kind, description}]}`: the person's own saved views, to clients of the owner, and of a member with home on, that declare `surface.views.v1`, after `client_hello` and when the list changes. See Saved views. |
| `surface_view_show` | client → gateway | `{request_id?, name, session_key}`: open a canvas view on a session's canvas with its latest saved data; never starts a turn. `session_key` required. Clients told the views (`surface_views`) only. Answered by `surface_view_shown` or an `error_response` with `request_id` echoed. See Saved views. |
| `surface_view_shown` | gateway → client | `{request_id?, name, session_key}`: the view was set on that session's canvas; sent after the `canvas.set` for it. See Saved views. |
| `entity_state`, `entity_command`, `entity_result` | both | Home device state and commands, for clients that declare `entities` and may use it (owner connections; members as above). See Home devices. |
| `shared_items`, `shared_item`, `shared_result`, `shared_changed`, `relay_notice`, `relay_mutes`, `shared_list`, `shared_get`, `shared_delete`, `relay_mute` | both | The household space and Relay, for clients that declare `shared.v1`. See Frames (`shared.v1`). |
| `client_call`, `client_result` | gateway → client, client → gateway | The agent's `Device` tool calling a tool the client declared. See Tools a client adds. |
| `thread_op`, `thread_ack`, `thread_sync`, `thread_update`, `thread_history`, `thread_message_get`, `thread_archived`, `thread_settings`, `thread_memos`, `thread_memo_get`, `thread_memo_delete` | both | The synced thread list, paged history, archived threads (recall), retention settings and memos of deleted threads, for connections that declare `threads.v1` (owner and enabled members). See Threads. |
| `turn_wait` | gateway → client | What a turn is waiting for, for clients that declare `turn.wait.v1`: see Waiting turns. |
| `session_info` | gateway → client | For clients declaring `session.info.v1`: `{session_key?, model, model_is_default, provider, context_window, context_tokens, message_count, session_cost, busy, models:[{alias, model, provider, current, unavailable}], commands:[{name, args, description, confirm}]}`. Sent after `client_hello` and after every slash command. |

An op with `scope: "home"` belongs to the home screen: it has no session
key and its own `rev` sequence, and a client keeps it apart from its
session's surface. Only clients that declare `surface.home.v1` receive it.

`rev` increases by one per applied op. A client that sees a gap (the gateway
drops frames for a client whose send buffer is full) sends `surface_sync`.

A `surface_event` becomes an ordinary user turn with the text
`[surface action] <action_id>`, so the turn lock, approvals, steering and the
transcript behave as if the user had typed it. Events are accepted only for
action ids currently on that session's surface (or the home screen, for
clients shown it). An action with `mqtt` may be published directly instead,
without a turn; see Actions that publish MQTT directly.

Session scoping follows the existing token rules: a non-owner token can only
attach to, sync or act on its own sessions.

### Commands, model and context

A rich client drives the session with the same slash commands as Telegram
and the TUI, sent as ordinary chat text: `/model <alias>`, `/reset`,
`/compact`, `/stop`, `/context`, `/status`, `/cost`, `/topic`, `/help`. The
answer is a `command_response`. `session_info` gives the same state as data
(the list of commands and switchable models, the model in use, the context
window and how much of it the last prompt used), so a client can offer a
command menu, a model picker and a context meter without parsing text.
`session_info` is sent again after every turn, and `stream_end` carries
`model`, `context_tokens` and `context_window` for the turn. Use
`context_tokens` for a context meter: it is the full prompt of the turn's
last round trip, cached part included. `prompt_tokens` is the turn's sum of
uncached input, which stays small under prompt caching.

**Replies that wait on the user.** While a rich client is showing a session,
the prompt asks the model to end a reply that needs the user's answer or
decision with `[[awaiting-user]]` alone on its last line. The gateway removes
the marker from the stream, from the stored message and from `stream_end`,
and sets `stream_end.awaiting_user` to `true` or `false`. The field is absent
when the model was not asked (no rich client attached), and then a client may
guess from the text. It is the model's own statement, so it is as reliable as
the model is at following the instruction.

**Several conversations at once.** A connection may keep more than one
session going, the way the TUI keeps tabs: `session_switch` with action
`create` makes a new session (the answer, action `created`, carries its
key), and a `chat_message` that names a `session_key` runs in that session.
Turns in different sessions run in parallel; only turns in the same session
queue behind each other. Every frame the gateway sends for a turn carries
its `session_key`, so the client sorts them. A session the connection has
used stays open on it (the last 16; 40 for a `threads.v1` connection): its
canvas ops and its `session_info`
keep arriving while the client shows another one, and the Display section
of its turns still says a canvas is attached.

**Sub-agents.** `session_info.subagents` lists the sub-agents the session
spawned (`session_key`, `label`, `task`, `model`, `status`, `started_at`,
`ended_at`), running ones and those finished in the last hour, and is sent
again whenever one starts or ends. `/stop` in the session stops them with
the running turn; `/stop <label or session key>` stops one of them (and
any below it) and leaves the rest running. A sub-agent has its own
session: `session_switch` with action `history` and its `session_key`
returns its last 200 messages (answer action `history`, `request_id`
passed through) without moving the connection to that session.
`/tell <label or session key> <message>` sends a running sub-agent a
message; it reads it before its next step, and the message is stored in its
transcript. One it can no longer read goes to the session that started it.

**The run in progress.** While a turn of several steps works,
`session_info.run` says what it has done and has left, and `session_info`
is sent again about once a second while that changes. Each entry of
`subagents` has the same `run`, kept after the sub-agent ended. All fields
but `started_at` may be absent:

| Field | Meaning |
|---|---|
| `tasks` | The agent's task list: `text`, `status` (`pending`, `doing`, `done`, `blocked`, `dropped`), `note` |
| `round`, `max_rounds` | Rounds of tool calls so far, and where the run is stopped. The limit moves up while work gets finished |
| `current` | The tool call running now |
| `steps`, `step_count` | The last 12 calls (`tool`, `summary`, `ok`, `error`, `at`), oldest first, and how many there were in all |
| `files` | Files changed |
| `check`, `check_ok` | The last test or build command, and whether it passed |
| `stopped` | The limit that ended the run |

`run` is absent when no turn runs, before its first tool call, and in a
household member's session.

### When the client goes away

A turn runs on the gateway's lifecycle, not on the connection. If the
client quits, crashes or loses the network, nothing is cancelled: the
turn, its tools and its sub-agents finish and the reply is stored in the
session. Stream frames for a connection that is gone are dropped. A client
that comes back reads what it missed with `session_switch` `switch` or
`history`. `watch` is `history` that also opens the session on the connection
(answer action `watched`) without making it the active one: a client with
several conversations sends it for each after reconnecting. `switch` and
`watch` are followed by a `session_info` whose `busy` says
whether a turn is still running, and when a turn ends every other
connection that has the session open gets a `session_info` with `busy`
false: the cue to read the stored reply.

While a turn runs, its frames follow the session: if the connection that
started the turn has gone, `stream_delta`, `tool_event` and `stream_end`
go to the connections that have the session open now (the owner's, or the
same user's), so a client that reconnects mid-turn picks the stream up
where it is. `stream_end` carries the whole reply, so deltas missed in
between do not matter.

A `stream_delta` is not one model token. The gateway holds reply text for
up to 25 ms, so a fast stream arrives as at most one `stream_delta` per
interval, each carrying everything the model wrote since the last one;
the first text after a pause is sent at once. Its `t_ms` is the time the
frame was sent, not the time its first token arrived. On a turn that
calls tools, the text of every model round is streamed, each later
round's set off from the earlier text by a blank line. The `stream_end`
content is the reply and replaces whatever was streamed.

A client that does not read fast enough loses `stream_delta` frames
quietly. If any other frame cannot be queued for it, the gateway closes
the connection (close code 1013) instead of leaving it with a hole it
cannot see; it reconnects and reads the session's state.

A client can ask for the opposite, per session: `session_switch` with
action `policy`, the `session_key`, `stop_on_disconnect` true and optional
`grace_seconds` (default 60, at most 3600). Once no connection has had
the session open for that long, its running turn, queued turns and
sub-agents are stopped as `/stop` would. Reconnecting and opening the
session inside the grace period keeps the work. `session_info` reports
`stop_on_disconnect` and `disconnect_grace_seconds`, and, once, on the
first info after such a stop, `disconnect_stopped_at`. The setting is held
in memory: state it again after a gateway restart. It applies only to
sessions started from a WebSocket or TUI client; a Telegram chat, a cron
job or a sub-agent cannot be tied to a client this way. For a synced
thread (see Threads) the policy is stored on the thread and survives a
restart.

While a turn runs:

- `/stop` cancels it. The client gets the `command_response` and no
  `stream_end` for the cancelled request, so it should end its own
  streaming state on a `/stop` response.
- A chat message sent on the same connection is offered to the running
  turn (steering). The client first gets a `command_response` with command
  `queued` and the request id; then either `steered` (folded into the
  running turn, whose reply answers it) or an ordinary `stream_start` once
  the running turn has finished.

#### Waiting turns

A model server takes only so many calls at once (a provider's
`max_concurrent`). A client that declares `turn.wait.v1` in `client_hello`
is told when a turn has to wait and why; `gateway_info.supports` lists the
capability. Without it nothing new is sent.

```json
{"type":"turn_wait","session_key":"tui_x","request_id":"req_1",
 "reason":"model","ahead":2,"text":"Waiting for the model: 2 ahead of you"}
```

| `reason` | Meaning |
|---|---|
| `model` | Every slot is taken. `ahead` calls go first; 0 or absent means next. Whose they are is never said. |
| `own_chat` | Another conversation of the same person runs first (a member's turns run one at a time). Can come before `stream_start`. |
| `provider_busy` | The model server refused for now (rate limit, overload); the gateway tries again by itself. |
| `model_loading` | The server says that it is still loading the model. |
| `""` | The wait is over. |

- The first frame comes after about 1.5 s of waiting, then one when the
  reason, `ahead` or `long` changes, at most every 2 s. A later round of
  the same turn can wait again.
- `long` is true after 30 s: a good time to offer Stop. There is no
  estimate of how long it will take.
- The latest frame of a session counts. The turn's next `stream_delta`,
  its `stream_end` or an `error_response` for it ends the wait too.
- Connections with `threads.live.v1` that have the session open get it as
  well, also when they join while the turn waits. It carries no `seq`.
- `text` is for a reason the client does not know.
- A refusal is not a wait. The hourly limit, too many messages waiting and
  a model that stayed busy are an `error_response` that names the limit
  and, where it is known, when to try again.

### Threads

A rich client that keeps several conversations ("threads") can let the
gateway keep the list, so every device of the same person shows the same
threads and can pick any of them up with its history. It declares
`threads.v1`. The exact frames are below; this section is the contract
clients are built from.

**Storage.** Gateway DB migration 22: `threads` (primary key (principal,
id), `session_key` unique, so a session belongs to at most one thread),
`threads_meta` (per principal: the list revision, bumped in the same
transaction as every change, and the chosen retention) and the index
`idx_messages_session_ts` on `messages(session_key, timestamp)` that serves
paged history (building it reads every message once; the migration logs
how many). Nothing is written until a `threads.v1` client connects. Titles
are never logged above debug level and never reach a system prompt.
**Rolling back** past migration 22: an older binary ignores both tables
and the index, so it runs unchanged; nothing it writes conflicts with them.
To remove them, drop `threads`, `threads_meta` and `idx_messages_session_ts`
and delete the row `version = 22` from `schema_migrations`.

Migration 23 adds `thread_memos` (one row per principal and session: the
memo of an archived thread, its progress while a summary is being written,
its coverage and when it became ready; kept after retention deletes the
thread, removed with a thread deleted by hand), `thread_memo_spend` (the
owner's memo spend per UTC day), `thread_due` (when each archived thread
was first seen due, for the 24-hour grace), `thread_outbox` (work a
deletion queued: search purge, Brain copy, Brain removal, audit line),
`thread_retention_meta` (the trusted clock, an unaccepted clock jump, the
deletion mode and when deletion and summaries were enabled) and `threads.archived_by` (`user` or
`system`; rows archived before it are `system`). An older binary ignores
them, but it also never deletes threads, so rolling back only stops
retention.

**Retention config.** `threads.deletion` (`off` by default, `verbatim`,
`on`: see Memos below), `summary_review_days` (default 7, 1 to 365: how
long a summary is ready before its thread may be deleted; both, and a
shorter `archive_retention_days`, are refused by `update_config`: the owner
edits the file and runs `conduit config accept`), `memo_max_calls_per_run` (default
200, at most 10000: summariser calls per retention run; a summary that
needs more continues at the next run), `memo_daily_usd` (default 1.0, 0 to
1000; 0 = no model calls for the owner, so the owner's long threads stay),
`memo_model` (default: the model the thread's person uses, which is the
default model unless a member has one of their own; it must be priced and on a
plain text provider, otherwise memos stop with `unpriced_model` or
`unsupported_provider`). See Memos below for how many calls a memo takes.

**Cost.** Until a thread row exists or a `threads.v1` client says hello,
every hook stops at one atomic load. After that, which sessions are threads
is kept in memory (reloaded after each list change), so a turn of a session
that is not a thread costs one map lookup at its gate, start and end; a
turn of a thread costs, at start and end, one indexed SELECT and a
`thread.busy` frame while a `threads.v1` connection is open; a chat from a
`threads.v1` connection costs map lookups, plus one indexed SELECT and a
session read when sent in Main; chats from other connections cost nothing
more; a `/reset` or compaction of a thread's session costs one UPDATE. The
list's `last_activity_at` is the session's `updated_at` (no scan of
messages).

**Main** follows its chat: a `threads.v1` connection's chat or command in
Main acts on Main's chat whatever token sent it, so `/topic` and `/home`
from any device move Main (a `thread.put` with the new `session_key`) for
every device, the one that sent the command included.

**Encoding.** Every thread frame (`thread_op`, `thread_ack`,
`thread_history`, `thread_message_get`, `thread_archived`,
`thread_settings`, `thread_memos`, `thread_memo_get`,
`thread_memo_delete`) is JSON with HTML escaping off (`<`, `>`, `&` appear
literally). All size limits below are sizes of the encoded frame. No thread
frame is ever larger than 2 MiB (a frame that would be is replaced by an
`error_response` `unavailable`). `error_response` frames are encoded as
before.

#### Capability and who gets it

```json
{"type":"client_hello","client":"aegis-ios","version":"0.7.0",
 "capabilities":["surface.v1","session.info.v1","threads.v1"]}
```

- Accepted for the **owner** and for an **enabled household member**.
  Automation tokens: not accepted (no snapshot follows). A thread frame
  from a connection without the capability is answered `error_response`
  `forbidden`; from a member who has since been disabled, `not_allowed`.
- Scope is the **principal**, not the token or client name: every
  `threads.v1` connection of the same principal (any token) sees the same
  list. Never across principals.
- Detecting support: `gateway_info`, the first frame on every connection
  (before any hello), carries `"supports":["threads.v1","threads.memos.v1"]`
  exactly when a hello declaring `threads.v1` from this connection would be
  honoured (the owner, or a member who may chat now; never an automation
  token). `threads.memos.v1` says the memo frames (`thread_memos`,
  `thread_memo_get`, `thread_memo_delete`) are served on this connection
  under the same gate; no hello declares it.
  It is the one change to an existing frame: `supports` is omitted when
  empty, older clients ignore it, and a `gateway_info` sent again (a
  member's features changed) carries it too. A client that sees it MUST
  NOT fall back to local mode on a timer: after its hello comes the
  `thread_op` `snapshot` (before `session_info` and the home snapshot) or
  the `unavailable` op below. A client that does not see it (an older
  gateway, or this principal may not keep threads) keeps its local
  behavior at once. No thread op or `thread.busy` ever reaches the
  connection before its snapshot.
- A connection without `threads.v1` gets the frames it got before, with
  only the additive optional fields every connection receives (the
  message ids, and `trace_id` on `stream_start` and `t_ms` on
  `stream_start`, `stream_delta` and `stream_end`; see "Message ids" and
  "Trace id and frame times"). A reader that ignores unknown keys is
  unaffected; `session_switch` keeps working alongside.

##### What a `threads.v1` connection receives for threads it has not opened
Only `thread_op` frames (`thread.put`, `thread.remove`, `thread.order`,
`thread.busy`). `session_info`, canvas ops (`surface_op`) and stream frames
follow only the sessions the connection opened itself (`session_switch`
`switch`/`watch`, or a `chat_message` with that `session_key`), as for any
client; the live mirror of another device's turn is Phase 3. A `threads.v1`
connection may keep up to 40 sessions open (16 + the 24 open threads), so
opening every thread never closes one it shows.

#### Thread object (`ThreadInfo`)

```json
{"id":"t-beta","title":"Rollout notes","title_auto":false,
 "session_key":"tui_aegis-ios_1767261600000000000_aegis-ios_0a0b0c0d",
 "position":2,"busy":false,"keep":false,"stop_on_disconnect":true,"grace_seconds":60,
 "epoch":0,"message_count":12,"last_message_id":"77aa…",
 "created_at":"2026-01-01T10:00:00Z","updated_at":"2026-01-01T10:05:00Z",
 "last_activity_at":"2026-01-01T10:04:59Z"}
```

| Field | Rule |
|---|---|
| `id` | `main` for Main, else `t-` + 1..64 of `[A-Za-z0-9_-]`. Unique per principal. Former home sessions registered at upgrade get `t-home-<16 hex>`. |
| `main` | only on Main (`true`). Main is always first, never renamed, archived, kept or deleted; title `Main`. |
| `title` | ≤ 80 characters, one line (the gateway trims and folds whitespace and control characters). |
| `title_auto` | true while the title is a placeholder or an automatic name. |
| `session_key` | the session to chat in. **Can change for Main** (`/topic`, `/home`): route by the latest put. |
| `position` | 0 for Main, then **1..n, contiguous**, in list order (renumbered on archive/unarchive). |
| `busy` | a turn is running or queued in the thread (open threads). |
| `keep` | exempt from retention pruning. |
| `stop_on_disconnect`, `grace_seconds` | the stored policy. `grace_seconds` is present only when on, as stored: 60 when 0 or less was asked, at most 3600. Survives restarts. |
| `epoch` | transcript epoch; +1 on `/reset`, `/new`, `/goodbye` and every compaction. |
| `message_count` | from the session (includes tool/system rows, which history never sends). |
| `last_message_id` | id of the **last stored `user` or `assistant` message** of the thread's session, read in the same statement as `epoch` and `message_count`. Omitted when the session has no such message, and by a gateway that does not send it (see below). |
| `last_activity_at` | the session's last activity (a message or a turn), omitted when unknown. |
| `archived_at`, `expires_at`, `retention_state` | archived entries only (§5). |

##### `last_message_id`

An optional string on `ThreadInfo` (so in the snapshot, in `thread.put`,
and in the `ThreadInfo` of a `thread_ack` and of `thread_archived`
entries) and on `thread.busy`, next to `message_count`. A client that
just ran a turn can compare it with the ids it was given for that turn
instead of inferring from counts whether anything else was written.

- **Id space.** A message id, the same ids `thread_history` returns in
  `messages[].id` and takes as `before`/`after`, `stream_start` names as
  `user_message_id`, `stream_end` and `steered` as `message_id`, and
  `thread_message` as `message.id`.
- **Which message.** The last one **inserted** (not the one with the
  latest timestamp) among the session's `user` and `assistant` rows: the
  message a newest `thread_history` page read at the same moment names as
  `after_cursor`. A message written outside a turn with an older timestamp
  is still the last.
- **Tool and system rows are passed over**, as `thread_history` passes
  over them: when the newest row is one of those, `last_message_id` stays
  the id of the last `user`/`assistant` message before it (while
  `message_count` counts it). It is therefore always an id a history page
  can show, and one a client can hold: a row a client can never be sent
  never makes its own reply look superseded.
- **Absent** (never `""` or `null`) when the session has no `user` or
  `assistant` message: a new thread, a thread just reset, a session that
  holds only tool/system rows. A gateway older than this field never
  sends it; **no capability is advertised for it**, the field's presence
  is the signal. So: present → compare ids; absent with `message_count`
  0 → nothing stored; absent with `message_count` above 0 → fall back to
  whatever you did before (counting, or reading a page).
- **Reset** (`/reset`, `/new`, `/goodbye`): the `thread.put` that carries
  the new `epoch` carries no `last_message_id` (and `message_count` 0).
- **Compaction:** the summary is inserted last, so the `thread.put` that
  carries the new `epoch` names the **summary's** id, whatever messages
  were kept. An id you held from the old epoch is never a reason to skip
  a read in the new one: on an epoch change, reset as §4 says.
- **A folded (steered) message** is stored before the reply, so after
  such a turn `last_message_id` is still the reply's id and
  `message_count` is one more than for a plain turn.
- **Scope.** Only ever a message of that thread's own session, which
  belongs to the connection's principal.

**Consistency and order.** `epoch` (on `ThreadInfo`), `message_count`
and `last_message_id` of one frame come from one read. The `thread_op`
frames that carry them (snapshot, `thread.put`, `thread.busy`) are read
and queued under one lock, so on a connection **a later one of these
frames never describes an older state of a session than an earlier
one**: the last one you received is the newest the gateway had sent you.
(`thread_ack` and `thread_archived` answers are read when answered and
are outside that order: do not let them replace what a `thread_op` said.)

What a client may conclude after its own turn, from the `thread.busy`
(`busy:false`) that follows its `stream_end`: if `last_message_id` equals
that `stream_end`'s `message_id`, nothing was written **after** the
reply. That alone does not say nothing was written **between** the
user's line and the reply (a note written outside the turn while it ran
would be older than the reply); `message_count` of the same frame says
it: it grew by exactly the lines the client knows of (2, plus one per
`steered`/`thread_message` it was told of). Both from one frame are one
consistent read. Anything else: read `thread_history` `after`.

#### Gateway → client: `thread_op`

Every op except `thread.busy` carries `rev`: the principal's list revision
after it, +1 per change, persisted (survives restarts).

##### snapshot
```json
{"type":"thread_op","op":"snapshot","rev":42,"max_open":24,"threads":[
  {"id":"main","main":true,"title":"Main","title_auto":false,"session_key":"tui_aegis-ios_aegis-ios_1a2b3c4d",
   "position":0,"busy":false,"keep":false,"stop_on_disconnect":false,"epoch":3,"message_count":40,"last_message_id":"77aa…",
   "created_at":"2026-01-01T09:00:00Z","updated_at":"2026-01-01T10:00:00Z","last_activity_at":"2026-01-01T09:58:00Z"},
  {"id":"t-alpha","title":"Thread alpha","title_auto":true,"session_key":"tui_aegis-ios_1767261600000000000_aegis-ios_9f8e7d6c",
   "position":1,"busy":true,"keep":false,"stop_on_disconnect":false,"epoch":0,"message_count":4,
   "created_at":"2026-01-01T10:00:00Z","updated_at":"2026-01-01T10:01:00Z","last_activity_at":"2026-01-01T10:01:00Z"}]}
```
Open threads only, already in list order. `rev`, `max_open` and `threads`
are always present. **A snapshot always contains Main** (first): the
gateway chooses or repairs Main under the list lock before building it,
and a list without Main counts as a failed build. Replace the local list
and set `rev`. Sent after `client_hello` and in answer to `thread_sync`.

##### unavailable (no `rev`)
```json
{"type":"thread_op","op":"unavailable","retry_after_ms":2000}
```
Sent instead of a snapshot the gateway could not build (it has already
tried twice). The connection is not synced: no other thread op reaches it.
Send `thread_sync` again after `retry_after_ms`, backing off on repeats;
keep showing the last list you had. Never a partial snapshot.

##### thread.put
```json
{"type":"thread_op","op":"thread.put","rev":43,"thread":{ ...ThreadInfo... },"request_id":"r1","by":"aegis-macos"}
```
Insert or replace by `id` (an open thread): create, adopt, rename,
keep/unkeep of an open thread, policy, epoch bump, unarchive (also an
automatic one, §3), Main moving. A Main move goes to **every** device of
the principal, the one that caused it included.

##### thread.remove
```json
{"type":"thread_op","op":"thread.remove","rev":45,"id":"t-alpha","reason":"archived"}
```
`reason`: `archived` (moved to the archive, still readable), `expired`
(retention deleted it after writing its memo; read the memo with the memo
frames) or `deleted` (its session no longer exists: a member purge or a maintenance prune done
while the gateway runs; the gateway notices at its next sync, read or daily
check). Unknown ids: apply `rev` only. `keep`/`unkeep` of an **archived**
thread also sends `thread.remove` `archived` (open list unchanged; rev
moves). A deletion with `conduit thread delete` happens only while the
gateway is stopped: devices see it as a rev gap at their next connection.

##### thread.order
```json
{"type":"thread_op","op":"thread.order","rev":46,"order":["main","t-b","t-a"]}
```
The whole open list in its new order; positions are 0..n in that order.

##### thread.busy (no `rev`)
```json
{"type":"thread_op","op":"thread.busy","id":"t-alpha","busy":true,"message_count":5,"last_message_id":"77aa…","last_activity_at":"2026-01-01T10:02:00Z"}
```
At every turn start and end of an open thread, to every `threads.v1`
connection of the principal. Also whenever a message is written to an
open thread's session **outside a turn** (a message from another session,
an approval outcome note, a restart notice): `busy` is then whether a turn
is running, `message_count`, `last_message_id` and `last_activity_at`
include the new message. `message_count` and `last_message_id` (omitted
when the session has no user/assistant message) are one read, made when
the frame is sent; see `last_message_id` above for what they mean and
the order these frames keep. Apply without rev checks; ignore unknown
ids. On `busy:false`, fetch new messages with `thread_history` `after`
(not needed when `last_message_id` and `message_count` show that only
your own turn's lines were written).

##### Cause (`request_id`, `by`)
Every op caused by a `thread_update` carries that update's `request_id`;
ops with other causes have none. `by` is the client name (`client_hello`
`client`, as the gateway accepted it: 1..40 of `[A-Za-z0-9._-]`, else
absent) of the connection that caused the op: a `thread_update`, a Main
move found while building that connection's snapshot, or `/topic` /
`/home` sent from it. It is never a token name or another principal's id;
ops caused by a turn, a timer or another channel carry no `by`. Both are
informational (a device can skip a toast for its own change); rev rules
are unchanged.

##### Ordering guarantees
- Ops of a principal are produced under one lock: each connection sees
  revisions in increasing order, and a snapshot is never older than an op
  already sent to it. The first thread frame a connection gets is its
  snapshot.
- **`thread_update`, `thread_settings` and `thread_sync` from one
  connection are applied in the order they arrive** (handled one at a time
  on the connection's reader). `thread_history`, `thread_message_get` and
  `thread_archived` are reads, handled concurrently: their answers may come
  in any order; match them by `request_id`.
- For the sender of a `thread_update`, the ops it caused come before its
  `thread_ack`.
- A connection whose send buffer overflows is closed (code 1013) rather
  than left with a hole: reconnect and resync.

##### Rev gap (client MUST)
Keep `rev`. For an op with `rev`: `== local+1` apply; `<= local` ignore;
`> local+1` send `{"type":"thread_sync","rev":<local>}` and replace the list
from the snapshot.

#### Client → gateway

##### thread_sync
```json
{"type":"thread_sync","rev":41}
```
Answer: a full `snapshot`, or the `unavailable` op when the gateway could
not build one.

##### thread_update
Answered exactly once to the sender: `thread_ack` or `error_response` with
the same `request_id`.

```json
{"type":"thread_update","request_id":"r1","action":"create","thread":{"id":"t-beta","title":"Thread 3","title_auto":true}}
{"type":"thread_update","request_id":"r2","action":"rename","thread":{"id":"t-beta","title":"Rollout notes"}}
{"type":"thread_update","request_id":"r3","action":"rename","thread":{"id":"t-beta","title":"Named from first message","title_auto":true}}
{"type":"thread_update","request_id":"r4","action":"archive","thread":{"id":"t-alpha"}}
{"type":"thread_update","request_id":"r5","action":"unarchive","thread":{"id":"t-alpha"}}
{"type":"thread_update","request_id":"r6","action":"keep","thread":{"id":"t-alpha"}}
{"type":"thread_update","request_id":"r7","action":"unkeep","thread":{"id":"t-alpha"}}
{"type":"thread_update","request_id":"r8","action":"reorder","order":["t-beta","t-alpha"]}
{"type":"thread_update","request_id":"r9","action":"policy","thread":{"id":"t-beta","stop_on_disconnect":true,"grace_seconds":60}}
{"type":"thread_update","request_id":"r10","action":"adopt","threads":[
  {"id":"main","session_key":"tui_aegis-ios_aegis-ios_11223344"},
  {"id":"t-old","title":"Release draft","session_key":"tui_aegis-ios_1767000000000000000_aegis-ios_55667788"}]}
```

| Action | Rules |
|---|---|
| `create` | `thread.id` client-made. The gateway makes the session (channel `tui_<user>_<nanos>`) and puts the thread last. `title_auto` defaults to true; empty title → `Thread`. **Idempotent by id**: an open thread with that id acks `changed:false` (no new session); an **archived** one is `archived` (unarchive it instead). Past 24 open: `thread_limit`. |
| `rename` | `title_auto:true` = automatic title, applied only while the title is still automatic; otherwise manual, always applied, makes it manual. Same title: `changed:false`. Main: `invalid_request`. |
| `archive` | Leaves the open list on every device (`thread.remove` `archived`), **stops a running turn and its sub-agents**, starts the retention clock. Already archived: `changed:false`. Main: `invalid_request`. |
| `unarchive` | Back at the end of the open list (`thread.put`), within the cap (`thread_limit`). Then load its history (§4). |
| `keep` / `unkeep` | Open or archived. ≤ 200 kept per principal (`keep_limit`). Main: `invalid_request`. |
| `reorder` | `order`: open thread ids in the wanted order; Main stays first; unknown, archived and repeated ids ignored; others keep their relative order after the named ones. Answer op `thread.order` (none when nothing moved). |
| `policy` | Stop-on-disconnect, stored on the row (normalized grace, see §1), applied at once, restored after a restart. `session_switch` `policy` on a thread's session updates the row too. |
| `adopt` | One-time import of local threads (1–24 per frame). Per entry, the session must exist, be one this connection may open and not be recorded for another principal; Main's session (current, a topic's included, or home) then maps to `main`; any other must be a WebSocket/TUI (`tui_`) session that is not a topic's. Otherwise refused `forbidden` (one code for every such case, also "does not exist"). A session already registered maps to its thread (**first title wins**), or is refused `archived` when that thread is archived. A local id `main` is **mapped, not refused**: to `main` when it is the principal's Main, else to that session's thread (a former home registered at upgrade, `t-home-…`, or a new one). A local id already used for another session gets a fresh `t-` id. Concurrent adopts from two devices converge (a session belongs to one thread). |

##### thread_ack
```json
{"type":"thread_ack","request_id":"r1","action":"create","rev":43,"changed":true,"id":"t-beta"}
{"type":"thread_ack","request_id":"r5","action":"unarchive","rev":44,"changed":true,"id":"t-alpha",
 "thread":{"id":"t-alpha","title":"Thread alpha", ...ThreadInfo...}}
{"type":"thread_ack","request_id":"r10","action":"adopt","rev":47,"changed":true,
 "adopted":[{"local_id":"main","id":"main","mapped_to":"main","thread":{"id":"main","main":true, ...}},
            {"local_id":"t-old","id":"t-old","thread":{"id":"t-old","title":"Release draft", ...}}],
 "refused":[{"local_id":"t-gone","code":"forbidden","message":"This connection cannot use that session"}]}
```
`changed:false`: nothing changed, no op sent. Adopt and unarchive acks
carry the **full resulting thread** (`thread`, a `ThreadInfo`), so the
sender needs no op to show it:
- `unarchive`: `thread` is the thread now open (also when it was open
  already, `changed:false`).
- `adopt`: every `adopted` entry carries `thread`. An entry that named a
  thread the gateway already had (Main's session, a session registered
  before, by this or another device) also carries `mapped_to` (= `id`); no
  op is broadcast for it. An entry without `mapped_to` created the thread
  (a `thread.put` went to every device).
- `refused` entries are not known to the gateway (`forbidden`, `archived`,
  `thread_limit`, `invalid_request`). For the local Main entry (`local_id`
  `main`) whose session this connection may use, the refusal also says
  what the gateway knows: `reason` `registered_archived` with
  `registered_as` (that session is the archived thread named: unarchive
  it, or drop the local entry), `topic_session` (a topic's session that is
  not Main's), `not_chat_session` (not a WebSocket/TUI session). Sessions
  the connection may not use get `forbidden` alone.

```json
{"local_id":"main","code":"archived","message":"That thread is archived; unarchive it first",
 "reason":"registered_archived","registered_as":"t-home-0123456789abcdef"}
```

##### Errors (`error_response`, `request_id` echoed)
```json
{"type":"error_response","code":"thread_limit","message":"At most 24 threads can be open; archive one first","request_id":"r1"}
```

| Code | When |
|---|---|
| `invalid_request` | malformed frame, bad id or title, unknown action, Main where not allowed, `before`+`after` together, a `thread_settings` value outside the set |
| `forbidden` | the connection did not declare `threads.v1` / may not keep threads; adopt entry not usable |
| `not_allowed` | a member who is disabled or expired now; a `thread_settings` value above the member bound |
| `not_found` | unknown thread id, **or another principal's** (same answer), or a message id not in the thread |
| `archived` | `create` of an archived id; `chat_message` into an archived thread from a `threads.v1` connection (carries `session_key`, the chat's `request_id` when it had one, and `thread_id`) |
| `thread_limit` | create/adopt/unarchive past 24 open threads |
| `keep_limit` | keep past 200 kept threads |
| `unavailable` | storage error, or an answer that would exceed the frame limit; retry later (a failed snapshot is the `unavailable` op instead) |

##### Archived threads and older clients
An archived thread is read-only for `threads.v1` connections (`archived`
above):

```json
{"type":"error_response","session_key":"tui_aegis-ios_1767261600000000000_aegis-ios_9f8e7d6c","code":"archived",
 "message":"This thread is archived; unarchive it to continue","request_id":"c9","thread_id":"t-alpha"}
``` Any other turn into its session (an app without `threads.v1`, the
TUI, a wake) first **unarchives** it (every device gets the `thread.put`),
or fails with "archived and 24 threads are open" when the list is full, so
nothing is ever written to an archived thread unseen.

##### Unanswered requests (client MUST)
Every request gets exactly one answer while the connection lives. If it
drops first: reconnect (the snapshot is the truth), resend `create` with the
same id if the thread is not in the snapshot, resend other updates only if
the snapshot (or archive) does not show them yet, re-request reads.

#### Paged history (Phase 2)

##### Request
```json
{"type":"thread_history","request_id":"h1","thread_id":"t-beta","limit":50}
{"type":"thread_history","request_id":"h2","thread_id":"t-beta","before":"<oldest id you show>","epoch":3,"limit":50}
{"type":"thread_history","request_id":"h3","thread_id":"t-beta","after":"<after_cursor>","epoch":3,"max_bytes":262144}
```
- No cursor: newest page. `before`: older (scroll up), anchored at the
  oldest message you show. `after`: what was written since, anchored at the
  **`after_cursor` of your last answer**.
- `limit` default 50, max 100. `max_bytes` default 262144, max 1048576:
  the encoded size of the whole answer frame stays under it.
- Open **and archived** threads (hydration and read-only open).

##### Answer
```json
{"type":"thread_history","request_id":"h3","thread_id":"t-beta",
 "session_key":"tui_aegis-ios_1767261600000000000_aegis-ios_0a0b0c0d",
 "epoch":3,"reset":false,"has_more":false,"archived":false,"after_cursor":"77aa…","messages":[
  {"id":"0c0d…","role":"assistant","kind":"summary","content":"[Context Summary …]","timestamp":"2026-01-01T09:00:00Z","truncated":true,"length":90210},
  {"id":"4f1c…","role":"user","content":"<b>Summarize</b> job A","timestamp":"2026-01-01T10:02:00Z","media":[{"id":"9a8b7c6d5e4f30211203"}]},
  {"id":"77aa…","role":"assistant","content":"Job A ran twice …","timestamp":"2026-01-01T10:02:09Z"}]}
```
- `messages` always present, in **display order** (stored timestamp, then
  insertion), oldest first, in every direction. Only `user` and `assistant`
  rows.
- **Two orders.** `before` and the newest page walk display order. `after`
  walks **insertion order**: some messages are written outside a turn
  (deliveries from other sessions, approval notes, restart notices) and may
  carry a timestamp earlier than one written before them; `after` still
  returns them (shown at their timestamp). So: anchor `before` at the
  oldest message you show, anchor `after` at `after_cursor`.
- `after_cursor`: id to send as `after` next. For an `after` answer, the
  last message the page took in insertion order (more may follow:
  `has_more`); for other answers, the thread's last written message at read
  time. `""` for an empty thread.
- `has_more`: more beyond this page in the direction read (older for
  newest/`before`, newer for `after`), also when `max_bytes` cut the page.
- `kind:"summary"`: a compaction summary standing for older, deleted
  messages ("earlier messages were summarized").
- `truncated:true` + `length`: the content was cut at 64 KiB **encoded**;
  `length` is the full content length in bytes (UTF-8, as you decode it).
  Fetch the rest with `thread_message_get`.
- `media`: ids of images the user sent, **only ids this reader may fetch**
  (`GET /api/media/<id>`). Older messages have none (text keeps `[Photo] …`).
- `reset:true`: your cursor's message is gone (compacted, cleared) or your
  `epoch` is old: this is the newest page; **replace**, do not merge, and
  keep the new `epoch`.
- A page always has at least one message when any exist.
- Content is valid UTF-8 (an invalid byte in storage arrives as U+FFFD);
  byte offsets and `length` count that text.

##### thread_message_get (ranged)
```json
{"type":"thread_message_get","request_id":"g1","thread_id":"t-beta","message_id":"0c0d…"}
{"type":"thread_message_get","request_id":"g2","thread_id":"t-beta","message_id":"0c0d…","offset":1044000,"max_bytes":1048576}
{"type":"thread_message_get","request_id":"g1","thread_id":"t-beta","message_id":"0c0d…",
 "message":{"id":"0c0d…","role":"assistant","kind":"summary","content":"…first part…","timestamp":"2026-01-01T09:00:00Z",
            "truncated":true,"length":3145728}}
```
- Returns the content from `offset` (bytes; moved forward to a character
  boundary; echoed as `offset` when not 0) whose encoded answer fits
  `max_bytes` (default and max 1 MiB).
- `truncated:true` while more follows: send the next request with
  `offset` = the answer's `offset` + the byte length of its `content`.
  `length` (full bytes) is present when truncated or when `offset` > 0.

##### Epoch
Moves on `/reset`, `/new`, `/goodbye` and every compaction; each bump is a
`thread.put`. On a put whose `epoch` differs from yours, refetch the newest
page (or send your cursor with the old epoch and accept `reset`).

##### Reconnect recipe
1. `gateway_info` (`supports` has `threads.v1`) → hello → snapshot (list
   + epochs), or `unavailable`: retry `thread_sync` with backoff.
2. Each open thread you show: `thread_history` `after:<after_cursor>`,
   `epoch:<held>`; on `reset` replace. Others: fetch on open.
3. To follow a thread's `session_info` and canvas, open it as before
   (`session_switch` `watch`); the list itself needs nothing per thread.

#### Archived threads (recall)

```json
{"type":"thread_archived","request_id":"a1","limit":20}
{"type":"thread_archived","request_id":"a2","cursor":"<next>","limit":20}
{"type":"thread_archived","request_id":"a3","query":"job a","limit":20}
```
`limit` default 20, max 50 (search: max 20 **distinct threads**). `query`
≤ 200 characters, matched against titles and user/assistant message text of
this principal's archived threads only; FTS syntax is matched as text.

```json
{"type":"thread_archived","request_id":"a1","next":"2026-01-01 10:00:00.000000000|t-alpha","threads":[
  {"id":"t-alpha","title":"Thread alpha","title_auto":false,"session_key":"…","position":0,"busy":false,"keep":false,
   "stop_on_disconnect":false,"epoch":0,"message_count":4,"created_at":"…","updated_at":"…","last_activity_at":"…",
   "archived_at":"2026-01-01T10:00:00Z","expires_at":"2026-04-01T10:00:00Z","retention_state":"scheduled",
   "memo_id":"memo-0123456789abcdef0123","memo_state":"in_progress","memo_reason":"budget",
   "memo_coverage":"partial","delete_after":"2026-04-02T10:00:00Z","deletion":"off"}]}
```
- Newest archived first; `next` absent on the last page (opaque).
- Search answers carry `query`, no `next`, and per entry `snippet` (≤ 160
  characters, from the title or the best-matching message) and `message_id`
  (absent for a title match).
- `retention_state`: `scheduled` (due at `expires_at`), `kept` (no
  `expires_at`), `archived_automatically` (archived by the gateway, e.g. a
  home session beyond the open limit on upgrade: kept, show it as "kept
  (archived automatically)"; `unkeep` opts it in to retention, as does
  unarchiving and archiving it again), `forever` (no `expires_at`),
  `waiting_for_summary` (past `expires_at`: deleted, when deletion is
  enabled, once the grace has passed and its memo is written; see
  `memo_state` and `delete_after`).
- `memo_id`, `memo_state`, `memo_coverage`, `memo_reason` (absent when
  the thread has no memo row yet): `memo_state` `waiting`, `in_progress` or
  `ready` (Memos below); `memo_reason` says why it is not ready. A thread
  unarchived after its memo keeps the memo; a new one is written if the
  thread changed or was archived again.
- `delete_after`: the earliest time retention may delete the thread: 24
  hours after a run first saw it due, and not before 14 days after
  deletion was enabled; for a thread whose memo is (or by its size will
  be) a summary, also not before 14 days after summaries were enabled and
  not before the summary has been ready for `summary_review_days`;
  absent when it never will (kept, archived automatically, forever, a
  summary under deletion `verbatim`). Lowering the setting moves it no
  earlier than 24 hours ahead.
- `deletion`: present when the owner's deletion mode is not `on`: `off`
  (nothing is deleted; `delete_after` is what would happen if it were
  enabled now) or `verbatim` (only threads whose memo is their own
  transcript are deleted).
- Archived entries carry the position they had when archived; ignore it.
- Open read-only with `thread_history` (`archived:true`); no send.

#### Memos (decision 8)

**Deletion mode.** Config `threads.deletion` (owner only: the owner edits
the config file and runs `conduit config accept`; `update_config` refuses
it, `threads.summary_review_days` and a shorter
`threads.archive_retention_days` outright; never from a client):
- `off` (default): nothing is ever deleted and no model call is made.
  Verbatim memos (below) may still be prepared. Frames show what would
  happen (`delete_after`, `deletion:"off"`).
- `verbatim`: only threads whose whole transcript fits a verbatim memo
  may be deleted; no model calls.
- `on`: summarised threads too.

Turning deletion on (from `off`, or the first start with it on) records
the time; **nothing is deleted for 14 days after it**, and every "first
seen due" record is cleared, so the 24-hour rule starts again. Changing
it to `on` (from `off` or `verbatim`) also records when summaries were
enabled: **no thread whose memo is a summary is deleted for 14 days after
that** (summaries lose detail; verbatim memos keep every user and
assistant message). And a summary is deleted only once it has been
`ready` for `threads.summary_review_days` (default 7, 1 to 365), so the
owner can read it first; model calls still start when the thread becomes
deletable. `thread_settings` reports `deletion`, `deletion_enabled_at`,
`summaries_enabled_at`, `summary_review_days` and `clock_anomaly`.

**When a thread is deleted.** Retention runs 10 minutes after the gateway
starts (on its own goroutine, never on a request path; shutdown waits for
it) and then every 24 hours. An archived thread is deleted only when all
of these hold:

1. Deletion is enabled for its memo's kind and has been for 14 days; for
   a summary: deletion `on`, summaries enabled 14 days ago, and the
   summary ready for `summary_review_days`.
2. The retention clock is sane (below): any anomaly suspends deletion.
3. A **user** archived it. Threads the gateway archived itself (the
   upgrade's overflow home sessions; anything archived before this
   version) are never deleted until the user unkeeps them or unarchives
   and archives them again.
4. It is past its retention under the principal's **current** setting, and
   a run first saw it due at least 24 hours earlier for this same archive
   and setting. The record is reset on unarchive, keep, a setting change
   (also a config default changed across a restart), a clock anomaly and
   when deletion is enabled.
5. Not Main (nor any Main's home session), not kept, session present, no
   turn running or queued, no approval pending, gateway not draining;
   checked again under the lock a turn into the thread takes.
6. A **ready** memo with **full** coverage of exactly its current message
   rows (count, highest row, total length, epoch, archive time; session
   bookkeeping that writes no message does not count) is committed. The
   coverage has no content hash: a message rewritten in place with the
   same length would go unnoticed (nothing in the gateway rewrites a
   stored message; any insert or delete is noticed).
7. One transaction re-checks 1, 3, 4, 5 (rows) and 6 on the rows as they
   are now; then the thread row, session, messages, session surface and
   dead letters go, the memo is marked `deleted`, and the same
   transaction queues the work left to do in an outbox (`thread_outbox`):
   the search.db purge, the Brain copy and the audit line. Each queued
   item stays until it is done, independently of the memo row (deleting
   the memo never drops a pending purge), and every run does them first,
   whatever the clock says: search.db rows (failing closed when an index
   exists but is not open), the memo copied to the principal's own Brain,
   the audit line. Every run also sweeps search.db rows of sessions that
   no longer exist. Devices are told (`thread.remove` `expired`).

**The retention clock.** Due-ness and every grace are measured on a
trusted time, never the raw wall clock. It advances with the gateway's own
monotonic clock; across a restart by the wall-clock gap, at most 36 hours.
A wall clock behind the trusted time is an anomaly until the wall clock
passes it again. A wall clock more than 48 hours ahead of it (a clock set
wrong, or a downtime longer than that) is a **clock jump**, and it stays
one until the owner checks the system clock and runs `conduit thread
retention accept-clock`: restarts earn no credit meanwhile, so the trusted
time never converges onto a wrong clock. During any anomaly deletion and
model calls are suspended, the "first seen due" records are cleared and
the wall time is not recorded; `thread retention status`,
`thread_settings.clock_anomaly` and one warning per run in the gateway log
show it. A wall clock stepped ahead by less than 48 hours can move
deletions earlier by at most 36 hours. The owner's daily memo cap counts
days on the trusted time too.

**How a memo is written.** The summariser reads **every** user and
assistant message (earlier compaction summaries included, labelled);
nothing is sampled. Each message is written as a header line
`<speaker> · <time UTC>:` followed by its text indented by two spaces, so
text that looks like a speaker line can never pass for one (every line
break form, `\r`, U+0085, U+2028 and U+2029 included, becomes `\n` first).
Only user and assistant messages are copied: system rows and tool-call
metadata are not in a memo, verbatim or summary. A transcript
of at most 16,384 characters (so rendered) is its own memo, unchanged
(`kind:"verbatim"`, no model call). A longer one (`kind:"summary"`, only
with deletion `on`, only once the thread could then be deleted) is read in
chunks of 16,000 characters on message boundaries (a longer message is
split into labelled parts, never cut; one chunk in memory at a time); each
chunk gives notes, the notes are combined level by level until they fit
one call, and that call writes the memo with four headed parts (Discussed,
Decisions, Open items, Notable facts; a minimum length that grows with the
thread, 400 to 2,400 characters; at most 4,000). Progress is saved after
every call (state `in_progress`, coverage `partial`), so a summary
continues at the next run after a budget stop, the per-run limit, a
restart or an error; a thread that changes starts over. The first-level
notes are kept on the memo as evidence (`conduit thread memo show
--notes`; not sent to clients). Calls go to a plain text-generation
provider (never the claude-code provider: `unsupported_provider`) as one
user message, with no system prompt and no tools; the material is fenced
with a random marker per call and the instruction never to follow it. An
answer that was cut off, refused (in any wording the gateway recognises,
in several languages), partial, empty, only headings, a copy of the
prompt, or shorter than its share of the input is a `model_error`.

**Cost and fairness.** One call per chunk, plus one per group of notes at
each level, plus one; each answer at most 1,500 tokens. Each run makes at
most `threads.memo_max_calls_per_run` calls (default 200); one thread gets
at most a quarter of them, each principal with due threads an equal share,
and threads go smallest first. The owner's calls stop at
`threads.memo_daily_usd` per UTC day (default 1.00; checked before every
call, so a day overshoots by at most one call; failed calls that report
usage are charged too, and a call cancelled without reporting usage is
charged an estimate: the request at four characters a token and a full
answer). A member's calls are charged to the member's own
budget and stop at it; they never take the member's turn slot. A thread
whose summary the budget never finishes simply stays (reason `budget`):
keep it, or raise the cap.

**No memo, no deletion.** The thread stays. A `model_error` or
`too_large` waits 1 hour, doubling, at most 7 days; `budget` waits 20
hours; configuration and run limits are tried at the next run.

```json
{"type":"thread_memos","request_id":"m1","limit":20}
{"type":"thread_memos","request_id":"m2","cursor":"<next>","limit":20}
{"type":"thread_memos","request_id":"m3","query":"acme","limit":20}
```
`limit` default 20, max 50 (search max 20); `query` ≤ 200 characters,
matched (case-insensitive substring) against this principal's memo titles
and texts; only `ready` and `deleted` memos are searched.

```json
{"type":"thread_memos","request_id":"m1","next":"<opaque>","memos":[
  {"id":"memo-0123456789abcdef0123","thread_id":"t-alpha","title":"Thread alpha","state":"deleted",
   "kind":"summary","coverage":"full","chunks_read":66,"chars_read":1052310,"total_chars":1052310,
   "snippet":"Discussed: Acme quotes…","message_count":501,"model":"model-a",
   "thread_created_at":"…","archived_at":"…","deleted_at":"2026-04-02T03:00:00Z",
   "created_at":"…","updated_at":"…"}]}
```
- Newest change first; `next` absent on the last page. Search answers carry
  `query` and no `next`. `memos` is never null.
- `state`: `waiting` (nothing yet), `in_progress` (a summary part way:
  `coverage:"partial"`, `chars_read` of `total_chars`), `ready` (written;
  the thread still exists), `deleted` (the thread was deleted; the memo
  remains). `waiting`/`in_progress` carry `reason` and, after a
  `model_error`, `next_attempt_at`; no text.
- `kind`: `verbatim` (the conversation's own messages) or `summary`
  (written by a model from all of them): **show a summary labelled as a
  model's summary**; it may be incomplete or wrong.
- `coverage`: `none`, `partial`, `full`; a `ready` or `deleted` memo is
  always `full`, with `chars_read` = `total_chars`.
- `reason`: `budget` (owner daily cap or member budget), `run_limit`,
  `owner_memos_off` (`memo_daily_usd` 0), `unpriced_model`, `no_model`,
  `unsupported_provider`, `model_not_allowed`, `member_refused`,
  `too_large` (over 64 Mi characters), `model_error`, `draining`,
  `canceled`. Archived entries' `memo_reason` can also be the deletion
  state: `deletion_off`, `verbatim_only`, `enable_grace`, `grace`,
  `summary_review` (a summary waiting out its review time),
  `clock_anomaly`.
- `model` absent for a verbatim memo. `snippet` ≤ 200 characters. List
  and search answers never carry `summary`: only `thread_memo_get` does.

```json
{"type":"thread_memo_get","request_id":"g1","memo_id":"memo-0123456789abcdef0123"}
{"type":"thread_memo_get","request_id":"g1","memo_id":"memo-0123456789abcdef0123","memo":{… ,"summary":"…"}}
```
`summary` is the whole memo text (a summary ≤ 4,000 characters; a verbatim
memo ≤ 16,384), plain text. `media_ids` lists the images the thread's
messages referenced that the reader may fetch (`GET /api/media/<id>`):
they are kept while the memo exists and released when it is deleted.

```json
{"type":"thread_memo_delete","request_id":"d1","memo_id":"memo-0123456789abcdef0123"}
{"type":"thread_memo_delete","request_id":"d1","memo_id":"memo-0123456789abcdef0123","deleted":true}
```
Deletes the memo and its copy in the principal's own Brain. Deleting the
memo of a thread that still exists only means a new memo is written before
that thread can be deleted. Not pushed to other devices.

The memo row, its notes and media ids go in one transaction that queues
the removal of the Brain copy and the audit line; a pending search purge
of its session stays queued on its own.

Errors: `invalid_request` (malformed `memo_id`), `not_found` (unknown id or
another principal's memo, the same answer), `not_allowed` (member
disabled), `unavailable`.

**Privacy and trust.** Memo text is never logged, never put in any system
prompt, never readable by another principal. The Brain copy (key
`thread_memo:<memo id>`, written only after the thread is deleted, the
owner's to the owner's Brain, a member's to their own only with memory on)
is stored inside the untrusted-content envelope with source
`system:thread_memo`, so Brain and MemorySearch results show it as data;
REM consolidation never merges it and no prompt section lists it; deleting
it keeps no copy (not in the Brain's history or archive). This
deviates from storing it "like briefings" on purpose: a memo is a model's
summary of text anyone may have pasted. Every memo written or deleted and
every retention deletion (and `accept-clock`) is a line in `<data_dir>/logs/threads.jsonl`
(ids, principal, counts, coverage; no titles or text).

**What deletion does not reach.** Deleted rows leave gateway.db at once,
but their bytes can stay in free database pages and the WAL until the next
`VACUUM` (`conduit maintenance`), in the `VACUUM INTO` backups the
maintenance task keeps (`maintenance.keep_backups`, default 3) and in any
`conduit backup` archive made before, and images a thread referenced stay
in `uploads/` in the workspace. Deleting a thread or memo does not touch
those.

#### Settings

```json
{"type":"thread_settings","request_id":"s1"}
{"type":"thread_settings","request_id":"s2","retention_days":30}
{"type":"thread_settings","request_id":"s2","retention_days":30,"chosen":true,"default_days":90,
 "retention_choices":[7,30,90,180,365,0],"pruning":"memo_first","deletion":"on",
 "deletion_enabled_at":"2026-03-01T10:00:00Z","summaries_enabled_at":"2026-03-01T10:00:00Z",
 "summary_review_days":7,"max_open":24,"max_kept":200}
```
- The answer goes to the requester (with `request_id`). A **change** is
  also pushed to every other `threads.v1` device of the principal (without
  `request_id`); setting the value it already has is answered, not pushed.
  Only `retention_days` is settable; a person in the app may lower or raise
  it to any of the choices (a member within `max_days`). Only the agent's
  `update_config` is refused the owner's config settings (`deletion`,
  `summary_review_days`, a shorter default retention).

Every field `thread_settings` sends:

| field | type | when absent |
|---|---|---|
| `request_id` | string | on a pushed change |
| `retention_days` | int: 7, 30, 90, 180, 365 or 0 (forever); others `invalid_request` | never |
| `chosen` | bool: false = the configured default applies (`threads.archive_retention_days`, default 90) | never |
| `default_days` | int: what applies without a choice | never |
| `max_days` | int: the household's bound for members (above it, forever included, `not_allowed`; a member's effective value is clamped to it) | owner; member without a bound |
| `retention_choices` | int array | never |
| `pruning` | string, `memo_first`: a due thread is deleted only after its memo and the graces (Memos above; PR #67 sent `waiting_for_summary`) | never |
| `deletion` | string: `off`, `verbatim` or `on` (Memos above); not settable here | never |
| `deletion_enabled_at` | RFC 3339 UTC: when deletion was enabled (nothing deleted for 14 days after) | deletion `off`, or not recorded yet (before the first retention run) |
| `summaries_enabled_at` | RFC 3339 UTC: when deletion became `on` (no summarised thread deleted for 14 days after) | deletion not `on`, or not recorded yet |
| `summary_review_days` | int, 1 to 365 (default 7): a summary is `ready` this long before its thread may be deleted | never |
| `clock_anomaly` | string, `clock_jump`: deletion and model calls are suspended until the owner runs `conduit thread retention accept-clock` | no unaccepted clock jump |
| `max_open` | int (24) | never |
| `max_kept` | int (200) | never |

A config default changed by the owner applies after a restart, under the
same 24-hour rule. Expiry is always `archived_at` + the current value:
after a change, re-read `thread_archived` if you show it.

#### Main on upgrade

When a principal first syncs, Main is that principal's most recently
active home chat session (channel `tui_<client name>` of any of its tokens,
sessions with messages first; never a Telegram chat or a `create` session),
whichever device connects first. Every other home session of the principal
with messages becomes a thread `Main (<client name>)` (`title_auto:false`,
id `t-home-<16 hex>`), open while there is room, archived beyond it. Once
chosen, Main only follows its chat's topic pointer. A device's local Main
therefore appears either as `main` or as one of those threads; `adopt` with
local id `main` tells you which.

#### Live mirror, steering, interrupt (Phase 3, `threads.live.v1`)

STATUS: stable as of d2c134e (conduit `feat/threads-live`, PR #73; the commit after it changes only this line)

##### §10 changes after a63af6d (2026-12-10, fix round after review)

Client-visible changes, in the order of the subsections below:

1. Catch-up buffer: one budget of 256 KiB of encoded frames per turn
   (was 256 KiB of text and 64 tool events). Buffered `tool_event`s have
   `args` and `result` cut to 2 KiB each and then carry `truncated: true`
   (new field; live frames are never cut). `thinking` ticks are not
   buffered: a catch-up ends with the latest one only when nothing came
   after it. Trimming drops the oldest frames other than reply text and
   open approval prompts first, then the oldest reply text.
2. A connection that opens the session after the turn's `stream_end` was
   sent gets no catch-up, and `session_info` then says `busy` only when
   another turn is queued.
3. `thread_message` (folded steer) is a frame of the running turn: it
   carries `seq`, is buffered and is replayed in a catch-up with
   `catchup: true`. The sender does not get it, so the sender's `seq`
   skips that number.
4. Interrupt: validated before anything is stopped. An empty interrupt is
   refused `invalid_request` (use `/stop`); an interrupt whose text is a
   slash command (other than `/stop`) or an approval reply is handled as
   that and stops nothing; unusable attachments are refused first.
5. The cancelled `stream_end`'s `by` names the stopper of that very turn
   (recorded per turn, not per session).
6. Approvals:
   - `approval_resolved` gains `reason` (`turn_stopped`,
     `too_many_bad_replies`) and `resolving` (only `true`, only in the
     answer to a second reply while an approved action still runs).
   - `by` is the client name of the reply that won (the manager records it
     when the reply binds), for any connection that sent a hello client
     name, live or not; absent for expiry, revocation, Telegram and TUI.
   - Any later reply to a code being carried out or resolved in the last
     10 minutes, in the same session by the same principal, from any
     connection, is answered (live connections: `approval_resolved`;
     others: a text `command_response` `approval`) and never counts as a
     wrong code; it was only live connections and only after the action
     finished.
   - A stopped turn's pending approvals are revoked (denied,
     `reason: turn_stopped`) on every channel; an answer afterwards gets
     that resolution and executes nothing.
   - The result notice goes to every connection that was shown the prompt
     (starter, mirrors, catch-up joiners, heirs), with `approval_code` on
     live connections; it went to the starter only.
   - A prompt raised while the starter is gone goes only to connections
     that may answer it (owner-role connections for an owner ticket, the
     member's own connections for a member's), never to an automation
     token.
   - A resolved prompt leaves the catch-up buffer, and `approval_resolved`
     sent while the turn runs keeps the turn's order.
   - A prompt still waiting after its turn has ended (approvals do not
     hold a turn open) is shown to a live connection of the same
     principal that opens the session later and was not shown it yet: a
     mirror `command_response` with `approval_code` and `by` the asking
     client (`rejoinPrompts`). Not once a "yes" has bound it.
7. `history`: only JSON `false` omits history; `[]`, `true`, `null` and an
   absent field are unchanged.
8. Mirror access: a member's mirror connection is re-checked against the
   members registry at most every second while it receives a turn.
9. Documentation only: approval codes are 6 characters (the examples
   said `K7Q2`); the turn's `error_response` on live connections carries
   `seq` and the turn's `request_id`, and on mirrors `mirror` and `by`
   (it has a `catchup` field that is never set: errors are not buffered).

##### §10 changes after 183079b (2026-12-10, second review)

1. A "yes" closes the prompt at once: when the reply binds, every live
   connection of the principal that has the session open gets
   `approval_resolved` with `decision: "approved"`, `resolving: true` and
   `by`; the prompt leaves the catch-up, and a connection that joins while
   the action runs gets that frame at the end of its catch-up. The final
   frame follows when the action ended, as before.
2. Who may answer: whoever is shown a prompt may answer it, and nobody
   else: a live connection of the ticket's principal, or a connection that
   was shown this prompt (a non-live heir of a starter that left), and
   only an owner-role connection for an owner ticket or the member's own
   connection for a member's, never an automation token. This applies only
   to tickets raised by a WebSocket turn; a ticket asked on Telegram or the
   TUI is answered there. A connection that was not shown a prompt answers
   as itself even in Main (where a threads.v1 connection otherwise acts on
   Main's chat), so its reply is a wrong code unless it is the ticket's own
   user.
3. A stop closes its turn's pending approvals at the moment of the stop,
   before the stopper is answered; an answer sent after that executes
   nothing. The `approval_resolved` for them may arrive before or after
   the turn's cancelled `stream_end`.
4. Only deliberate stops revoke approvals: `/stop` (any channel),
   an interrupt, the stop-on-disconnect policy, archiving the thread, and
   the shutdown drain's force-cancel. A turn that runs past a deadline,
   and a turn whose client goes away (a TUI disconnect, a WebSocket
   connection closing without that policy), leave their approvals
   answerable until they expire, as before this section.
5. The catch-up keeps at most 16 open approval prompts, each with its text
   cut to 4 KiB and then `truncated: true` on the `command_response` (new
   field); past that the oldest go and `stream_start` says `truncated`.
6. `thread.busy` and `session_info` agree: both say not busy once the
   turn's `stream_end` went out (unless another turn is queued), and a
   `thread.busy` op is sent at that moment.
7. Approvals revoked for too many wrong codes send their result notice
   ("Cancelled (K7Q2MX): … too many unmatched approval codes …") to the
   prompt's audience.

Everything here is behind `threads.live.v1`, except the additive optional
fields that every connection gets (three id fields, Message ids below;
`trace_id` on `stream_start` and `t_ms` on `stream_start`, `stream_delta`
and `stream_end`, Trace id and frame times below) and the approval
changes that are not frames of their own (who receives a prompt when the
starter is gone, the result notice's audience, a second answer never being
a wrong code, a stopped turn's approvals being revoked). A connection that
does not negotiate `threads.live.v1` otherwise receives the frames it
received before those fields were added; a reader that ignores unknown
keys is unaffected.

##### Negotiation

- `gateway_info.supports` adds `"threads.live.v1"` under the same gate as
  `threads.v1` (owner, or a member who may chat now; never an automation
  token): `["threads.v1","threads.memos.v1","threads.live.v1"]`.
- The client asks for it in `client_hello.capabilities` next to
  `threads.v1`: `["threads.v1","threads.live.v1", …]`. It is honoured only
  when `threads.v1` is honoured on the same connection; no frame confirms
  it (the `supports` list said it would be).
- "Live connection" below means a connection that negotiated it. "Same
  principal" means the owner's connections, or one member's connections;
  nothing in this section ever crosses principals. "Has the session open"
  means the connection opened it with `session_switch` `switch`/`watch` or
  sent a `chat_message` into it (the existing `Watches` rule; Main counts
  like any other thread). Opening a session another principal owns is
  refused `forbidden` as before, and such a connection gets no frame of
  the session's turns.
- `by` everywhere is the `client` name another connection sent in its
  `client_hello` (sanitized, at most 64 characters); absent when that
  connection sent none.

##### Message ids (every connection; optional fields, old clients ignore them)

- `stream_start.user_message_id` (string): the stored row of the turn's
  user message (the `id` thread history uses). Absent when the message
  could not be stored.
- `stream_end.message_id` (string): the stored row of the reply. Absent
  when nothing was stored: silent or empty reply, error, cancelled turn.
- `command_response` `command:"steered"` gains `message_id` (string): the
  stored row of the folded message. Absent when it could not be stored.
- Clients match messages by id. An id can name a row that is later removed
  (compaction replaces old rows with a summary; a thread can be deleted),
  so a client must accept that `thread_history` no longer has it. The
  stored reply can also differ from `stream_end.content` (for example a
  context warning appended to the stored row); the stored row is what
  history returns.

##### Trace id and frame times (every connection; optional fields, old clients ignore them)

- `stream_start.trace_id` (string): the turn's trace id, 32 hex digits,
  random and opaque. The same id is on the gateway's log lines for the
  turn and on its LLM call log records (docs/performance.md), so a client
  that shows or logs it gives the operator something to search for.
  Absent when the turn has none.
- `t_ms` (integer) on `stream_start`, every `stream_delta` and
  `stream_end`: the gateway's monotonic clock in milliseconds since the
  gateway process started, read as the frame is handed to the
  connection's send buffer. Absent when zero; other frames never carry
  it.
- Use `t_ms` only as differences between frames of the same connection's
  lifetime: `t_ms` of the first delta minus `t_ms` of `stream_start` is
  how long the gateway waited for the model; the same difference between
  the client's own arrival times, minus that, is what the network and the
  client added. It is not a wall-clock time, it cannot be compared with a
  client clock, and it starts again when the gateway restarts (a client
  that reconnects to a restarted gateway sees smaller values).
- Mirrors and catch-up: the value is decided once per frame, so a
  mirrored frame carries the same `t_ms` and `trace_id` as the starter's.
  A catch-up replays `stream_start` with its original `t_ms` and
  `trace_id`; a merged catch-up `stream_delta` carries the `t_ms` of the
  last delta merged into it (as its `seq` does), so those frames are
  older than their arrival and tell a late joiner nothing about its own
  network. The `stream_end` of a turn stopped from another connection is
  stamped like any other.

```json
{"type":"stream_start","session_key":"tui_acme_1","request_id":"req_9","user_message_id":"m-0046","trace_id":"0123456789abcdef0123456789abcdef","t_ms":734021}
{"type":"stream_delta","session_key":"tui_acme_1","request_id":"req_9","delta":"Job B ","t_ms":735310}
{"type":"stream_end","session_key":"tui_acme_1","request_id":"req_9","content":"Job B …","message_id":"m-0047","t_ms":738890}
```

##### Sequence numbers (live connections)

Every frame of a turn sent to a live connection carries `seq` (int, from
1, strictly increasing over the turn's frames; the same frame has the same
`seq` on every connection): `stream_start`, `stream_delta`, `tool_event`,
`stream_end`, the turn's `error_response`, `command_response`
`command:"approval"` (the prompt) and `thread_message`. A turn is
identified by its `request_id` (the starting connection's). Client rule:
per `request_id`, drop any frame whose `seq` is not above the highest one
already applied; that is all a client needs for "no gap, no duplicate"
with catch-up below. Numbers can be skipped on one connection (a dropped
delta, the sender's own `thread_message`); a skip is not an error. Frames
to connections that are not live carry no `seq`.

##### Live mirror

A turn started by one connection is mirrored to every other live
connection of the same principal that has the session open. Mirrored
frames are the same frames the starter gets (same `type`, `session_key`,
`request_id`, `seq`, content) plus:

| field | type | meaning |
|---|---|---|
| `mirror` | bool, always `true` | this connection did not start the turn |
| `by` | string | the starting connection's client name (absent: none) |

and `stream_start` (mirrored) also carries `user_message`, the stored user
message the turn answers, in the thread history message shape:
`{"id","role":"user","content","timestamp","media"?:[{"id"}]}` (absent
when it could not be stored).

```json
{"type":"stream_start","session_key":"tui_acme_1","request_id":"req_9","seq":1,"mirror":true,"by":"aegis-mac",
 "user_message_id":"m-0046","user_message":{"id":"m-0046","role":"user","content":"Now compare with job B","timestamp":"2026-01-01T10:05:00Z"}}
{"type":"stream_delta","session_key":"tui_acme_1","request_id":"req_9","seq":2,"mirror":true,"by":"aegis-mac","delta":"Job B "}
{"type":"tool_event","session_key":"tui_acme_1","request_id":"req_9","seq":3,"mirror":true,"by":"aegis-mac","tool_name":"WebSearch","event_type":"start"}
{"type":"stream_end","session_key":"tui_acme_1","request_id":"req_9","seq":9,"mirror":true,"by":"aegis-mac","content":"Job B …","message_id":"m-0047"}
```

- The turn's `error_response` (for example `ai_error`) goes to live
  connections with `seq` and the turn's `request_id` (the starter's), and
  to mirrors also with `mirror: true` and `by`; it is followed by the
  turn's `stream_end`. It is never in a catch-up, so its `catchup` field
  is never set. A starter that is not live gets today's frame (no
  `request_id`, no live fields).
- Not mirrored: `command_response` `queued`/`steered`/`dropped` (they
  answer one connection's own request), `session_info` (sent to every
  connection that has the session open, as today), thread ops.
- A mirror connection's frames are a client's business only; nothing a
  mirror connection sends changes the turn except the chat frames below.
- Slow clients: as today, a mirrored `stream_delta` is dropped for a full
  send buffer and any other frame closes that connection (1013); the
  starter and the other mirrors are not affected. A client that saw a gap
  in `seq` among deltas may ignore it: `stream_end.content` is the whole
  reply.
- When the starting connection is gone, its frames go to the connections
  that have the session open (as today); live ones receive them as mirror
  frames.
- Access while a turn runs: a connection whose token is revoked is closed
  at once and gets nothing more. A member disabled or removed while one of
  their turns runs stops receiving mirror frames at the first frame after
  the registry check, which runs at most every second per connection
  (the connection is then closed, as the members watcher also does within
  a second).

##### Catch-up (late join)

A live connection that opens the session while a turn of the same
principal is running (or is first found watching it when the next frame
of the turn is sent) is first sent a catch-up of the turn so far, then the
live frames, with no gap and no duplicate:

1. `stream_start` (mirror, its original `seq`, `catchup:true`, with
   `user_message`; `truncated:true` when part of the turn was dropped from
   the buffer).
2. The turn's buffered frames in order, each with `catchup:true` and its
   original `seq`. Consecutive deltas are merged into one `stream_delta`
   whose `seq` is the last merged one's. A buffered `tool_event` has
   `args` and `result` cut to 2 KiB each and then `truncated:true` (the
   stored history has the whole result). Only open approval prompts are
   in the buffer (at most 16, each with its text cut to 4 KiB and then
   `truncated:true`); a prompt leaves it as soon as an answer binds it or
   it ends.
3. The latest `thinking` tool event, when nothing came after it (ticks are
   not buffered), and an `approval_resolved` `resolving:true` for each
   approval of the principal in this session that was answered "yes" and
   whose action still runs.
4. Then the turn's next frames, live.

The buffer is bounded by one budget: at most 256 KiB of encoded frames per
turn. Past it, the oldest frames other than reply text and open approval
prompts go first, then the oldest reply text, and the catch-up's
`stream_start` says `truncated:true` (the text so far is incomplete;
`stream_end.content` is whole). The turn's catch-up ends when its
`stream_end` is sent: a connection that opens the session after that gets
no catch-up, and `session_info` and `thread.busy` (sent at that moment)
from then on say busy only when another turn is queued. A connection that is caught up once is not caught up again
for the same turn.

##### Cross-device steering

A message sent from a live connection into a session whose running turn
was started by a live connection of the same principal is offered to that
turn exactly as steering works for one connection today (folded at the
next round boundary; otherwise it queues and runs next). The sender gets
`command_response` `queued` (with the steer text) and, once folded,
`command_response` `steered` with `message_id`; it sees the running turn's
frames as mirror frames. Every other live connection of the principal that
has the session open (the starter included) gets the folded message as a
frame of the running turn:

```json
{"type":"thread_message","session_key":"tui_acme_1","request_id":"req_12","into_request_id":"req_9","seq":6,
 "steered":true,"by":"aegis-iphone","message":{"id":"m-0048","role":"user","content":"Also check job C","timestamp":"2026-01-01T10:05:20Z"}}
```

`request_id` is the folded message's own request, `into_request_id` the
running turn's, `seq` its place in the running turn (a late joiner's
catch-up replays it with `catchup:true`), `by` the sender. Sent once, when
the message is stored (before any frame of the turn produced after it).
The sender does not get it (its `steered` notice says the same), so its
`seq` skips that number. Never across principals; automation tokens are
never live. A message from a connection that is not live, or into a turn
started by one, keeps today's per-connection scope.

##### Interrupt and stop

`chat_message` gains `mode` (string): `""` or absent = a normal message;
`"interrupt"` = stop the session's running turn and every turn queued
behind it (exactly `/stop`), then run this message as the next turn.
Honoured only on live connections (others: `mode` is ignored, as today);
any other value is refused `invalid_request` (`request_id` echoed). It
works on any session the connection may write in, whichever device of the
principal started the running turn.

The interrupting message is checked before anything is stopped:

- An empty interrupt (no text, no attachments) is refused
  `invalid_request` (`request_id` echoed) and stops nothing; to stop
  without a new message, send `/stop`.
- An interrupt whose text is an approval reply (`yes <code>`) is that
  reply, and one whose text is a slash command is that command: neither
  stops the turn, except `/stop` itself.
- Attachments that cannot be used (not an owner token, not uploaded) are
  refused as for a normal message, and nothing is stopped.

A member's interrupting message is a turn like any other (turn rate,
budget with its reserve, mid-turn cap, one running turn): it is admitted
only after the stopped turn has ended and been charged, and it may then be
refused for the member's limits (the stopped turn stays stopped).

`/stop` from any connection of the principal stops the turn whichever
device started it (as today for the session); the stopper gets today's
`command_response` `stop`.

The stopped turn: its partial reply is NOT stored (unchanged `/stop`
behaviour: nothing of a cancelled turn's reply is kept). Live
connections that were receiving it (starter and mirrors) get:

```json
{"type":"stream_end","session_key":"tui_acme_1","request_id":"req_9","seq":7,"content":"","cancelled":true,"by":"aegis-iphone"}
```

`cancelled` (bool, only `true`, only on live connections); `by` the
client name of the connection that stopped this turn (recorded against
the turn itself, so a stop that lands as one turn ends and the next starts
never names the wrong turn; absent: unknown, the shutdown drain, a stop
from Telegram, the TUI or a connection without a client name).
Connections that are not live get nothing for a cancelled turn, as today.
A live connection whose queued message was dropped by the stop gets
`command_response` `command:"dropped"` with its `request_id` (no
`stream_start` ever came for it). The stopped turn's pending approvals
are revoked when the stop is deliberate (Approvals, below).

##### Approvals

- A turn's approval prompt (`command_response` `command:"approval"`) goes
  to the starting connection and to every other live connection of the
  same principal that has the session open (a mirror frame:
  `mirror:true`, `by`, `seq`; a late joiner gets it in its catch-up while
  it is open). On live connections it also carries `approval_code`
  (string, the code to answer with) and `approval_expires_at` (RFC 3339
  UTC: when it stops taking an answer, so a client can count down; the
  text's "Expires in 5m0s" is fixed when the prompt is written). When
  the starting connection has
  gone, the prompt goes to the connections that have the session open and
  may answer it: owner-role connections for the owner's tickets, the
  member's own connections for a member's; never an automation token,
  whatever its client name (on `main` before this change the prompt went
  only to the starting connection, so it was lost once that connection
  had gone). Connections that are not live get today's text.
- Whoever is shown a prompt may answer it, and nobody else: any live
  connection of the ticket's principal (it is shown the principal's
  prompts in the sessions it has open), or a connection that was shown
  this prompt (a non-live heir); always an owner-role connection for the
  owner's ticket or the member's own connection for a member's, never an
  automation token. This binding covers tickets raised by a WebSocket
  turn; a ticket asked on Telegram or the TUI is answered there.
- Any of them answers with the usual chat reply (`yes <code>` / `no
  <code>`) in that session. The ticket is single use: exactly one answer
  binds it (the approval manager decides under its lock), and only that
  one acts.
- When a "yes" binds the ticket, every live connection of the principal
  that has the session open gets `approval_resolved` with
  `decision: "approved"`, `resolving: true` and `by` at once: the prompt is
  no longer open. Then, once the outcome is final (for an approval, once
  the action finished), they all get:

```json
{"type":"approval_resolved","session_key":"tui_acme_1","approval_code":"K7Q2MX","decision":"approved","by":"aegis-iphone"}
```

  `decision`: `approved`, `denied` or `expired`. `by`: the client name of
  the connection whose answer bound the ticket, live or not (absent for
  `expired`, for a revocation, for an answer from Telegram or the TUI or
  from a connection without a client name). `reason` (string, omitted
  otherwise): `turn_stopped` (its turn was stopped, below) or
  `too_many_bad_replies` (the session's wrong-code limit revoked it).
  While the turn runs, these frames are sent in the turn's order (after
  the prompt) and the prompt leaves the catch-up buffer as soon as an
  answer binds it, so a late joiner sees an open prompt only while it is
  open, then the `resolving` frame while an approved action runs, then
  nothing of it.
- The result notice ("Approved (K7Q2MX) and done: …", "Denied (K7Q2MX): …",
  "Approval K7Q2MX expired …", "Cancelled (K7Q2MX): …") goes to every
  connection that was shown the prompt and is still open (starter,
  mirrors, catch-up joiners, heirs) and, when the starter has gone, to the
  connections that may answer it. On live connections it carries
  `approval_code`; it has no `seq`.
- A second answer is never a wrong code: any reply to a code that is
  being carried out, or was resolved in the last 10 minutes, in the same
  session by the same principal, is answered and changes nothing. A live
  connection gets `approval_resolved` with the ticket's state (while an
  approved action is still running: `decision: "approved"`,
  `resolving: true`, then the final frame to every live device when it
  ends); another connection gets a `command_response` `approval` text
  saying how it stands. This covers the loser of two answers sent at the
  same moment.
- Approvals belong to their turn. When a turn is stopped deliberately
  (`/stop` on any device or channel, an interrupt, the stop-on-disconnect
  policy, archiving its thread, the shutdown drain's force-cancel), its
  pending approvals are closed at the moment of the stop, before the
  stopper is answered, and revoked as denied with
  `reason: "turn_stopped"`, on every channel (Telegram and the TUI get the
  "Cancelled (K7Q2MX): …" notice in their chat); live devices get
  `approval_resolved` `decision: "denied"`, `reason: "turn_stopped"`; a
  later answer gets that same resolution and executes nothing, and the
  stopped turn cannot ask for another. The `approval_resolved` may arrive
  before or after the turn's cancelled `stream_end`. An approval whose
  turn ended normally, ran past a deadline, or lost its client (a TUI
  disconnect, a connection closing without the stop policy) stays
  answerable until it expires, as before (approvals do not block the
  turn).
- Approvals revoked for too many wrong codes in the session
  (`reason: "too_many_bad_replies"`) send their "Cancelled (K7Q2MX): …"
  notice to the connections shown the prompt.
- Members never see or answer the owner's approvals, nor the owner a
  member's; automation tokens never approve (unchanged).

##### History-less open

`session_switch` `switch` and `watch` from a `threads.v1` connection may
carry `"history": false`; the answer (`switched`/`watched`) then omits
`history`. Only the JSON value `false` does this: `[]`, `true`, `null` and
an absent field are unchanged. Threads clients read history with
`thread_history` instead.

##### Errors

| code | when |
|---|---|
| `invalid_request` | `chat_message.mode` other than `""`/`"interrupt"`, or an interrupt with no text and no attachments (live connections; `request_id` echoed) |
| `forbidden` | interrupting or stopping a session the connection may not write in, or opening one it may not see (unchanged access rules) |

##### Ordering guarantees (per connection)

- A turn's frames arrive in `seq` order: `stream_start` first,
  `stream_end` (or the cancelled `stream_end`) last; catch-up frames before
  any live frame of the same turn.
- A folded `thread_message` arrives before any frame of the running turn
  produced after the fold.
- `approval_resolved` arrives after the `approval` prompt it resolves (a
  late joiner that was not sent the prompt may get it alone, and ignores
  it).
- The turn's frames are sent without holding any lock of the turn's; a
  connection that cannot keep up is closed without delaying the others.
- Nothing is guaranteed across connections, nor between a mirror and the
  starter.

##### Watch

The Watch relay targets Main; Main is a thread like the others here (its
turns are mirrored to the principal's other live connections). Nothing in
this section changes what a connection without `threads.live.v1` gets,
except the approval changes listed at the top.

#### Not in this version
Synced read state; drafts; pushing memo changes to other devices.

#### Owner CLI

`conduit thread list` lists the owner's threads and only counts each
member's (`--principal m_<name> --titles` prints a member's titles, marked
as their private data). `conduit thread delete <id> [--principal P] --yes`
deletes one archived thread (row, session, messages and their gateway.db
search rows, saved surface, dead letters, its memo with its notes and media
ids, and its due record in one transaction, which also queues its search.db
purge, the removal of the memo's Brain copy and the audit line in
`<data_dir>/logs/threads.jsonl`; the command then does them, and anything
that fails stays queued for the gateway's next run). It refuses an
open thread, Main, a thread active in the last 10 minutes, and runs only
while the gateway is stopped (pidfile check; `--offline` to skip it), since
running turns and pending approvals live in the gateway's memory. `conduit thread
memo list|show [--notes]|delete` reads and deletes the owner's memos (a
member's need `--principal m_<name> --private`; `list` shows kind and
coverage, `show` labels a summary as a model's and `--notes` prints the
first-level notes kept as evidence; `delete` needs `--yes`, the gateway
stopped or `--offline`, and also removes the memo's Brain copy; a pending
search purge of the session stays queued). `conduit
thread retention status` prints the trusted clock, any anomaly (a clock
jump stays until `accept-clock`), the deletion mode and when deletion and
summaries were enabled; `retention accept-clock --yes`
makes the wall clock trusted (after a long downtime or a fixed clock) and
clears the due records. `conduit maintenance run-task thread_retention
[--dry-run] [--offline]` runs the same routine as the gateway, but the
gateway's own run is the deleter: without `--offline` (the nightly timer
never passes it), with `--dry-run`, a running gateway or the agent's shell
it only plans (each due thread, by id, with what would happen, why, and
the earliest deletion time). With `--offline` and the gateway stopped it
writes verbatim memos (never a summary: no model calls from the CLI),
deletes due threads whose memo covers them past the grace the gateway
recorded (it never advances the trusted clock), does the queued search
purges and audit lines (Brain copies wait for the gateway) and sweeps
search.db rows of sessions that no longer exist; the
delete transaction's own checks are its safety (a running turn cannot be
seen). `thread list` shows each archived thread's earliest deletion time
and memo state, and automatically archived threads as "kept (archived
automatically)". `thread delete`, `thread memo delete`, `retention
accept-clock` and a real `thread_retention` run are refused in the agent's
shell (`CONDUIT_TOOL_SHELL`, like `config accept`) and by the Bash tool.
A member purge deletes the member's threads
with their sessions, and their memo, memo spend and due rows and their
queued Brain work, purging the search rows of sessions whose purge was
still queued (the queued purge stays for the gateway; their Brain copies
go with their own brain.db).

### Tool policy table

Capability `tool_policy.v1` (owner tokens; `gateway_info.supports` lists it
when the table can be changed while the gateway runs). The table says, per
tool action class, whether the agent's action is allowed, asked about or
denied. It is a runtime setting (docs/settings.md): a change is stored in
the gateway database, applied at once and recorded with the client's name.

After `client_hello`, and whenever the table changes (from any client, the
TUI config editor or `conduit settings`), the gateway sends:

```json
{"type": "tool_policy", "mode": "shadow", "default": "allow", "editable": true,
 "classes": [
   {"class": "email.send.agent", "decision": "ask", "source": "default"},
   {"class": "message.group", "decision": "deny", "source": "database"}
 ]}
```

`classes` is sorted by class. `source` is `default` (built in), `config`
(config.json) or `database` (a runtime setting, which wins). The most
specific class entry decides an action; `default` decides when none
matches. With `editable` false the table is read-only (the policy is off,
or the gateway cannot store settings).

To change one entry:

```json
{"type": "tool_policy_set", "request_id": "r-17", "class": "message.group", "decision": "ask"}
```

`decision` is `allow`, `ask` or `deny`; an empty string removes the entry,
so the built-in default for that class applies again. `class` is dotted
lower-case words (`[a-z0-9_]`, at most 8 parts, 80 characters). The reply
to the sender is a `tool_policy` carrying the `request_id`, or an
`error_response` with the `request_id` and code `policy_not_allowed` (not
an owner connection, capability not declared, or not editable),
`invalid_request` or `policy_failed`. Every client showing the table, the
sender included, also gets the new `tool_policy` without a request id.

Only the class table is reachable from a client. The policy mode, the
owner's targets and the recipient lists are not.

## House view

The owner's house, in 3D or as a blueprint, with the home devices where
they are: live state, the same controls as an `entity` node, and the Home
Assistant automations with what starts them and what they act on. The
drawing is the client's. The gateway keeps the plan and the devices'
places (`internal/house`, `internal/gateway/house*.go`).

It is off until a plan is imported:

```bash
conduit house import house.json --id home
```

`houseplan` makes such a file from Polycam scans of a house:
[house-plan.md](house-plan.md).

`conduit house list` shows what is stored (counts only) and
`conduit house remove <id>` takes one away; its placements stay for when it
is imported again. Both changes are refused from the agent's shell, and a
running gateway notices them within two seconds.

#### The plan

A JSON document, `format` `parametric-floor-plan`, `version` 2, in metres:
`floors` (`id`, `name`), `parameters` (`id`, `name`, `group`, `default`,
`min`, `max`) and `entities`, the drawing: each has a `floor`, a `layer`, a
`kind` (`area`, `hole`, `line`), points `p` (x, y pairs) and heights `z`,
and `d` and `zd`, how far each point moves per metre of a parameter. The
areas of the layer `rooms` with a `name` are the rooms.
`internal/house/testdata/sample.json` is a small invented example. Import
checks everything (at most 4 MiB, 16 floors, 200 parameters, 20,000
entities, finite numbers) and stores the file as it is in
`<data_dir>/houses/<id>.json` (0600).

A plan is private. The directory is outside what the agent's file tools can
read; the agent is told room names and which device is where, never the
drawing. A backup holds it.

`GET /api/houses/<id>/plan` answers with the stored file (gzip when
accepted, an `ETag`, 304 on a match) to owner tokens, and to a member's
while the owner shares a home tile with the house and the member's home is
on. 404: no such plan.

#### The node

```json
{"type": "house", "view": "3d", "floor": "ground"}
```

`house` (default `home`) is the plan's id, `view` is `3d` (the default) or
`blueprint`, `floor` the floor it opens on. It is a leaf, usually a home
tile of its own. A house without a plan is still a valid node. Clients that
did not declare `house.v1` are sent a line of text instead.

While the node is visible, the devices placed in that house and the
automations are shown entities, exactly like those on `entity` nodes:
their state is pushed and `entity_command` takes them. Tiers, prompts,
codes, the tool policy, rate limits and the audit are unchanged; placing a
device allows nothing by itself.

#### Frames (`house.v1`)

Listed in `gateway_info.supports` once a plan is stored that the connection
may see (sent again when that changes). A client declares it in
`client_hello`. `house` may be left out for `home`.

| Client sends | Answer |
|---|---|
| `house_get` {request_id, house} | `house_state`, and from then on every change |
| `house_place` {request_id, house, entity, floor, x, y, z, room, dx, dy, ox, oy, label, shows, camera} | `house_result`; also moves a device |
| `house_unplace` {request_id, house, entity} | `house_result` |
| `house_entities` {request_id, house, query, after, limit} | `house_entities_list`: entities not placed yet (`id`, `name`, `domain`, `area`, `controllable`), by id, at most `limit` (100, up to 200); `more` says to ask again with `after` = the last id |

`shows` is what a device is drawn as: `light` or `switch`. It is for a
`switch` that turns a lamp on; without it an app decides by itself. Left out
of `house_place`, what was stored stays. It changes the drawing only:
commands, tiers and prompts follow the entity. A gateway that keeps it says
`shows: true` in `house_state`.

`house_state` holds `plan` (the plan route's ETag without quotes; absent
without a plan), `rev`, `placements`, `editable` (this connection may place
devices), `automations` (`id`, `name`, `triggers`, `targets`: entity ids)
and `relations` (false: nothing is known of any automation's triggers and
targets). It is sent again when the plan or the automations change.

`house_changed` {house, rev, placed or removed} tells the owner's other
connections of one placement. A client whose `rev` is not the one before
sends `house_get`.

`house_result` {request_id, ok, code, message, house, rev, placed}: `placed`
is the placement as stored. Codes: `invalid_request`, `no_plan`,
`unknown_entity` (the gateway does not know it, or it is a scene, script or
automation, which has no place), `not_placed`, `full` (500 devices a
house), `rate_limited`, `not_allowed`, `unavailable`.

A placement's `x`, `y` are in the plan's frame at the parameters' default
values and `z` is the height in the building, a floor's own height
included. In a room it also has the `room`'s name and `dx`, `dy`, the
fractions (0 to 1) of the room's bounding box from its low corner; the
gateway fills them in when the client leaves them out. A client that knows
the room places the device by the fractions, so it stays in its room when a
parameter moves the walls or a newer plan is imported, and by `x`, `y`
otherwise.

A device outside the walls (a porch lamp) has `ox`, `oy` too: `room` is then
the nearest room, `dx`, `dy` name the point of it nearest to the device, and
the device is `ox` metres north and `oy` metres west of that point. So it
keeps its distance from the wall when the wall moves. Both or neither; at
most 20 m. `x`, `y` is where it really is. A client that does not know them
draws the device at the wall. When such a client changes something else
about the device, or takes back its own change, it stays outside; when it
moves the device it is in the room it was moved to. A gateway that keeps
`ox`, `oy` says `outside: true` in `house_state`; an older one would drop
them, so a client must not place a device outside there.

#### Cameras (`house.cameras.v1`)

A client that declares `house.cameras.v1` besides `house.v1` can place the
cameras of `/api/cameras` too ("Cameras" above) and is told where they are.
A camera's `entity` is `camera:` and its id in the camera list. No home
entity has a colon in its id, so it is never taken for one; a Home
Assistant `camera.*` is an entity like any other. A camera has no entity
state: its name, whether it is online, its stills and its live view come
from `/api/cameras`.

`house_entities` lists the cameras among the entities (`domain` `camera`,
`area` `UniFi camera`). `house_place` takes one the camera system knows
(else `unknown_entity`), or one that is in the house already. A camera that
is offline, was removed from the camera system, or whose relay is off keeps
its place until the owner takes it out.

A client that did not declare it gets no placement of a camera; a
`house_changed` about one reaches it with a `rev` and neither `placed` nor
`removed`. The same goes for a member without the cameras switch
(`conduit member set <name> --cameras on`): they are not told that there is
a camera. When the switch changes, `house_state` is sent again. The `Home`
tool neither lists nor places cameras.

A door may have a `camera`: whose picture an app shows while it asks whether
to unlock or open it. It is `camera:<id>`, or `none` for no picture. Absent
from what the gateway sends, nothing was chosen, and the app picks one of the
cameras placed near the door. In `house_place`, left out means as it was, and
`auto` takes a choice back. A camera that the camera system does not know is
refused with `unknown_entity`, unless it is placed or chosen already. A
gateway that keeps it says `door_cameras: true` in `house_state`. Whoever is
not told of cameras is not told of the choice, and cannot change it. It
allows nothing: neither the unlock nor the picture depends on it, and
`/api/cameras` checks access as ever. The gateway knows of no link between a
UniFi Access door and a camera in the same reader: Home Assistant names the
door by its id in Access and the camera by its hardware address.

#### Members and the agent

A member sees the house on a tile the owner shares (Widget `share`, which
says so when it asks). They get the whole plan, but only the placed devices
granted to them, no automations, and cannot place anything.

The `Home` tool's `rooms` lists the rooms with the devices in each, and
`place` puts a device in the middle of a room once the owner has approved
it, in a live conversation only. With `outside` (`north`, `south`, `east` or
`west`) the device goes outside, 0.6 m before the room's outer wall on that
side; a side without an outer wall is refused. Taking devices out is done in the app.

## Focus timer

One focus timer (25 minutes of work, a break, a longer one after four) per
person, the same on every app of theirs. The apps hold its rules and work
alone; the gateway keeps the state they agreed on last. It never starts the
next phase or ends one: a run past `ends_at` is done, and each app works
that out itself.

The gateway lists `focus.v1` in `gateway_info.supports` for the
owner's connections and a member's, each with their own timer (not for a
guest, and never for an automation token). A
client declares it in `client_hello` and is sent `focus_state` at once.

| Frame | Direction | Fields |
|-------|-----------|--------|
| `focus_get` | app → gateway | `device_id` (the app's install id, 8-64 of `[A-Za-z0-9_-]`): names the install behind the connection and asks for the state |
| `focus_update` | app → gateway | `request_id`, `op_id` (same form as `device_id`), `base_rev`, `acted_at` (when the person did it), `device_id`, `state`, `count_only` |
| `focus_activity_token` | app → gateway | `request_id`, `device_id`, `kind` start\|update, `token` (hex; empty forgets it), `environment`, `topic`, `activity_id` ([push.md](push.md#the-focus-timer)) |
| `focus_state` | gateway → app | `rev`, `by`, `acted_at`, `op_id`, `now`, `state`; after the hello, on `focus_get`, and when another connection changed it |
| `focus_result` | gateway → app | `request_id`, `ok`, `code`, `message`, and the fields of `focus_state` |

```json
{"type": "focus_update", "request_id": "r1", "op_id": "0f3a9c5e", "base_rev": 6,
 "acted_at": 1767711600000, "device_id": "install-0001",
 "state": {"phase": "focus", "state": "running", "ends_at": 1767713100000,
           "length_ms": 1500000, "span_ms": 1500000, "completed": 1,
           "day": "2026-01-06", "focus_min": 25, "short_break_min": 5, "long_break_min": 15}}
```

Times are milliseconds since 1970 on the gateway's clock: `now` lets an app
whose own clock is wrong correct for it.

| `state` | Meaning |
|---------|---------|
| `phase` | `focus`, `short_break`, `long_break` |
| `state` | `ready`, `running` (`ends_at`), `paused` (`remaining_ms`), `done` (`ends_at`: when it ended) |
| `length_ms`, `span_ms` | The phase's own length, and what the ring is full at (longer after five more minutes); at most a day |
| `completed`, `day` | Focus sessions finished on the person's own date |
| `counted` | This focus is in `completed` already |
| `focus_min`, `short_break_min`, `long_break_min` | The three lengths, 1 to 180 |

**Revisions.** A change made from the current `rev` is accepted and makes
the next one. Any other is refused with code `conflict` and the current
state: the app does the same action on that state, if it still makes sense,
and sends again. The same `op_id` twice is applied once. `rev` 0 with no
`state` means the timer was never used.

**Away.** An app keeps what the person did with its `acted_at`, and on
reconnecting compares it with the state's: the later action wins. A future
`acted_at` is held to now. The gateway never lets a day's `completed` go
down, and an app that finished a session while the timer moved on elsewhere
adds it with `count_only`, which changes nothing else.

**Who rings.** `by` is the install that changed the timer last. That device
rings when time is up; the others show it silently. An unanswered end is
said on the person's iPhones after 20 seconds.

Other codes: `invalid_request`, `rate_limited` (a burst of 30, then 2 a
second per connection), `not_allowed`, `unavailable`, and for tokens
`unsupported_topic` and `unsupported_environment`.

## Connecting a client

1. Build from this branch and enable the surface in the config:

   ```json
   "surface": { "enabled": true },
   "tools":   { "enabled_tools": ["Canvas", "Widget"] },
   "tls":     { "enabled": true }
   ```

   Add `Canvas` and `Widget` to the existing `enabled_tools` list. Run
   `conduit config accept`, then start the gateway.
2. Create a token for the device: `conduit token create --client-name
   aegis-mac --role owner`. The token is printed once. An `owner` token sees
   the home screen and may approve; an `automation` token is confined to its
   own sessions.
3. Read the certificate fingerprint: `conduit tls show`.
4. In the client, enter `https://<gateway host>:18790` and the token. On
   first connection it shows the certificate's fingerprint; compare it with
   step 3 and trust it.

### Invites

`conduit member invite <name>` prints a link, and draws it as a QR code:

`aegis://invite?u=<address>&c=<code>[&p=<fingerprint>][&t=1]`

| Parameter | Meaning |
|---|---|
| `u` | the gateway's address, `https` (or `http` with `t=1`), no trailing slash |
| `c` | the code: 128 random bits, base64url |
| `p` | SHA-256 of the one certificate to accept, bare hex. Without it the system decides |
| `t` | `1`: reach the address through the app's own tailnet node |

The client shows the address and waits for a yes, since anybody can write
such a link. Then it exchanges the code:

`POST /api/invite` with `{"code": "…"}` and no token →
`{"token", "principal", "name", "expires_at"?}`

- 401 `invalid_invite`: unknown, used, expired or withdrawn, or the member is
  disabled. The answer does not say which.
- 400: not such a body. 429: too many tries from this address (a refused code
  counts like a wrong token). 503: this server takes no invites.

A code works once: it is used up by the first exchange, also one that fails
after that. It is good for 30 minutes, at most 24 hours (`--valid`). The
gateway keeps a hash of it in `<data_dir>/members/invites/`, never the code,
and no backup has it. The token is made at the exchange and is in no link,
file or log. A client must check `p` before it sends the code, follow no
redirect, and send the code over plain `http` only inside a tailnet or to
this machine.

### Local network route

A client that reaches the gateway through a tailnet can use the local
network while both are on the same one, and the tailnet otherwise.
`gateway_info`, sent to an owner's or a member's connection, says where:

```json
"lan": {
  "identity_key": "<64 hex digits>",
  "urls": [
    { "url": "https://192.0.2.10:18790", "fingerprint": "SHA256:ab:cd:…" },
    { "url": "http://192.0.2.10:18789" }
  ]
}
```

- `urls` are base URLs to try, best first: `https` when `tls.enabled`, and
  `http` only while the plain listener is open to other machines (no
  `tailnet.only`, and no TLS or `tls.keep_plain`). Nothing is opened for
  this; `urls` is empty when no listener is on the network.
- `fingerprint` is there when the certificate is self-signed: accept that
  one and no other. Without it the certificate has an authority (`files`,
  `acme`), and only names on it are offered.
- `identity_key` is the gateway's Ed25519 public key. Like `gateway_id` it is
  derived from the token secret: the same at every address and after every
  restart, and another once the secret is replaced.
- `lan` is missing when the gateway has no token secret or `lan.enabled` is
  false. A client then forgets what it had learned. Automation tokens'
  connections are not sent it. Older clients ignore it.

**Proof before the token.** At another network the same private address is
somebody else's machine, so a client asks for proof first:

`POST /api/identity` with `{"nonce": "<64 hex digits>"}` and no token →
`{"gateway_id": "…", "signature": "<128 hex digits>"}`

The signature is over the label `conduit-gateway-identity.v1`, a zero byte,
`gateway_id` as sent (32 characters), a zero byte, and the nonce's 32 bytes.
400: the nonce is not exactly 32 bytes. 404: turned off, no token secret, or
an older gateway. 429: too many requests from this address. It signs nothing
else and says nothing else.

A client must

- take `lan` only from a connection that was itself encrypted and
  authenticated (the tailnet, or TLS it verified), never from plain `http`;
- make 32 new random bytes for every try, verify the signature with the
  saved key, compare `gateway_id`, and follow no redirect, before it sends
  its token;
- over `https` also check the fingerprint, or the system's trust without one.

**What plain `http` does not give.** The proof shows that the gateway
answered, not that nobody is in between: on `http` a machine on the same
network can pass the question on, read the token that follows and change
what is sent. Use `tls.enabled`. Aegis uses a plain address only after the
owner allows it.

**The tailnet's rules do not apply here.** `tailnet.allowed_tags` and
`tailnet.allowed_logins` are checked on the tailnet listener only. Anyone on
the local network can reach the plain or HTTPS listener when it is open, and
the token is what stops them. To keep the tailnet as the only way in, set
`tailnet.only` and leave `tls.enabled` off.

```json
"lan": { "enabled": true, "addresses": ["192.0.2.10"] }
```

`addresses` (up to 8 IP addresses or host names, no scheme or port) replaces
the ones the gateway finds: the private addresses of its network interfaces,
without loopback, link-local, tailnet, container, virtual machine and tunnel
ones. Set it in a container, whose own address is no use to others, or when
clients should use a name. Both keys need a restart and are security-sensitive
(`config.KeyRisk`).

### Household members

A household member (multi-user design, phase 1) connects with a member
token, from an invite or `conduit member invite <name> --token` (`role: member`, client name and
`principal` `m_<name>`). A member's SSH session is the same kind of
connection, opened by the gateway itself for a key added with `conduit
ssh-keys add --principal m_<name>` (reference/tui-ssh.md). Such a connection:

- acts for the member: its session user is `principal:m_<name>`, so every
  device of one member shares its sessions; it opens only its own sessions,
  and nobody else (the owner included) opens a member's session;
- gets the member tool set only (WebSearch, WebFetch with private addresses
  blocked, StatusUpdate, Canvas, Widget for its own conversation, and,
  from phase 2, Notes, Brain and MemorySearch over the member's own notes,
  profile, memory and conversations in `<data_dir>/members/<id>/`, and
  Reminders) and a
  prompt without any of the owner's context (it carries the member's own
  profile and remembered facts);
- is never described, and cannot draw, node types that the owner's clients
  declared in `client_hello.nodes`: a member's Canvas and Widget list only
  the built-in types, `describe` reports a client type as unknown, and a
  member's scenes are validated against the built-in types only, so a
  validation error never lists a client type;
- has memory only when the owner turned it on for them (`conduit member
  add` does by default, `--no-memory` does not; members added before phase
  2 have it off until `conduit member set <name> --memory on`). With memory
  off the member's catalog and prompt are exactly the phase 1 ones and no
  member file is opened or created. Working memory and the scratchpad are
  held in memory only (at most 200 facts and 50 items) and are dropped when
  the member's Brain is closed (idle, disabled, shutdown); long-term facts,
  notes and the profile are files;
- never receives the owner's home screen, home pages, saved views, client
  node or tool declarations or MQTT action bindings; with home on (phase 4, "Member home screen and
  devices" below) it gets a home screen of its own, the tiles the owner
  shares and the devices granted to it, and nothing else;
- `GET /api/media/<id>` answers it only for images recorded for the member
  in the media ownership index and, with home on, images on tiles the
  owner shares (an image stored before the index existed, with no record,
  only when shown on one of the member's own conversations' surfaces);
  its scenes may name a stored image id only when it is recorded for the
  member (otherwise: give the url again);
- runs one turn at a time across all of the member's sessions, and is told
  when a spending limit ends a turn. A turn started while another runs
  waits for it, first come first served: at most 4 wait per member and none
  longer than 5 minutes, after which it is refused. The client gets the
  `queued` `command_response` with the request id, as for a message queued
  behind its own session's turn, and the session is `busy` until the turn
  has run. `/stop` in that session, the disconnect policy, a shutdown and
  disabling the member end the wait; the message is then not stored. When
  the wait is over the member's switches, limits, spend and model are
  checked again as they are at that moment, and only then does the turn
  count. A turn already over a limit is refused at once, without waiting;
- answers on the model the owner chose for the member (`conduit member set
  <name> --model provider/model`), else on the gateway's default model;
  `session_info` names that model with `model_is_default` true. With a
  `--models` list a member (never a guest) may choose another allowed one
  for one conversation with `/model`: `session_info` then lists `/model`
  and `models`, `default` first, and a chosen model has `model_is_default`
  false. A choice the owner no longer allows counts for nothing from the
  next turn on. The model must belong to a configured, routable
  provider, have a price and be in the member's `--models` list if there is
  one. A provider marked `"free": true` in `ai.providers` (a model server of
  your own) prices all its models at 0, unless `ai.pricing_overrides` names
  them. On a model that costs nothing, whether marked free or priced at 0,
  the dollar budgets neither refuse a turn nor set anything aside for it;
  turns per hour, tool rounds and the other limits hold, and a fallback to
  a model that costs money happens only while the budget allows it. If the
  model cannot be used the turn is refused with a message that says to
  ask the person who runs the assistant: nothing else answers in its place,
  and the provider's `fallback_model` is not used for a member with a model
  of their own (for other members only when their list allows it);
- may answer only its own approval prompts;
- gets a member's reminder or scheduled task as an assistant message in the
  conversation it was set in: `thread.busy` to `threads.v1` connections,
  which fetch it like any message written outside a turn, and a
  `command_response` with `command` `reminder` to other connections that
  have the session open;
- is closed (code 4403) as soon as the member is disabled, removed or
  expires, or its token is revoked.

`gateway_info` says who the connection acts for once the install has
members (absent otherwise, which means the owner):

```json
"principal": { "id": "m_ana", "kind": "member", "display_name": "Ana" },
"features":  { "home_screen": false, "entities": false, "voice": false,
               "media_upload": false, "shared_space": false, "relay": false },
"plugins":   []
```

`plugins` names the plugins whose data endpoints
(`POST /api/plugins/<name>/ingest`, `query` and `call`) this member may
use, for a client that keeps records for one (training for `reps`, a food
log for `fuel`, health readings for `vitals`): it offers only what is
named and uploads nothing else. Missing or empty means none. It lists the
member's own plugins that take something from a device (docs/plugins.md,
"Members' devices"), never one shared from the owner's instance. The
owner's `gateway_info` has no `plugins`; the owner may use them all.

`gateway_id` (32 hex digits, on every connection) names the install: the
same at each of its addresses and for every token, and another for every
other install. A client that keeps records per person keeps them by gateway
and principal. It says nothing else and opens nothing.

`shared_space` and `relay` are true for a member with sharing on (phase 3,
"Household space and Relay" below); `home_screen` with home on, and
`entities` with home on, home devices running and at least one grant
(phase 4, "Member home screen and devices" below). The owner's `gateway_info` has no
`features`: the owner's client learns whether the household space is there
from the `shared_items` frame that answers a `shared.v1` hello.

`gateway_info` is sent again, in the same shape, to a member's live
connections when what it says they may use changes: memory, sharing, the
home switch, grants going from none to some or back to none, or anything
else that changes `features`, `plugins` or `tool_count`. A rename or a guest's expiry
coming closer does not re-send it. The owner's connections that declared
`shared.v1` get it again when the household appears (first member added)
or goes (last member removed); other owner connections never do. The
gateway notices registry changes within about a second and waits until the
registry has been quiet for a whole second, so a burst of `conduit member`
commands sends one frame; a connection whose frame would not change is sent
nothing. The client adopts the new frame; if the capabilities it would
declare have changed it reconnects (there is no second hello). A
`shared.v1` connection whose person may now share is sent `shared_items`
and `relay_mutes` right after that `gateway_info`, as after a hello; one
whose person no longer may is sent nothing more. This runs on the member
watcher, which needs the surface (rich clients) enabled.

Members' files under `<data_dir>/members` are refused in code to the
owner's file tools (Read, Write, Edit, Glob/List, Image, SCP, the Bash
working directory), whatever `tools.sandbox.allowed_paths` says
(`sandbox.DenyTree`). Bash commands naming them are refused too, but a
shell cannot be confined: that check is best effort, and the owner, as the
host's administrator, can always read the files.

`tools.web.member_deny` entries are checked when the config loads: an
entry that is not a CIDR, an IP address or a host name (a digits-and-dots
entry such as `203.0.113.300` counts as a mistyped address) stops the
gateway with `tools.web.member_deny: ["203.0.113.300"] is not a CIDR, IP
address or host name`. Earlier versions ignored such entries silently.

`features` is sent to members only; a client hides every feature that is
false. A member's `tool_count` is the member tool set and `skill_count` the number of skills
the owner shares.
Slash commands for members are limited to `/reset`, `/new`, `/stop`,
`/help`, `/commands`, `/context`, `/goodbye` and `/end`.

Ports: `port` (default 18789) is the plain HTTP and WebSocket listener;
`tls.port` (default 18790) is HTTPS and secure WebSocket. A client on the
same machine can use `http://localhost:18789` with no TLS at all.

### Member home screen and devices

Phase 4 of the multi-user design. Everything here is off for a member
until the owner turns it on (`conduit member set <name> --home on`), and a
member sees and controls no device until the owner grants it (`conduit
member grant <name> --area guest_room [--entity cover.garage_door]
[--max-tier direct|confirm] [--deny-entity switch.door_relay]`).

An area grant covers **every device in that area except security
devices**. A security device is (`entities.IsSecurity`, the one
definition):

| Device | Security |
|---|---|
| `lock`, `alarm_control_panel`, `button` (never grantable at all), `camera`, `siren`, `device_tracker`, `person` | always |
| `cover` | class `garage`, `gate`, `door`, any other class not listed below (e.g. `damper`), or no class; **not** `awning`, `blind`, `curtain`, `shade`, `shutter`, `window` |
| `binary_sensor` | class `door`, `window`, `garage_door`, `opening`, `lock`, `motion`, `occupancy`, `presence`, `tamper`, `safety`, `vibration`, a class Home Assistant does not define, or no class; **not** `moisture`, `battery`, `connectivity`, `plug`, `light`, `problem`, `smoke`, `gas` and the other defined classes |
| `sensor`, `event`, `button` | when it belongs to a device that also has a lock or alarm panel entity in Home Assistant's entity registry (a lock's battery level); otherwise not |

A security device can still be granted by its own id (`--entity`) where it
is grantable at all, so a garage door is possible only by id and, being
confirm tier, only with `--max-tier confirm` (each command confirmed by the
member). Locks, alarm panels, scenes and scripts are never grantable.
`max_tier` caps area grants too: with the default `direct`, confirm-tier
devices in the area (thermostats, covers, valves) are not covered until
`--max-tier confirm`.

**Limit:** a `switch` or `light` relay wired to a door opener or a gate
cannot be recognised as a security device; it looks like any switch. Grant
such an area with care, or keep the device out with the member's deny list
(`--deny-entity`), which always wins over area and entity grants
(`conduit member ungrant <name> --undeny-entity <id>` takes it off).

The device class comes from Home Assistant's state attributes (covers
included; for a cover it is internal and never sent to clients) and from
zigbee2mqtt's and the topic mappings' `device_class`; a class that is not
a plain ASCII name counts as unknown. Areas are stored and matched by
their stable id (Home Assistant's `area_id`), never by display name:
`--area` takes the id or the area's exact current name and stores the id,
so renaming the area changes nothing, and a look-alike or differently
cased name never matches. Devices with no stable area id (zigbee2mqtt,
topic mappings) are granted by entity id only. When a device newly falls
under an area grant (moved into the area, or new), the gateway logs a
warning and writes an `area_grant_covers` line to the member audit, once.
`conduit member grants <name>` lists every device granted by id or in a
granted area, with why it is or is not covered (`covered (entity)`,
`covered (area …)`, `not covered: security`, `not covered: tier`, `not
covered: denied`), the deny list, and grants that match nothing, from the
device index the running gateway writes to
`<data_dir>/members/home-index.json` (ids, domains, tiers, area ids and
names, and the security flag only). With home off a member's catalog, prompt and
frames are exactly those of phase 3. The owner's frames are unchanged in
every case.

**Capabilities honoured for a member's client** (in `client_hello`):

| Capability | For a member |
|---|---|
| `surface.v1` | as for the owner (own sessions only) |
| `surface.home.v1` | the member's own home screen, only with home on |
| `surface.home.pages.v1` | pages of the member's own, only with home on (`gateway_info.features.home_pages`) |
| `surface.views.v1` | the member's own saved views, only with home on (`features.saved_views`) |
| `surface.list.v1`, `surface.list.v2`, `surface.sheet.v1` | only with home on and when `gateway_info.supports` lists them: the member has a plugin of their own with tiles |
| `entities` | only with home on, home devices running and at least one grant |
| `session.info.v1`, `shared.v1` | as before |

**The member's home screen** is sent only as whole snapshots, in the
home-scope `surface_op` frame the owner's clients know. Its `rev` increases
while the gateway runs but starts again after a restart: take every
snapshot as the whole home whatever its rev, never compare it with an
earlier one, and never expect a `widget.put` here. It is sent after the hello, on `surface_sync` with
scope `home`, after every change of the member's own tiles (on all of the
member's devices), whenever the owner changes a tile they share, and when
the owner changes the member's switch or grants. With home switched off
while connected, the client gets one empty snapshot and nothing after.

```json
{"type": "surface_op", "id": "so_1", "timestamp": "2026-01-01T10:00:00Z",
 "session_key": "", "scope": "home",
 "op": "snapshot", "rev": 7, "widgets": [
   {"id": "todo", "title": "My list", "slot": "home", "order": 10,
    "updated_at": "2026-01-01T09:58:00Z",
    "root": {"type": "checklist", "items": [{"id": "milk", "label": "Milk"}]}},
   {"id": "shared.trash", "title": "Trash day", "slot": "home", "span": 2,
    "updated_at": "2026-01-01T06:00:00Z", "shared": true,
    "root": {"type": "stack", "children": [
      {"type": "text", "value": "Monday"},
      {"type": "entity", "entity": "light.guest_room", "label": "Guest light"},
      {"type": "text", "value": "Unavailable", "style": "caption"}]}}]}
```

- The member's own tiles are written by the agent in the member's turn
  (`Widget` with slot `home`: put, patch, remove, clear, and the page,
  view, layout and rule actions). Their ids never start with `shared.`.
- **Pages.** To a client that declared `surface.home.pages.v1` the snapshot
  carries `pages` and each tile its `page`, as in "Pages"; other clients get
  neither. The pages and the place of every tile, shared and plugin tiles
  included, are the member's own: moving a shared tile changes nothing for
  the owner or anyone else. A tile nobody placed is on the main page. A tile
  the member moved carries `overridden` (`page`, `order`) and later puts
  leave it there; the agent's `place` or a reset does not.
- **Layouts, rules and sizes.** Page layouts, home rules and tile sizes are
  the member's own and work as on the owner's home, for a client that
  declared `surface.layout.v1`: `pages` carry `layout`, tiles their size
  limits, and `surface_place` its `order_ids` and `column`. A rule may match
  any tile the member is shown, shared and plugin tiles included. It is laid
  over their view and changes no tile, so removing it puts everything back
  where it was (on the owner's home the tiles a removed rule placed stay).
  A drag within a page pins the order (`overridden`: `order`), one to
  another page the page too. Guests cannot set any of them.
- **Refresh.** A member's own tiles take `refresh_every` and
  `refresh_instructions` ("Refresh"). At least an hour lies between two
  refreshes of a tile, and at most 6 of a member's tiles have a schedule.
  A refresh is one background turn as the member, counted against their
  limits; one runs at a time for the whole household, it waits while the
  member's own turn runs and gives way when they write. The schedule can be
  set or changed only while the member is in the conversation. A time that
  passed while the gateway was off is skipped. A tile with a schedule that
  the member closes returns with its next refresh. Clients are not sent the
  schedule.
- **Saved views** work as in "Saved views", from a list of the member's own
  (`surface_views`, `surface_view_show`, `surface_view_shown`). Nobody else
  sees them, and the same name in two people's lists is two views. A tile or
  page view holds the member's own tiles only, never a plugin's or a shared
  one, and only the built-in node types.
- `plugin.<plugin>.<view>` is a tile of a plugin the member has as their
  own (docs/plugins.md "Members' tiles"), drawn from their records, and
  `plugin.<plugin>.<view>.<12 hex>` a sheet this connection has open. The
  ids are the ones the owner's tiles of the same plugin have; they mean the
  signed-in person's, so forget them when the person changes. Row actions,
  undo, compose, board actions, buttons, sliders, sheets and
  `surface_refresh` are sent and answered as on the owner's home screen.
  Every change arrives as a whole snapshot, `item_states` included: there is
  no `item.state` op for a member.
- `surface.list.v1`, `surface.list.v2`, `surface.sheet.v1` and
  `surface.refresh.v1` are in a member's `gateway_info.supports` while they
  have such a tile. The frame is sent again when that changes: a client
  that did not declare them reconnects to do so.
- A tile whose id starts with `shared.` and that carries `"shared": true`
  is one the owner shares: its buttons do nothing for the member, the
  devices on it that they are granted still work. It has no
  refresh and no fields. Its entity nodes stay controls (`entity_command`,
  "Devices" below). They, and metrics, gauges or sparks bound by
  `source`, show only devices granted to this member; any other becomes a
  `text` node "Unavailable" (no id, label, entity id or value of the
  original), an action loses its `mqtt` binding, and a node type one of
  the owner's clients declared becomes "Unavailable" too. Actions on a
  shared tile cannot be activated (`stale_action`).
- `shared.plugin.<plugin>.<view>` is a tile drawn by one of the owner's
  plugins, which the owner's config shares (`household_views`,
  docs/plugins.md "Sharing a tile with the household"); guests are not
  sent it. It holds display nodes and `entity` nodes, which stay controls
  for granted devices: no actions, sliders, `ref`,
  `href`, `detail` or tool arguments; row ids are positions, and change
  meaning when the tile does. It may carry `detail`, the tile's header
  line. When the owner stops sharing it the next snapshot is without it.
- `surface_dismiss` closes one of the member's own tiles (removed: member
  tiles have no schedule; a plugin's tile comes back when its content
  changes). On a shared tile it is answered
  `error_response` `read_only` with `widget_id` naming the tile: hide it on
  the device instead.
- `surface_check` ticks a checklist item on the member's own tiles; on a
  shared tile it is answered `read_only` (with `widget_id`).
- `surface_place` moves any tile the member is shown to one of their pages,
  with `order_ids` to where it was dropped (`column` is ignored);
  `surface_reset` forgets the move of a tile, or of a page's tiles. Both are
  answered by a home snapshot, also when nothing changed.
- Images on shared tiles may be fetched with the member's token while
  their home is on.

**Devices.** With `entities`, a member's client is pushed `entity_state`
for exactly the devices that are both on its scenes (its home screen with
the shared tiles, and its active session) and granted to it now: granted
by id or by area (security devices by id only; never what the deny list
names), of tier `direct`, or `confirm`
when the grant's `max_tier` is `confirm`. Locks, alarm panels, scenes and
scripts are never grantable and never shown; a device moved to a higher
tier or out of a granted area stops being shown at the next tick (250 ms),
and the grant is checked once more right before a command executes. When
the owner takes a grant back the next frame is a snapshot without it; a
member who is disabled, removed or expires is sent an empty home and
disconnected within a second (whether or not home devices run).

`entity_command` from a member works as for the owner on what it is
shown, with these differences: an ungranted device (or one that does not
exist) is answered `not_shown` with the same text; a `confirm`-tier
device asks for confirmation (`needs: "confirm"`) bound to this connection;
a `code` is never used (it is dropped before the commander), so an alarm's
lockout cannot be tripped or reset by a member; every command that would
run counts against the member's hourly limit (`entity_commands_per_hour`,
default 60, kept across restarts) on top of the per-device and global
limits, over which it is answered `rate_limited`. Members' commands use
their own set of per-device and global buckets (same rates as the
owner's), so a member can never make the owner's taps or agent
rate-limited; a device can therefore take up to twice its configured rate
when the owner and members both use it. Every decision is in the
member audit log (`logs/principals.jsonl`, event `entity`, with the entity
id, action, tier and outcome; never a value or code).

**The agent.** With home on, a member's catalog has the Home tool (when
the owner enabled it) seeing only the granted devices: `list`/`get` show
nothing else, an ungranted id is answered exactly like an unknown one, and
every `act` needs the member's own approval in their chat (no approval
exemption). The member's Display note says the home screen and, with
grants, the granted devices are there, without names.

**Sharing a tile (owner).** Once the household has members, the owner's
`Widget` tool gains the action `share` (`id`, `shared` true or false); an
install without members has exactly the Widget tool of before. Sharing
needs a person: a live owner turn (not a wake, a turn resumed after a
restart, cron, heartbeat or a tile refresh), then the owner's approval
(kind `home.share`) in their chat. The prompt shows the tile id and title,
the devices the tile names, whether a refresh schedule keeps writing to it
(its output becomes visible to members) and who will see it; the approval
is bound to the tile as it was (a tile changed meanwhile is not shared).
Unsharing needs a live owner turn but no approval. Refreshes keep running
as the owner and keep the flag. The owner's own frames never carry the
flag; the owner's `Widget list` marks shared tiles `shared_with_members`.
A plugin's tile is refused here: only the owner's config shares one
(docs/plugins.md "Sharing a tile with the household").
In a member's view a replaced device keeps nothing of the original node
(no id, slot, label or value).

**Rolling back past migration 21.** A gateway built before phase 4 can
open the database (the new columns and table are additive) but rewrites
the home table with its own query on the first home change: that deletes
every member's home tiles and drops the owner's shared flags (the owner's
tiles survive). `media_owner` is left unused, so members could no longer
fetch their own images. Before running an older binary against a
database a phase 4 gateway has used, take a backup (`conduit backup
create`) and expect to re-share tiles and members to rebuild their
homes.

**Guests** (`conduit member add <name> --kind guest --expires-in 48h`) are
members with an expiry and never any memory. Grants work as for any
member. At expiry every frame, tile and device is gone at once (the
connection is closed at the next token check, and every path checks the
registry first).

### Household space and Relay

From phase 3 the household can share on purpose (multi-user design 6.1 to
6.3). Nothing is shared implicitly: each person's notes, memory and
conversations stay their own.

- **Shared** (tool) is the household space: notes and lists in
  `<data_dir>/members/shared/shared.db`. Every item has an author and an
  audience, `"all"` or a list of people (`owner`, `m_<name>`); the author is
  always in it. Reads (list, get, search) return only items whose audience
  includes the caller, filtered in SQL in the statement that matches, ranks
  and limits. An item the caller cannot see answers exactly like an id
  that does not exist (`no such shared item`), and ids are 96 random bits.
  The author or the owner edits and deletes (the owner: items the owner
  can see); anyone in a list's audience adds and ticks entries; only the
  author changes the audience. Writes are capped per person (members:
  `limits.max_shared_items` 200, `max_shared_item_bytes` 8 KiB,
  `max_shared_bytes` 1 MiB; the owner: 1000, 32 KiB, 16 MiB) and the whole
  space at 64 MiB, and audited as `shared_write` in `logs/principals.jsonl`
  (author, session, item id, bytes; never text).
- **Published household notes**: `members/shared/published.md`, written only
  by the owner (`conduit member household publish --file FILE`, or the
  owner's agent with Shared `kind: "published"` after the owner confirms
  the exact text). Members with sharing on see it, fenced
  and cut to 4000 characters and 60 lines, in their prompt; it starts
  absent and is never generated. Nothing else shared ever enters a prompt:
  Shared and Relay results reach the model only inside the untrusted
  envelope.
- **Relay** (tool) passes a message to someone else. `send` shows the sender
  the exact text in their own channel (an approval prompt, `YES <code>`);
  only that person can confirm it, never the model. It is then delivered
  as a notice to the recipient's connections that declared `shared.v1`
  (`relay_notice` below) and their paired Telegram chats ("Message from Ana
  via Rex: …"), never as a message in the recipient's conversation and
  never starting a turn. The recipient's agent can read it later with
  Relay `inbox` (last 50, 30 days). A recipient with no connected
  `shared.v1` client and no paired chat is refused with an error: nothing
  is queued. Messages are at most 1000 characters (control characters
  removed); each person may ask for 10 an hour, refusals included
  (`conduit member household --relay-per-hour`); recipients can `mute` a
  sender (persisted).
- **Who takes part.** The owner, once the registry lists members; a member
  only with their sharing switch on (`conduit member add` sets it unless
  `--no-sharing`; members added before phase 3 have it off until `conduit
  member set <name> --sharing on`). With it off the member's catalog and
  prompt are exactly as before, and nobody can share with or message them.
  The system (cron, heartbeat, MCP, automation tokens) never has either
  tool. Both tools also need `"Shared"` and `"Relay"` in `enabled_tools`.
- **Household settings** (`conduit member household`, kept in
  members.json): `--member-names on|off` (default on; off, a member sees
  only the owner and themselves, and other members appear as "a household
  member" with an opaque sender handle instead of their id: see Frames), `--relay-members on|off` (default on; needs names on),
  `--relay-owner on|off` (default on; the owner may always message a
  member), `--owner-name NAME` (default "the owner").
- **Writes need a person.** Shared changes (create, update, entries,
  delete, audience), published notes, Relay `send` and `unmute` run only in
  a live turn: an interactive origin that is not a wake (sub-agent results,
  scheduled wakes) or a turn resumed after a restart. Cron, heartbeat and
  wake turns may read (enveloped) but never write. A `shared.v1` client's
  `shared_delete` and `relay_mute` are a person's own taps and count as
  present.
- **Published notes from the agent need the owner's confirmation.** The
  owner's agent may only propose them (Shared `kind: "published"`): the
  owner is shown the whole resulting text (or that the notes are removed,
  and that the new text replaces the current one) and the confirmation is
  bound to that text. `conduit member household publish --file F|--clear`
  and `conduit member household show` set and read them without the agent.
- **Relay details.** Refused requests (muted, unreachable) count toward the
  hourly rate, and the rate is checked before reachability, so asking
  cannot poll presence; counters are persisted (a member's in their usage
  ledger, the owner's in shared.db). A name that matches two people is
  refused (use the id; a `relay_mute` naming one is answered
  `invalid_request`); the confirmation shows name and id. Text that looks
  like an approval prompt or reply ("YES AB12CD", "APPROVAL NEEDED") is
  refused. Telegram shows a relay as a fixed header line, `From <name>, via
  <agent>:`, then every line of the text quoted with `> `.
- **Text hygiene.** Titles, bodies, relay text, published notes and display
  names lose (names: refuse) Unicode format characters: bidi overrides and
  isolates, zero-width characters, BOM. The untrusted envelope defangs
  markers after folding look-alikes (no-break and ideographic spaces,
  format characters, fullwidth letters and brackets).
- **Taking someone off a list** deletes their entries on it (they could no
  longer see or delete them); the list's author keeps theirs.
- **Usage without content:** `conduit member household usage` prints items
  and bytes per author, never titles or text. A full space tells a member
  to delete their own items. The owner still cannot read items shared
  between members.
- **What the envelope does not cover.** Shared and the relay inbox are the
  only direct paths from one person's text to another person's agent, and
  every such tool result is enveloped. The envelope is one hop: when an
  agent quotes or summarizes that text in its reply, the reply is its own
  words, stored in its own transcript and later seen by search, compaction
  summaries and recall like any web content it quoted. Replies written
  after a turn read household text are marked in the transcript
  (`untrusted_sources: "household"` in the message metadata) so this can be
  audited; they are not filtered. The REM cycle and Brain consolidation do
  not read transcripts (they read daily logs and working memory), so there
  is nothing to exclude there; the label is not yet used by compaction or
  search.
- Search ranks with FTS5 bm25 over the caller's visible items only; ranks
  are never returned, and other people's items are not in the ranking.
- `conduit member remove <name> --purge` deletes every item the member
  wrote (a list of theirs with all its entries), removes them from every
  audience and deletes their mutes and relayed messages either way. Items
  others shared with them stay. The database is opened with
  `secure_delete`, the FTS index uses `secure-delete` (SQLite 3.42+), and a
  purge ends with an index merge, `VACUUM` and a WAL truncate, so the
  purged text is not left in the files. `shared.db` is snapshotted by
  `conduit backup` like the members' Brains (a backup made before the purge
  still holds it).

#### Frames (`shared.v1`)

A client declares `shared.v1` in `client_hello.capabilities`. Frames are
sent only to a connection whose person may share now (the owner of a
household with members, a member with sharing on), and every frame is
checked again when sent: a member whose sharing is turned off stops
receiving at once. A connection that declared `shared.v1` while its person
may not share is sent nothing unsolicited, and its requests below are
answered `shared_result` with `ok: false`, `code: "not_allowed"` and its
`request_id`. A client that never declares `shared.v1` is sent none of
these frames and is answered nothing, so it sees exactly the frames it saw
before.

After the hello the gateway sends the current list (empty `request_id`),
then the person's mutes (`relay_mutes`, below):

```json
{"type":"shared_items","id":"shi_…","timestamp":"…","request_id":"",
 "items":[{"id":"sh_3f…","kind":"list","title":"Groceries","author":"m_ana",
   "updated_by":"owner","audience":["all"],"created_at":"2026-01-01T12:00:00Z",
   "updated_at":"2026-01-01T12:05:00Z","entry_count":3,
   "author_name":"Ana","updated_by_name":"the owner","audience_names":["everyone"],
   "can_change":true}]}
```

A note carries `body` (cut to 240 characters with `"truncated":true` in a
list), a list `entry_count`; `pinned` and `checked` appear when true.
When the household hides member names from this person, another member's
`author` and `updated_by` are that member's sender handle (below) and
`author_name` is "a household member".

**Sender handles.** Wherever a frame names a sender (`relay_notice.from`,
`relay_mutes[].sender`, an item's `author`), it is a handle `relay_mute`
accepts: the person id (`owner`, `m_ana`) when this person may see names,
otherwise an opaque `s_` and 16 hex digits. A handle is the same every time
for one recipient and one sender, differs between recipients (two members
cannot compare them), and says nothing about the sender. It is
HMAC-SHA256 under a key derived from the gateway's token secret, so it
survives restarts and changes only when that secret is rotated. Mutes are
stored by person id: muting by handle mutes that person. The Relay tool's
`mute`/`unmute` take the same handles, which its `inbox` and `mutes` show.

Client to gateway, from a connection whose person may share:

```json
{"type":"shared_list","request_id":"r1","kind":"list"}            // -> shared_items (kind optional: note, list)
{"type":"shared_get","request_id":"r2","item_id":"sh_3f…"}        // -> shared_item
{"type":"shared_delete","request_id":"r3","item_id":"sh_3f…"}     // -> shared_result
{"type":"relay_mute","request_id":"r4","sender":"m_bo","muted":true} // -> relay_mutes, then shared_result
```

`shared_list` is answered `shared_items`, `shared_get` `shared_item`, and
both are answered `shared_result` instead when they fail (`not_found`
included). `shared_delete` and `relay_mute` are always answered
`shared_result`. A `relay_mute` that changes nothing (muting someone
already muted) is still `ok: true`. After every mute or unmute, from any of
the person's devices or their agent's Relay tool, all of the person's
`shared.v1` connections get `relay_mutes`; the one that asked gets it
before its `shared_result`.

```json
{"type":"shared_item","request_id":"r2","item":{"id":"sh_3f…","kind":"list","title":"Groceries",
  "author":"m_ana","audience":["all"],"author_name":"Ana","can_change":true,
  "entries":[{"id":"sh_9a…","kind":"list_item","list_id":"sh_3f…","title":"milk","checked":true,
    "author":"owner","author_name":"the owner","can_change":true,"created_at":"…","updated_at":"…"}],
  "created_at":"…","updated_at":"…"}}
{"type":"shared_result","request_id":"r3","ok":false,"code":"not_allowed",
 "message":"only the item's author or the owner can change or delete it"}
```

`code` is `not_found`, `not_allowed` (also: this person may not share now),
`invalid_request` (also: a `relay_mute` name that matches two people) or
`unavailable`.
A delete is the author's, or the owner's for any item the owner can see; it
is audited like the tool's.

Gateway to client, unsolicited:

```json
{"type":"shared_changed","item_id":"sh_3f…","change":"updated"}   // created | updated | deleted
{"type":"relay_notice","from":"m_ana","from_name":"Ana","agent":"Rex",
 "text":"Dinner at 7?","at":"2026-01-01T18:00:00Z"}
{"type":"relay_mutes","mutes":[{"sender":"m_ana","name":"Ana"},
 {"sender":"s_3f9a1c2b7d4e5f60","name":"a household member"}]}
```

`relay_mutes` is the whole list of senders this person has muted (`mutes`
is never null), sent after the hello, after every mute or unmute, and when
the list changes otherwise: a muted member removed with `--purge`, renamed,
or names hidden or shown.

`shared_changed` carries no content: fetch the item again (or drop it on
`deleted`, or when `shared_get` answers `not_found`: the item was taken off
this person's audience). It goes to the people who can see the item, or
could before the change. A list entry's change is announced as `updated`
of its list. `relay_notice.text` is exactly what the sender confirmed; show
it as a notice, not as a chat message, and offer `relay_mute` with `from`
(never the literal `"member"`, which earlier versions sent).

## TLS

`tls.enabled` adds an HTTPS listener beside the plain one and, unless
`tls.keep_plain` is set, confines the plain listener to loopback, so other
machines can only connect encrypted. Local tools (the TUI, health checks)
keep using the plain port on loopback.

| `tls.mode` | Certificate | Client trust |
|---|---|---|
| `self_signed` (default) | Made by the gateway on first start, kept in `<data_dir>/tls` (key 0600), valid ten years | The client pins its SHA-256 fingerprint |
| `files` | `tls.cert_file` and `tls.key_file`; re-read within a minute of the certificate file changing | Whatever authority issued it |
| `acme` | Issued and renewed automatically for `tls.acme.domains` | The ACME authority |

- `tls.hosts` adds names and addresses to the self-signed certificate
  (`localhost` and the host name are always included). A pinning client does
  not check names, so this matters only to other clients. It applies when
  the certificate is created; `conduit tls regenerate --yes` makes a new one,
  which every client then has to trust again.
- The self-signed certificate is never replaced on its own before it
  expires, because clients pin it.
- **ACME needs the certificate authority to reach the HTTPS listener on port
  443 under each domain** (the TLS-ALPN-01 challenge). With Let's Encrypt
  that means a gateway reachable from the internet. For a private gateway
  either set `tls.acme.directory_url` to a private ACME authority on your
  network, or use `files` with certificates renewed by another tool (a
  DNS-challenge client, or `tailscale cert`). DNS challenges are not built
  in.
- The listener speaks HTTP/1.1 only, which the WebSocket upgrade requires.

## Voice

Clients are expected to recognize and speak on-device by default. These
endpoints are the server half of a hybrid setup. All require a token.

| Endpoint | Body | Response |
|---|---|---|
| `GET /api/voice/capabilities` | | `{stt, tts, tts_format, max_audio_bytes, max_text_chars, surface}` |
| `GET /api/status` | owner | Build, host and activity in one document, with health checks already judged: `{status, time, build, tools, uptime_seconds, host, checks:[{name, state, detail}], process, sessions, requests, tokens}`. See "Gateway status" |
| `POST /api/voice/transcribe` | raw audio, `Content-Type: audio/*` | `{"text": "..."}` |
| `POST /api/voice/speak` | `{"text", "voice"?, "format"?, "speed"?}` | audio stream |

Audio is handled in memory and is not written to disk or the transcript.
The owner's tokens may use these, and a household member's when
`gateway_info.features.voice` is true (not a guest's, never an automation
token). Two requests of one member run at a time; a third waits up to 20
seconds and is then answered 429.

`voice.tts` speaks to any OpenAI-compatible `/audio/speech` endpoint; point
`base_url` at a local server to keep synthesis on your own hardware.

```json
"voice": {
  "tts": { "enabled": true, "base_url": "http://127.0.0.1:8880/v1", "model": "tts-1", "voice": "alloy" }
}
```

Timeouts for slow local synthesis: the gateway waits up to
`voice.tts.response_timeout_seconds` (default 300) for the speech server to
start answering, which matters when that server synthesizes the whole
utterance before sending anything, and gives `/api/voice/speak` ten minutes
to finish streaming. `/api/voice/transcribe` gets two minutes to answer
once the audio is uploaded.

## Tailnet

Makes the gateway its own node on a tailnet (embedded Tailscale, `tsnet`) and
serves the same HTTP/WebSocket API there, behind the same token auth and rate
limits.

```json
"tailnet": {
  "enabled": true,
  "hostname": "conduit",
  "auth_key": "${TS_AUTHKEY}",
  "only": true,
  "allowed_tags": ["tag:aegis"]
}
```

- `only: true` binds the regular listener to loopback, so other machines can
  reach the gateway through the tailnet and no other way. Local tooling (TUI,
  CLI, `/health`) keeps working.
- `allowed_logins` / `allowed_tags` are checked per connection (WhoIs) before
  token auth. Both empty means any peer your tailnet ACLs allow. An
  unidentifiable peer is refused. They cover the tailnet listener only, not
  the plain or HTTPS listener on the local network
  ([Local network route](#local-network-route)).
- `tls` (default true) serves HTTPS on 443 with the tailnet certificate for
  the node's MagicDNS name; HTTPS must be enabled for the tailnet.
- `auth_key` is needed only for the first start. Without one the login URL is
  logged. The node key lives in `state_dir` (default `<data_dir>/tailnet`,
  mode 0700).
- Changing anything under `tailnet` is classified as security-sensitive by
  `config.KeyRisk`.

The embedded node is not in the default build (it adds the Tailscale
client to the binary). `tailscale.com` is already pinned in `go.mod`; build
with the tag:

```bash
echo 'TOOLS := tailnet' > local.mk   # once per checkout; not tracked
make install                         # builds with the tag and deploys
```

`TOOLS` is honored by `make build`, `build-prod`, `run` and `install`, and
can be given on the command line instead (`make install TOOLS="datadog k8s
tailnet"`). `make build-full` builds every optional tool plus the tailnet.
A plain `make install` with no `TOOLS` deploys the default binary, which
refuses to start while `tailnet.enabled` is set.

The `full` container image includes it. CI builds, vets, tests and lints
the tagged file with the rest.

A binary built without the tag refuses to start when `tailnet.enabled` is
set, rather than silently running without it.
