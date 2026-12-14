# The bujo plugin: a bullet journal for the agent and the home screen

[bujo](https://github.com/jefflaplante/bujo) is a bullet-journal CLI: a
daily log of tasks, events and notes, a future log, monthly pages and
collections, stored as JSON files in a git repository. It speaks the Conduit
plugin protocol ([plugins.md](plugins.md)) through `bujo conduit`, so the
agent can read and change your journal, and a rich client can show today's
log as a home tile you swipe.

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
         "tiles": ["today", "stale"]
       }
     ]
   }
   ```

   `env.BUJO_DIR` names the journal; without it bujo uses its own default
   (`~/.bujo`). `tiles` is optional (see Home tiles).

4. Check it, approve the config and restart:

   ```sh
   conduit plugins list                  # bujo  loaded  …  14  today,stale
   conduit plugins describe bujo         # tools, views and the agent's guide
   conduit plugins call bujo list '{"date":"today"}'
   conduit config accept
   conduit restart
   ```

## What the agent gets

Fourteen tools, named `bujo_<tool>`, and a short guide in its prompt.
The guide says to use these tools for anything about your tasks and plans,
never to read the journal's files directly, and to take ids from `list` or
`search` instead of guessing them.

| Tool | Effect | What it does |
|---|---|---|
| `bujo_list` | read | Entries for a day or a date range, optionally filtered |
| `bujo_search` | read | Text search over the daily log, the future log or both |
| `bujo_stale` | read | Open tasks that keep being put off |
| `bujo_future_list` | read | The future log |
| `bujo_monthly_show` | read | A month's theme, goals, focus and reflection |
| `bujo_collection_show` | read | The list of collections, or one collection's entries |
| `bujo_add` | write | Add a task, event or note to a day |
| `bujo_complete` | write | Mark an open task done |
| `bujo_cancel` | write | Cancel an open task |
| `bujo_migrate` | write | Move an open task to another day (default tomorrow) or to the future log |
| `bujo_future_add` | write | Add an item to the future log |
| `bujo_future_complete` | write | Mark a future-log item done |
| `bujo_monthly_set` | write | Set a month's theme, goals, focus or reflection |
| `bujo_collection_add` | write | Add an entry to a collection |

Entries have 8-character ids; a unique prefix works. Dates take
`YYYY-MM-DD`, `today`, `tomorrow` or `yesterday`, resolved in the journal's
own `timezone` setting, not the gateway's. Results reach the model inside
the untrusted-content envelope, like any plugin's. A journal entry that
reads like an instruction is treated as text.

Every write is a git commit in the journal (`bujo: add task: …`), so
`git log` in the journal shows what the agent changed, and `git revert`
undoes it.

## Home tiles

With `"tiles": ["today", "stale"]`, the owner's home screen gets two tiles:

- **`plugin.bujo.today`**: today's log. Open tasks come first, then events
  and notes. The title counts the open and done tasks.
- **`plugin.bujo.stale`**: open tasks that keep being put off (open for many
  days or migrated many times), oldest first, each with how long it has been
  open and how often it was moved.

The gateway draws them:

- when it starts;
- right after any `bujo_*` call that changed them, whether from the agent,
  a swipe or `conduit plugins call`;
- every 5 minutes.

Changes made with the `bujo` CLI directly show at the next 5-minute
redraw.

Task rows offer three swipes. Each runs one bujo call with no model turn:

| Swipe | Side | Calls |
|---|---|---|
| Done | leading | `complete` with the row's id |
| Tomorrow | trailing | `migrate` with the row's id (to tomorrow) |
| Cancel | trailing | `cancel` with the row's id |

Event and note rows have no swipes. A swipe can be undone for 5 seconds.
Then the call runs once and the row disappears from the redrawn tile. If
bujo refuses (for example, the task was already completed elsewhere), the
row shows bujo's reason.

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
  Leaving out `complete`, `migrate` or `cancel` also breaks the tiles,
  whose swipes call them: each tile then shows an error note instead.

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
| `journal … is busy` | Another bujo command held the lock for more than 10 s |

To try changes to bujo or Conduit without touching your real journal or
gateway, use a sandbox install ([sandbox.md](sandbox.md), example "testing
a plugin").
