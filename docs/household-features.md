# What members have, and what stays yours

Every feature you have as the owner, and where a household member stands.
[household-setup.md](household-setup.md) says how to switch things on.

- **Yes**: a member has it, on their own data. A switch is named where you
  have to turn one on.
- **Yours**: stays with you, for the reason given.

Guests have less: chat, the web and what you share with them, never memory,
plugins, cameras or reminders.

## In a conversation

| Feature | Member | How, or why not |
|---|---|---|
| Chat in Aegis, Telegram and the terminal | Yes | Their own conversations; nobody else opens them, and they open nobody else's |
| Threads: names, archive, search, summaries of old ones | Yes | Their own list, the same on all their devices |
| Writing while a reply runs, stopping it, following it on another device | Yes | |
| Waiting notice when the model server is busy | Yes | One queue for everyone, fair by person |
| Photos in Telegram | Yes | Described by the vision model if theirs cannot see pictures |
| Photos in Aegis | Yes | Seen only by them and the model; not copied to your workspace. Not for guests |
| Making a picture look closer (`Image`) | Yes | Their own pictures only, never a file path |
| Voice: speaking and listening in Aegis | Yes | On the phone, or with your speech models. Not your models for guests |
| `/new`, `/stop`, `/context`, `/goodbye` | Yes | |
| `/model` | Yes | For one conversation, among the models you list with `--models`; without a list they have your choice. Not for guests |
| `/provider`, `/cost`, `/status` | Yours | They show or change the whole gateway |
| Topics (`/topic`, `/home`) | Yes | Their own, the same in all their chats; nobody else sees even the names. By command only: the assistant cannot switch topics for them. Not for guests |
| Approving what the assistant asks | Yes | Their own prompts only |
| Personality (`SOUL.md`) | Yours | Members get the same personality; they cannot change it |

## Memory

| Feature | Member | How, or why not |
|---|---|---|
| Notes, profile, remembered facts | Yes | `--memory on`; files only they reach |
| Search over their own notes and conversations, by meaning too | Yes | |
| Long conversations summed up, the nightly tidy-up, notes after a conversation | Yes | `/reflection off` stops the last |
| Your workspace, your memory, your conversations | Yours | Other people's data |

## Reminders and messages

| Feature | Member | How, or why not |
|---|---|---|
| Reminders and recurring tasks | Yes | The `Reminders` tool and `/reminders`: their own list, 20 at once (`--reminders`); what comes out goes to their own chats |
| Shell jobs in the system crontab | Yours | They run as the server's user |
| Heartbeat (`HEARTBEAT.md`), MQTT event rules | Yours | They watch the house and the server for you |
| Push notifications | Yes | To their own iPhones, about their own chats. No setup beyond [push.md](push.md) |
| Focus timer | Yes | Their own, on their own devices |
| Messages to the household (`Relay`), shared notes and lists | Yes | `--sharing on` |
| Sending as the assistant to any chat (`Message`) | Yours | It writes to other people in your assistant's name |
| The assistant's own mailbox and Google account | Yours | One mailbox, and it is yours |

## Home screen and house

| Feature | Member | How, or why not |
|---|---|---|
| A home screen with their own tiles | Yes | `--home on` |
| Tiles you share | Yes | Read-only copies |
| Home pages, moving tiles, saved views | Yes | Each person's own; with `--home on`. They can move a tile you share, for themselves only |
| Page layouts (columns, one large tile), tile sizes, home rules | Yes | Each person's own, by asking the assistant; with `--home on`. They hold for the tiles you share too, on that person's screen only. Not for guests |
| Tiles that refresh on a timer | Yes | Up to 6 of their own tiles, each once an hour at most. Runs in the background behind everyone's messages. `--reminders off` ends these too. Not for guests |
| Devices | Yes | The ones you grant, with `conduit member grant` |
| Locks, alarms, scenes, scripts | Yours | Never granted, on purpose |
| Cameras, and looking back | Yes | `--cameras on`, `--recordings on` |
| Raw MQTT | Yours | It reaches every device, past the grants |
| Tools that run on a phone (`Device`) | Yours | The assistant would act on a device through whoever declared it; no use for it yet |

## Plugins

| Feature | Member | How, or why not |
|---|---|---|
| Their own copy of a plugin: tools, tiles, sheets, timers | Yes | `"members": "own"` and `--plugins` |
| Phone data for it: training, food, health | Yes | |
| Photos into a plugin | Yes | The assistant reads the picture and passes on what it says, as for you; Aegis reads a food label on the phone. No plugin takes a picture file |
| Signing in to an outside service | Yes | `/plugins signin` |
| Mail (`ownermail`) and calendars (`agenda`) | Yes | Their own Google account; you and they never see each other's |
| Music (`spot`) | Yes | Their own Spotify account on the shared speakers; asked before taking over somebody's room |
| The message board (`vesta`) | Yes | They read yours; they post in their own name only if you list `send` |
| One plugin reading another | Yes | Among their own |
| Adding, changing or reloading plugins | Yours | A plugin is a program on your server |

## Tools for running things

| Feature | Member | Why |
|---|---|---|
| `Bash`, `Read`, `Write`, `Edit`, `Find`, `Glob`, `Code` | Yours | They reach your files as the server's user |
| `Ssh`, `Kubernetes`, `Datadog`, `PagerDuty`, `Sre`, `UniFi` | Yours | Your systems and your credentials |
| Skills | The instructions of those you share | `m` in the Skills view of `conduit top` (top.md, "Skills"). Scripts and actions stay yours: they run your programs |
| `Chain` | Yours | It runs your tools |
| Sub-agents (`SessionsSpawn` and the like) | Yours | Several turns at once; a member has one at a time so that nobody holds the model server |
| `Gateway`, `/config`, `conduit` commands, the tool policy | Yours | The gateway's settings |
| `Context`, `DebugLog`, status and housekeeping pages | Yours | They show the server and everyone's use of it |
| Adding people, their limits and switches | Yours | |
