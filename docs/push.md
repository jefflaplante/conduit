# Push notifications

Conduit can wake your phone, and each household member's own, through Apple
Push Notification service (APNs) when something needs them and no app of theirs is in front: an
approval waiting for a yes, a question at the end of a reply, a long reply,
a notify call queued for an app that is away, or a household relay. It also
keeps the focus timer on a sleeping iPhone's lock screen right.

The gateway is the APNs provider. It keeps each app install's device token
and signs requests with the owner's APNs key (token-based auth, a `.p8`
file). Nothing goes through a third party.

## What Apple sees

Never the conversation. A notification carries:

- a fixed title and body by localization key (`PUSH_APPROVAL_TITLE`,
  `PUSH_QUESTION_BODY`, …), which the app's strings turn into generic text
  such as "Approval needed";
- the category, the interruption level and a sound;
- an opaque collapse and thread id: an HMAC of the conversation under a key
  derived from the gateway's token secret, so session keys and chat ids
  never leave the gateway;
- `c` = `{v, k, n}`: payload version, kind, and a random notification id.

The focus timer's Live Activity (below) carries more, because the lock
screen is drawn from the push: the phase (focus, short or long break), when
it began and ends or how much is left, "2 of 4" and the phase after it. No
text and no name; a wake carries only the timer's revision number.

On a tap the app sends `push_resolve` with `n` over its own authenticated
connection and the gateway answers with what to open (the thread id). The
mapping lives in memory for 24 hours. Opening the thread of an approval
that is still waiting shows its card even though the turn that asked has
ended (docs/rich-client.md, approvals across devices).

## When a notification is sent

| Kind | When | Held back while an app is in front |
|------|------|-----------------------------------|
| `approval` | A tool asks for approval in a turn started from an app | No: the phone is told after `escalate_after_seconds` (20 s) if the prompt is still open |
| `approval_done` | That approval is answered or expires | Never: it replaces the approval notification |
| `question` | A reply ends waiting on the user | Yes |
| `reply` | A reply arrives after `reply_after_seconds` (30 s), or after the app that asked went away | Yes |
| `notify` | A `queue` device call is kept for an app that is away | Yes |
| `relay` | A household member relays a message to you | Yes |
| `reminder` | A member's reminder is due. A finished scheduled task counts as a `reply` | No: they chose the time |

"In front" comes from the apps: a `push.v1` connection says
`push_presence` `active` or `inactive`, and counts as looking only while
active. A connection that does not speak `push.v1` (the TUI, an older app)
counts as looking while it is connected.

Replies to one conversation are coalesced (one per 10 s). Each device may
receive a burst of 5 non-urgent notifications, then one every 2 minutes;
each person gets at most 60 an hour. After three refusals of the
provider (bad key, wrong team, too many token updates) an environment
pauses for 5 minutes and the `push` status check warns.

Household members have all of this for themselves: a member's phone hears of
their own approvals, questions, replies, reminders and relayed messages, and
of nobody else's. Guests have none. `conduit member disable` forgets the
member's phones; `conduit push devices --principal m_alice` lists them. A
phone belongs to whoever signed in on it last.

Scope: iPhone first (a watch shows the phone's
notifications), generic text, no action buttons on the notification.

## The focus timer

The shared focus timer ([rich-client.md](rich-client.md#focus-timer)) shows
on the iPhone's lock screen as a Live Activity. When another device changes
the timer, the gateway tells each iPhone whose app is not in front, about
half a second later so that two quick changes make one push:

| Audit kind | Push | When |
|------------|------|------|
| `focus_start` | `liveactivity`, `start`, with an alert (Apple requires one) and no sound | The timer was started and the phone has no activity |
| `focus_update` | `liveactivity`, `update` | Anything else changed |
| `focus_end` | `liveactivity`, `end`, removed at once | The timer was put away |
| `focus_done` | `liveactivity`, with an alert and a sound | Time has been up for 20 s, nobody answered, and another device was the one to ring. Not sent when the gateway finds it over 2 minutes late |
| `focus_wake` | `background`, priority 5 | The phone set its own alarm, and another device changed the timer: the app wakes for a moment and takes the alarm back. At most three, then one every 20 minutes |

These have no switch in `kinds`: a phone gets them while its app hands over
ActivityKit tokens, also with notifications off (a wake needs the
registration). Each phone may receive a burst of 60, then one a minute.
Apple delivers background pushes as it sees fit, and none to an app the
user has force-quit: an alarm set on the phone can then still ring.

## Setting it up

1. In the Apple Developer account, enable Push Notifications (and Time
   Sensitive Notifications) on the app id, and create an APNs key
   (Keys → +, Apple Push Notifications service). Note its Key ID and the
   Team ID. Download the `.p8` once and keep it in a password manager.
2. Put the key on the gateway host, readable by the gateway's user only:

   ```bash
   sudo install -d -m 700 -o conduit -g conduit /etc/conduit/apns
   sudo install -m 600 -o conduit -g conduit AuthKey_KEY1234567.p8 /etc/conduit/apns/
   ```

   The gateway refuses a key file that group or others can read.
3. Add the section (see [CONFIG.md](../CONFIG.md#push)) and approve the
   config with `conduit config accept`. The agent cannot change this
   section.

   ```json
   {
     "push": {
       "enabled": true,
       "apns": {
         "team_id": "${APNS_TEAM_ID}",
         "topics": ["com.example.aegis.ios"],
         "sandbox": {"key_id": "${APNS_KEY_ID}", "key_file": "/etc/conduit/apns/AuthKey_KEY1234567.p8"},
         "production": {"key_id": "${APNS_KEY_ID}", "key_file": "/etc/conduit/apns/AuthKey_KEY1234567.p8"}
       }
     }
   }
   ```

   One key works for both environments; a development build registers
   with `sandbox`, TestFlight and App Store builds with `production`.
4. Restart the gateway, then check:

   ```bash
   conduit push status
   conduit push devices
   conduit push test pd_…
   ```

## The protocol (`push.v1`)

Offered in `gateway_info.supports` to the owner and to members while a key is
loaded. The app declares it in `client_hello`.

| Frame | Direction | Fields |
|-------|-----------|--------|
| `push_register` | app → gateway | `request_id`, `device_id` (the app's install id, 8-64 of `[A-Za-z0-9_-]`), `platform` ios\|macos, `topic`, `environment` sandbox\|production, `token` (hex), `device_name`, `app_version`, `os_version`, `kinds` {approval, question, reply, notify, relay, reminder: bool} (an app that does not name `reminder` is sent reminders as `notify`), `authorized` (false = notifications off on the device: the registration is removed) |
| `push_unregister` | app → gateway | `request_id`, `device_id` |
| `push_presence` | app → gateway | `state` active\|inactive |
| `push_test` | app → gateway | `request_id`, `device_id` |
| `push_resolve` | app → gateway | `request_id`, `nid` |
| `push_result` | gateway → app | `request_id`, `ok`, `code`, `message`, `device_id`, `environment` |
| `push_resolved` | gateway → app | `request_id`, `found`, `kind`, `thread_id` |

`push_result` codes: `invalid_request`, `unsupported_topic`,
`unsupported_environment`, `too_many_devices` (8 per principal by default),
`rate_limited` (6 registrations or tests an hour per connection),
`not_allowed`, `unavailable`, `not_found`, `refused` (Apple refused a test).

A registration is keyed by principal, install id and topic; registering a
token another row holds moves it. Apple's 410 or `BadDeviceToken` removes
the row (unless the app re-registered after the push was sent). Revoking
the token a device registered through removes its rows.

ActivityKit tokens come in `focus_activity_token` (`focus.v1`,
[rich-client.md](rich-client.md#focus-timer)), for the configured topics and
environments; the pushes go to `<topic>.push-type.liveactivity` with the
same key. A token goes when Apple calls it dead, when the activity is put
away, with `push_unregister` and `conduit push remove`, and when the
gateway token it came through is revoked.

## Files

- `push_devices` in gateway.db (migration 33): device tokens, never logged.
- `push_activity_tokens` in gateway.db (migration 34): Live Activity tokens,
  never logged; `conduit push status` counts them.
- `<data_dir>/logs/push.jsonl`: one line per send or suppression (kind,
  principal, device row id, apns-id, collapse id, result, status, reason),
  10 MiB × 5. No tokens, no text.

Code: `internal/push` (payload, store, dispatcher, focus), `internal/push/apns`
(key, JWT, HTTP/2 client), `internal/gateway/push.go`,
`cmd/gateway/push.go`.
