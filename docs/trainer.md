# A trainer's clients

The owner may train other people and write their programs in Aegis. Their
clients can be kept on the server, so that every device of the owner's shows
the same ones, and a client can be talked over with the assistant. This page
says where that is, and how it is kept apart from the owner's own life.

It needs the [reps](https://github.com/jefflaplante/reps) plugin in a version
with the `trainer_` tools, and `"private_data": true` in its entry: only a
private directory is closed to the agent's file tools. Nothing else is
configured. Without clients nothing is made on disk, and the agent's prompt
and tools are what they were.

## Where things are

| What | Where |
|---|---|
| Who the clients are, programs, progress files, the trainer's keys | `<data dir>/plugin-data/reps/trainer/trainer.db` |
| One client's training | `<data dir>/plugin-data/reps/trainer/clients/<id>/` |
| The conversations about a client | `<data dir>/trainer/<id>/`, one JSON file each, mode 0600 |

Backups hold the conversations, and hold the rest when the reps entry has
`"backup": true`. Deleting a client removes their store and conversations at
once; older backups keep them until they rotate out.

## What is kept apart

A conversation about a client is not a session of the agent's
(`internal/trainer`). So:

- It is not in the sessions database, and session search, the Brain,
  reflection, the nightly consolidation and compaction never read it.
- The model gets this conversation's own instructions and nothing of the
  owner's prompt, memory files, skills or home.
- The tools are a closed list: the reads reps names for one client, and one
  that suggests a change. The client is the conversation's, whatever the
  arguments say. No tool reaches the owner's training, another client, a
  file or the network.
- The agent, for its part, has no tool for clients: reps' `trainer_` tools
  take calls from a device only, and both folders are closed to the agent's
  file tools and, best effort, to Bash.
- The client's name is taken out of everything that goes to the model. It
  reads "the client".
- A suggested change changes nothing. The app shows it, and the app makes it
  when the trainer accepts.

Only the owner's tokens are let in; a household member's is refused.

## The model

Conversations use the default provider and model. Claude Code is never used,
because it is an agent with tools of its own: when it is the default, the
first other provider in the config that can be routed to is used, and with
none there are no conversations. Calls are metered and priced like every
other.

## Endpoints

All under `/api/trainer`, with an owner token. Errors are
`{"error", "code"}` with the codes of [ingest](plugins.md#ingest), and 409
`busy` while an answer is being written.

| Request | What it does |
|---|---|
| `GET /api/trainer` | `{available, why, backed_up, talks, provider, model}` |
| `POST /api/trainer/sync` | reps' `trainer_sync`, with the limits and policy record (`plugin.reps.trainer_sync`) of a device tool |
| `POST /api/trainer/wipe` | reps' `trainer_wipe`, and every conversation |
| `GET …/clients/<id>/talks` | `{talks: [{id, title, updated, cost_usd}]}` |
| `POST …/clients/<id>/talks` | begins one with `{text, about, now}` and answers it |
| `GET …/talks/<talk>?since=<rev>&wait=<s>` | `{id, rev, state, items}`: what changed after `since`, waiting up to 25 s for it |
| `POST …/talks/<talk>` | sends a message; an empty `text` goes on with an answer that broke off |
| `POST …/talks/<talk>/stop` | stops the answer |
| `POST …/talks/<talk>/cards/<item>` | `{state: accepted\|declined\|failed, lines}`: what the trainer did |
| `DELETE …/talks/<talk>` | removes it |

`about` is where the client's program stands and `now` the date and time
where the trainer is, both written by the app. `state` is `idle`, `thinking`
or `stuck` (an answer that broke off). An item is `{id, kind, text, failed,
state, lines, program, rev}` with kind `you`, `coach`, `tool`, `card` or
`note`.
