# Your first family member

The shortest way from a Conduit you use alone to one that a member of your
household uses too, with their own chats, memory, plugins and phone. The
names here are made up: `alice` is the member, `example.com` your server.

The reference is in [rich-client.md](rich-client.md#household-members)
(what members can do), [plugins.md](plugins.md#household-members) (their
plugins) and [../reference/tui-ssh.md](../reference/tui-ssh.md) (SSH).

## What installing changes for you

Nothing, while there is no member. The new version adds no database
migration and creates no file; the assistant gets the same system prompt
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
  once; the others wait. Start low and raise it while answers stay quick.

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
```

Locks, alarms, scenes and scripts can never be granted.

## 5. Let them in

Any one of these is enough. Each is only for that person.

**Aegis.** `conduit member invite alice` prints a token once. In Aegis on
their device, enter the server's address and the token. The app says
"Signed in as Alice". Give it to them in person or in a password manager;
whoever holds it is Alice.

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

Check with `conduit member show alice` and `conduit member audit alice`
(who did what, never what was said).

## Undo

| To take back | Do | Their data |
| --- | --- | --- |
| a plugin | `conduit member set alice --plugins none`, or they send `/plugins withdraw fuel` | kept; they can send `/plugins delete fuel` |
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
