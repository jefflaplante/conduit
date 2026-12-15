# The bujo plugin: a bullet journal for the agent and the home screen

[bujo](https://github.com/jefflaplante/bujo) is a bullet-journal CLI: a
daily log of tasks, events and notes, a future log, monthly pages and
collections, stored as JSON files in a git repository. It speaks the Conduit
plugin protocol ([plugins.md](plugins.md)) through `bujo conduit`, so the
agent can read and change your journal, and a rich client shows the
journal as a home page of its own: eight tiles you tap, swipe and type
into, each gesture one bujo call with no model turn. This page covers
bujo v0.2.0 with Conduit v0.33.0 or later.

## Install

1. Build bujo (Go 1.25 or later) into a directory only you can write:

   ```sh
   mkdir -p ~/.local/bin
   GOBIN=~/.local/bin go install github.com/jefflaplante/bujo@latest
   chmod 755 ~/.local/bin/bujo
   ```

2. Create the journal, unless you already keep one:

   ```sh
   bujo init --dir ~/journal
   ```

   Without a journal, `bujo conduit manifest` fails with "no bujo journal
   in …". Conduit then reports the plugin as not loaded, and nothing is
   created. A mistyped `BUJO_DIR` never starts a second, empty journal.

3. Add the entry to the gateway's config:

   ```json
   "plugins": {
     "entries": [
       {
         "name": "bujo",
         "path": "~/.local/bin/bujo",
         "env": { "BUJO_DIR": "/home/you/journal" },
         "page": "Journal",
         "tiles": ["ritual", "today", "month", "future", "migration", "trackers", "collections", "stale"]
       }
     ]
   }
   ```

   `env.BUJO_DIR` names the journal; without it bujo uses its own default
   (`~/.bujo`). `tiles` lists the views to show as home tiles, in order;
   without it there are none. `page` puts them on a home page of that
   name; without it they go on the first page. See Home tiles.

4. Check it, approve the config and restart:

   ```sh
   conduit plugins list                  # bujo  loaded  …  30  ritual,today,…,stale
   conduit plugins describe bujo         # tools, views and the agent's guide
   conduit plugins call bujo list '{"date":"today"}'
   conduit config accept
   conduit restart
   ```

## What the agent gets

30 tools, named `bujo_<tool>`, and a short guide in its prompt. The guide
says to use these tools for anything about your tasks and plans, never to
read the journal's files directly, and to take ids from `list` or `search`
instead of guessing them. bujo's
[docs/conduit.md](https://github.com/jefflaplante/bujo/blob/main/docs/conduit.md)
lists every tool and its arguments.

Entries have 8-character ids; a unique prefix works. Dates take
`YYYY-MM-DD`, `today`, `tomorrow` or `yesterday`, resolved in the journal's
own `timezone` setting, not the gateway's. Results reach the model inside
the untrusted-content envelope, like any plugin's. A journal entry that
reads like an instruction is treated as text.

Every write is a git commit in the journal (`bujo: add task: …`), so
`git log` in the journal shows what the agent changed, and `git revert`
undoes it.

## Home tiles

With the entry above, the owner's home screen gets a page named Journal
with eight tiles, `plugin.bujo.<view>`, in the order of a day:

| View | Shows |
|---|---|
| `ritual` | In the morning what today is for and "Day is set"; in the evening a mark for every open task, a line about the day and "Close the day" |
| `today` | Today's log, with a line to type a new task, event or note |
| `month` | The month's theme and focus, the events to come, the month's tasks |
| `future` | The months ahead and someday |
| `migration` | Last month's tasks that still have no mark |
| `trackers` | A row of squares per tracker for the last 15 days, and a "New tracker" line |
| `collections` | The index of collections as folders (name, description, kind, count) with a "New collection" line (`records:` or `tracker:` before the name for those kinds), and nothing else: no entry or record is drawn on the tile. A tap on a folder opens the collection as a sheet (the `collection` view, [plugins.md](plugins.md), Sheets): its entries or records with a line to add one, a held or right-clicked row's menu to edit or remove it, and rename, edit description and delete for the collection. Needs a client with `surface.sheet.v1` |
| `stale` | Open tasks that keep being put off |

Rows are drawn as journal bullets. Tap a task's bullet to complete it (or
reopen it), hold a row for its signifiers, drag the bullet along the row
through done, tomorrow, later and strike, or swipe. Each gesture is one
bujo call with no model turn, and can be undone for 5 seconds before it
runs. bujo's docs/conduit.md lists which call each gesture makes.

The gateway draws a tile:

- when it starts;
- right after any `bujo_*` call that reports the view changed, from the
  agent, a tap or `conduit plugins call`, and the tile a tap came from
  in any case;
- every 5 minutes.

Changes made with the `bujo` CLI directly show at the next 5-minute
redraw. A client that does not declare `surface.list.v2` is sent the
tiles' lists without the journal gestures.

## Upgrading from Conduit v0.32 and bujo v0.1

1. Install bujo v0.2.0 (step 1 of Install) and run `bujo upgrade` once on
   the journal: bujo v0.2.0 refuses to use the old layout until then, and
   bujo v0.1.0 cannot read the new one. `bujo upgrade` also takes off the
   text of each entry a bullet or time typed into it in the old layout
   (`o Standup @09:30` becomes the event `Standup`). Running it again is
   harmless.
2. A v0.32 entry has `"tiles": ["today", "stale"]` and no `page`, so
   those two tiles stay on the first page. Edit the entry in the config
   file to the one in Install (`page` and all eight `tiles`): the
   gateway's `update_config` tool refuses `plugins` keys.
3. `conduit config accept`, then `conduit restart`. The Journal page is
   made at the start, and the today and stale tiles already on the first
   page move to it; the other six are drawn there. A tile you had moved
   by hand stays where it is, as do the tiles when a page named Journal
   already exists: move those yourself.

## Policy

bujo's write tools are the policy classes `plugin.bujo.<tool>` in
`tool_policy`, allowed by default:

```json
"tool_policy": {
  "classes": {
    "plugin.bujo.cancel": "deny"
  }
}
```

- **Swipes are enforced.** Anything but `allow` refuses the swipe with
  `not_allowed`: `ask` too, since nobody is there to answer a tap. The
  check is made when the swipe arrives and again just before the call.
  `"plugin.bujo": "deny"` covers every bujo write.
- **The agent's calls are recorded, not blocked.** The tool policy is in
  shadow mode for every tool. Each decision goes to the policy log
  (`conduit policy report`), and the call still runs. To keep a tool away
  from the agent, leave it out with the entry's `tools` list.
  Leaving out a write tool also breaks the tiles whose gestures call
  it: each such tile then shows an error note instead.

## Running beside your own use

Every bujo command, from Conduit or from your terminal, locks the journal
directory while it runs. Concurrent commands wait up to 10 seconds for the
lock, then fail with "journal … is busy". Each file is written through its
own temporary file and renamed into place. Conduit also runs one bujo write
at a time. So the agent, swipes and your own `bujo` commands can all be
used at once.

## Troubleshooting

| Symptom | Cause |
|---|---|
| `bujo  error  … no bujo journal in …` | `BUJO_DIR` points where there is no journal: fix the path, or run `bujo init --dir …` |
| `… is writable by group or others` | `chmod 755` the binary (and keep its directory yours) |
| A tile shows only "bujo: …" | The view could not be drawn; the reason follows. The `plugins` check in `/api/status` warns until the next good drawing |
| A swipe is refused with `not_allowed` | The tool policy does not allow that tool from a tap |
| Two tiles on the first page, no Journal page | The entry is a v0.32 one: see Upgrading |
| Every tool answers "run `bujo upgrade`" | The journal is in the old layout: run `bujo upgrade` once |
| `journal … is busy` | Another bujo command held the lock for more than 10 s |

To try changes to bujo or Conduit without touching your real journal or
gateway, use a sandbox install ([sandbox.md](sandbox.md), example "testing
a plugin").
