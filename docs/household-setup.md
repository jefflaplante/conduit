# Your first family member

The shortest way from a Conduit you use alone to one that a member of your
household uses too, with their own chats, memory, plugins and phone. The
names here are made up: `alice` is the member, `example.com` your server.

The reference is in [rich-client.md](rich-client.md#household-members)
(what members can do), [plugins.md](plugins.md#household-members) (their
plugins) and [../reference/tui-ssh.md](../reference/tui-ssh.md) (SSH).

## What installing changes for you

Nothing, while there is no member. The new version adds two empty tables
to the database, which an older version ignores, and creates no file; the assistant gets the same system prompt
and the same tools as before. Members begin with
`conduit member add` and with the config keys below, never by themselves.

## 1. Back up, then install in this order

1. **Back up.** `conduit backup create -o before-household.tar.gz`. It holds
   your credentials: keep it like a password. Keep the old `conduit` binary
   too (`cp bin/conduit conduit.previous`), and the old plugin programs. An
   entry's private data is in the backup only if the entry has `"backup":
   true` or you add `--include-plugin-data`.
2. **Conduit** on the server: build with the tools you use now, replace the
   binary, restart.
3. **Plugins** members will have (`bujo`, `fuel`): `make install` in each,
   on the server, then `conduit plugins reload`. A member's own copy needs
   the plugin version that knows about members.
4. **Aegis** on your own devices, then on the member's. Do this before a
   member signs in on a device: older versions keep one set of training,
   food and health records per device, not per person.

Newer and older versions of the three work together for you, so nothing
breaks between the steps.

## 2. Look at two things first

- **`SOUL.md` is shown to members.** Take out anything private.
- **The model.** Members' turns are refused on a model without a price. For
  a model server of your own, mark the provider free:

  ```json
  "ai": { "providers": [
    { "name": "local", "type": "openai", "base_url": "http://127.0.0.1:8000/v1",
      "model": "house-model", "free": true, "max_concurrent": 2 }
  ] }
  ```

  `free` prices every model of that provider at 0, for you as well, unless
  `ai.pricing_overrides` names it. `max_concurrent` is how many calls run at
  once; the others wait their turn (see "Sharing one model server").

- **`tools.enabled_tools`** decides for members too. Of the tools they can
  have, a member gets those in this list: `WebSearch`, `WebFetch`, `Canvas`,
  `Widget`, `StatusUpdate`, `Notes`, `Brain`, `MemorySearch`, `Shared`,
  `Relay`, `Home`, `Reminders`, `Image`. `Notes` and `Reminders` exist for members
  only, so adding them changes nothing for you.

[household-features.md](household-features.md) lists everything you have and
whether a member has it.

## 3. Say which plugins members may have

In `plugins.entries`, add to the entries you have:

```json
{ "name": "fuel", "path": "~/.local/bin/fuel", "private_data": true,
  "tiles": ["today"],
  "members": "own", "member_consent": true },
{ "name": "weather", "path": "~/.local/bin/weather",
  "tiles": ["now"], "household_views": ["now"] }
```

| Key | What it does |
| --- | --- |
| `members: "own"` | each member gets a copy with records of their own (journal, food, training, health) |
| `members: "shared"` with `member_tools` | members call the tools you list on **your** copy and see **your** data; only for something like the weather |
| `member_consent: true` | nothing starts for a member until they accept a notice themselves |
| `household_views` | shows a read-only copy of that tile, **with your data**, on every member's home screen; never for a journal, food or health |

Then:

```sh
conduit config lint
conduit config accept
```

and restart if you changed anything outside `plugins`; a change to
`plugins` alone is taken up without a restart.

## 4. Add the member

On the server, as the user the gateway runs as:

```sh
conduit member add alice --name "Alice"
conduit member set alice --home on --plugins fuel
conduit member show alice
```

They now have their own chats, notes and memory, the household's shared
notes and lists, and a home screen. Optional, each off until you give it:

```sh
conduit member grant alice --area "Living room"   # lights and such in one area
conduit member grants alice                       # what that covers, device by device
conduit member set alice --cameras on
conduit member set alice --turns-per-hour 30
conduit member set alice --models "house-model,small-model"   # lets them choose with /model
```

`--models` is also the limit: their conversations run on nothing else, so
your default model, or the one you give them with `--model`, must be in it.

Locks, alarms, scenes and scripts can never be granted.

## 5. Let them in

Any one of these is enough. Each is only for that person.

**Aegis.** Install the app on their device first. Then, on the server:

```sh
conduit member invite alice
```

It prints a QR code and the same as a link. They point the phone's camera at
the code, or open the link on the device, and Aegis asks whether to connect
to that address. After a yes it says "Signed in as Alice". The
link can also be pasted in Config > Gateway > Invite.

- It works once, for 30 minutes (`--valid 2h`, at most 24 hours). Make one
  for each device. `conduit member invite alice --cancel` takes back those
  not used yet; so does disabling or removing the member.
- It holds a one-use code, not the token, so an old link or a photo of the
  code is worthless. Until it is used, whoever opens it first is Alice: show
  it to them, or send it to them alone.
- The address is the first of `tls.hosts`. If their device reaches the server
  by another name or port, say so: `--url https://conduit.example.com`. The
  server's own certificate is named in the link, so there is no fingerprint
  to compare; with `--url` and another port add `--pin` if that port still
  shows the server's own certificate. If the app is to join your tailnet
  itself, `--tailnet`; not needed when Tailscale runs on the device.
- `--token` prints an app token instead, for a program that opens no links
  (`conduit tui`).

**Telegram.** They write to your bot and get a pairing code. Approve it
**with `--principal`**. Without it the chat is yours, with full access:

```sh
conduit pairing telegram list
conduit pairing telegram approve CODE --principal m_alice
```

**SSH.** Needs `ssh.enabled` in the config. Again, without `--principal`
the key is yours:

```sh
conduit ssh-keys add alice.pub --principal m_alice
```

They connect with `ssh -p 2222 alice@example.com`.

## 6. Their own yes

For a plugin with `member_consent` they send this in their chat:

```
/plugins
/plugins accept fuel
/plugins accept fuel CODE
```

The second line shows a notice and a code that works for ten minutes; the
third is the yes. You cannot do it for them. The plugin's tiles appear on
their home screen, and Food, Training or Health in Aegis.

A home screen has pages, up to 16: the assistant adds and names them, and
in Aegis a tile is dragged, or moved with its menu. They can move the tiles
you share too, on their own screen only. A layout worth keeping ("save this
as my week") becomes a saved view, theirs alone.

Check with `conduit member show alice` and `conduit member audit alice`
(who did what, never what was said).

## A shared family calendar

With the [agenda](https://github.com/jefflaplante/agenda) plugin, one Google
calendar is the family's. Each person who wants to connects their own Google
account and decides what of theirs is copied there; until they say so,
nothing is.

You, once:

1. Set up agenda for yourself as its README says, with a Google Workspace
   app whose audience is Internal. Everyone with an account in that
   Workspace can sign in with the same app.
2. In Google Calendar, make a calendar called Family. Share it with each
   person's account, with the right to make changes to events. Its id is
   under "Integrate calendar" in its settings.
3. Put the app's client file where the gateway's user can read it, and tell
   your own copy which calendar it is:

```sh
agenda --dir DIR family set FAMILY_CALENDAR_ID --me Jo
```

4. Add to agenda's entry, then `conduit config lint` and
   `conduit config accept`:

```json
{ "name": "agenda", "path": "~/.local/bin/agenda", "private_data": true,
  "tiles": ["today", "next_days", "family"],
  "household_views": ["family"], "member_tiles": ["today", "next_days"],
  "tick": { "tool": "tick", "every_seconds": 300 },
  "members": "own", "member_consent": true,
  "member_env": {
    "AGENDA_FAMILY": "family123@group.calendar.example.com",
    "AGENDA_GOOGLE_CLIENT": "/home/me/.config/agenda/client.json" } }
```

5. `conduit member set alice --plugins fuel,agenda` (the list replaces the
   one before).

`household_views: ["family"]` puts the family calendar on every member's
home screen, drawn with **your** sign-in, also for someone with no Google
account. List no other view of agenda there. `member_tiles` are the ones each
person has of their own; `family` is not among them, or they would see it
twice.

Each person, in their own chat:

1. `/plugins accept agenda`, as above.
2. `/plugins signin agenda alice@example.com`. They open the link, sign in,
   and at the end the browser shows a page that does not load. They copy
   that page's whole address and send `/plugins signin agenda <address>`.
   The link works for ten minutes, once, and only for them.
3. To share: "Share with family" on an event, or ask the assistant, which
   asks them to approve. A whole calendar can be shared too, with details or
   only as "Alice is busy"; they see what would be copied first.

Copies hold the title, time and place, never notes, guests or call links,
and private events go only as busy. Stopping takes the copies away again.

## Their own mail

`ownermail`, from the same repository as agenda, reads a person's Gmail. A
member gets a copy with their own sign-in: they never see your mail, and you
and your assistant never see theirs. Like agenda it needs a Google Workspace
app whose audience is Internal.

```json
{ "name": "ownermail", "path": "~/.local/bin/mailbox", "private_data": true,
  "tiles": ["mail"],
  "members": "own", "member_consent": true, "member_tiles": ["mail"],
  "member_args": ["--role", "owner", "conduit"],
  "member_env": { "MAILBOX_GOOGLE_CLIENT": "/home/me/.config/agenda/client.json" } }
```

Keep `args` and `env` of your own entry as they are. Then
`conduit member set alice --plugins fuel,agenda,ownermail`, and in their chat
`/plugins accept ownermail` and `/plugins signin ownermail
alice@example.com`, the same steps as for the calendar. Sending or deleting
always asks them first. What the assistant reads goes to the model they use
and stays in their chat, like anything else they talk about.

## Their own music

With [spot](https://github.com/jefflaplante/spot) each person signs in to
their own Spotify account; the Sonos speakers are everybody's. The entry and
the sign-in are in spot's README under "For the rest of the household".

- Somebody else's room is not taken over by surprise: whoever wants to play
  there, you too, is asked first.
- The Sonos app itself has no notion of people. It shows everybody
  everything that plays.
- A Spotify app in development mode takes five people. Each must be added to
  it on Spotify's site first.

## The message board

A Vestaboard is one board for the whole house, so members use **your** copy
of vesta:

```json
{ "name": "vesta", "path": "~/.local/bin/vesta", "private_data": true,
  "tiles": ["board"], "household_views": ["board"],
  "members": "shared", "member_tools": ["show", "preview"],
  "env": { "VESTA_OWNER_NAME": "Jo" } }
```

Keep what your entry has in `env`. That lets them read it. Add `send` to
`member_tools` and they can post, in their own name, three times an hour
(vesta's setting `members.per_hour`), never in quiet hours and never over a
message you hold. List nothing else: `history` and `schedule_list` would show
them all of yours.

## Their home screen

With `--home on`, each member arranges their own home screen as you do yours,
by asking the assistant: pages, a page in columns or with one large tile,
limits on a tile's size, and standing rules such as "keep the shared tiles on
the second page". It changes what that person sees and nothing else, also for
the tiles you share.

They can ask for a tile that keeps itself current ("a tile with the weather,
every two hours"). Each refresh is a full turn on your model server, so:

- one tile refreshes once an hour at most, and 6 tiles per person at most;
- refreshes run one at a time for the household, after everyone who is
  waiting for an answer, and stop when that person writes;
- they count towards the person's limits, and `--reminders off` ends them.

Guests have tiles and pages, but none of the above.

## Reminders and scheduled tasks

With `Reminders` in `tools.enabled_tools`, a member can say "remind me at six
to take the bread out" or "every Monday at eight, look up the week's
weather". The first is just a message at that time; the second is work the
assistant does then, on their model and behind everybody's chats.

- It comes in the conversation where they asked, in Aegis, the terminal or
  Telegram. If that reaches no app or phone of theirs, it goes to their Telegram chat as well, if they have one.
- Their iPhone is notified, if push is set up ([push.md](push.md)). The
  notification says that a reminder is due, not what it says.
- `/reminders` lists theirs, `/reminders delete 3` removes one. Nobody else
  sees them; `conduit member audit alice` shows that one was set or sent,
  not what it says.
- At most 20 at once: `conduit member set alice --reminders 50`, or `off`.
  Reminders repeat every 15 minutes at most, tasks every hour. Guests have
  none.
- A scheduled task runs with nobody there, so it cannot switch a device, send
  a message to someone, change shared lists or set more reminders. One that
  fails is tried three times, and then they are told.
- After the server was off, what was missed comes late and says so. A
  repeating one missed by more than a day waits for its next time.

## Pictures

A member sends photos in Aegis or Telegram as you do. If their model cannot
see, the vision model (`ai.vision`) describes the picture to it; that model
sees their pictures, so choose one you would all trust with them.

- A picture sent from Aegis belongs to its sender: nobody else's app or
  assistant can open it, and it is not copied to your workspace. The files
  are in `<data_dir>/media` on your server, where you could look.
- With `Image` in `tools.enabled_tools` their assistant can look again at a
  picture they sent earlier from Aegis. It opens those and nothing else.
- At most 200 pictures a day. Guests cannot send any from Aegis.
- `conduit member remove NAME --purge` deletes the ones only they sent.

## Voice

Aegis listens and speaks on the phone by itself. If you set up speech models
on the server (`stt`, `voice.tts`), a member can choose those in Config >
Voice, like you. What they say goes to those models and is not stored; only
the text of the chat is. Guests use the phone's own voice.

## What the assistant remembers for them

With memory on (`conduit member show alice`), a member has what you have,
kept in their own directory and used for nobody else:

- **Long chats.** Older messages are summarised where your chats would be
  compacted (`ai.compaction`). Nothing is deleted; they can still search it.
- **Facts and notes** they ask to keep, tidied at night with your own
  memory's clean-up (`brain.rem_enabled`).
- **Notes the assistant makes by itself** after a conversation: where it
  stopped, what is open, what worked. Only while you have
  `brain.session_state` or `reflection` on for yourself. They see and
  change it with `/reflection`, `/reflection off`, `/reflection delete`.
- **Search by meaning** over their notes, facts and messages, when vector
  search is on and its embeddings are made at home: by Ollama, or by a
  server that speaks OpenAI's API and that you marked `free` (see
  [vecgo-setup.md](vecgo-setup.md#a-server-of-your-own-that-speaks-openais-api)).
  Members' text is sent only to this machine or a private network address.
  With OpenAI itself they have the word search only.

The summaries and notes are made by the model the member uses and count
towards their limits. They are made one at a time, behind everybody's
chats. A model too small to answer in the asked form changes nothing: the
log says so and it is tried again later.

## Skills you share

In `conduit top`, view `0`, choose a skill and press `m`. Every member but
guests can use its instructions from their next message on, with their own
tools; its scripts stay yours. Read the text first: it may name things that
are private. top.md, "Skills", says how changes reach them.

## Sharing one model server

With `max_concurrent` set, Conduit decides who goes next. It is off for a
provider without a limit, and `conduit config lint` points out a model
server on your own network that has none.

- **People before jobs.** Chat, voice and taps go first. Scheduled jobs,
  the heartbeat, wakes and summaries run only when nobody waits, and never
  take the last free slot. A job that has waited ten minutes gets one turn,
  so none waits forever.
- **People take turns.** Whoever has the fewest calls running goes next, you
  included. Ten sub-agents of one person do not keep the others out.
- **Waiting is not failing.** Time in the queue does not count against a
  reply's time limit, up to ten minutes. `/stop` gives the place up.

Everybody, you included, is told when they wait: "Waiting for the model: 2
ahead of you". Never who is ahead or what they do. Aegis shows it above the
message box and under the avatar, the watch in its status line, the
terminal in its activity line, and Telegram in the "..." message once a
wait has taken a few seconds. After half a minute it also offers to stop.
Older versions of Aegis keep showing "Thinking".

| Setting (per provider) | What it does |
|---|---|
| `max_concurrent` | Calls at once. Changes apply without a restart. |
| `max_per_person` | Optional. At most this many calls of one person at once, even when slots are free. |

### How many at once

Measure it on your own server, at a time when nobody uses it. The script
keeps the server fully busy for some minutes:

```sh
go run -tags manual ./test/scripts/modelbench -url http://127.0.0.1:8000/v1 -model house-model
```

It prints how fast answers come with 1 to 8 chats at once and suggests a
`max_concurrent`. A key goes in `MODELBENCH_KEY`. Without measuring, start
with 2 and raise it while answers stay quick.

`GET /api/status` has a line `model_queue`: how many calls run and wait,
and a warning when somebody waited half a minute or more in the last hour.
Then raise the limit, use a smaller model or move jobs to the night. How
long a job itself waited is in the Cron tool's job list.

## Undo

| To take back | Do | Their data |
| --- | --- | --- |
| a plugin | `conduit member set alice --plugins none`, or they send `/plugins withdraw fuel` | kept; they can send `/plugins delete fuel` |
| the notes the assistant makes by itself | they send `/reflection off` | kept; `/reflection delete` removes them |
| their memory | `conduit member set alice --memory off` | kept |
| the home screen, cameras | `conduit member set alice --home off --cameras off` | kept |
| devices | `conduit member ungrant alice --all` | |
| a shared tile | remove it from `household_views`, `conduit config accept` | yours, untouched |
| one SSH key | `conduit ssh-keys list`, `conduit ssh-keys remove FINGERPRINT` | kept |
| one Telegram chat | `conduit pairing telegram revoke USER_ID` | kept |
| the person, for now | `conduit member disable alice` | kept; `enable` brings them back, but their token, chat and SSH key must be issued again |
| the person | `conduit member remove alice` | kept, hidden |
| the person and their data | `conduit member remove alice --purge` | **deleted for good**, except in backups made before |

After the last member is gone, your own chats are as they were before the
first.

## Back to the previous Conduit

There is no database change to undo:

1. Stop the gateway, put the previous binary back, start it.
2. Leave the config as it is. The previous version ignores the new keys
   (`conduit config lint` there lists them as unknown).

You carry on as before. Members keep their chats, but

- they have no plugins, tiles or phone sync of their own, and SSH keys of
  members are not read. Their records stay where they are;
- on a model without a price their turns are refused, since that version
  does not know `free`. `ai.pricing_overrides` with a price of 0 works in
  both;
- do not run `conduit member set` and the like with the previous binary: it
  rewrites the member list without the settings it does not know, such as
  `--plugins`.

To keep members out entirely while you are back, run `conduit member
disable` for each before you change the binary. Going forward again, all of
it is there, their answer to the notice included.

An older Aegis finds your training, food and health records where it left
them. On a device a member used, clear their token before you go back to it.
