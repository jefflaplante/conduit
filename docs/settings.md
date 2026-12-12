# Runtime settings

Some config keys do not need a restart. Conduit keeps those in the gateway
database (`gateway.db`) as *runtime settings* and lays them over
`config.json` when it starts and whenever one changes.

- `config.json` stays the base and is what starts the gateway.
- For a runtime key, **the database wins**. A different value for the same
  key left in `config.json` has no effect; `conduit settings list` marks it
  ("overrides config.json") and the server logs a note at start.
- A change is applied to the running gateway within a few seconds. The
  config file is not rewritten, so this also works where the config is
  mounted read-only (a ConfigMap, a read-only bind mount).

Storage alone does not make a key restart-free: the gateway has to be able
to swap the value into the running process. The registry below is exactly
the set of keys it can.

## Which keys

`conduit settings keys` prints the list.

| Key | Who may change it | Applied live |
| --- | --- | --- |
| `ai.providers.<name>.<field>` (not `name`, `type`, `claude_code`) | owner, or the agent with approval | yes, except on a `claude-code` provider (only `routable` is live there) |
| `ai.pricing_overrides`, `ai.smart_routing.pricing_overrides` | owner, or the agent with approval | yes |
| `ai.call_log.*` | owner, or the agent with approval | yes |
| `ai.subagent_default_model` | owner, or the agent with approval | yes |
| `tool_policy.classes.<class>`, `tool_policy.default`, `tool_policy.recipients.<class>` | owner only | yes, when the policy is not `off` |

Everything else stays in `config.json`: listeners, paths, channels, which
tools exist, and the safety keys (`tool_policy.mode` and `owner_targets`,
`home.enabled`, `home.control`, `home.home_assistant`, `threads.deletion`,
backup targets, `maintenance.retention`). Those change with
`conduit config edit` on the host and a restart.

A runtime key that is stored but cannot be swapped in right now (a
`claude-code` provider's model, the policy table while the policy is off)
is still kept in the database and applies at the next start.

## Changing them

| Where | What it can change |
| --- | --- |
| `conduit settings set <key> <value>` on the host | every runtime key |
| `/config` in the SSH TUI | every runtime key; other keys go to the file |
| An owner client (capability `tool_policy.v1`) | `tool_policy.classes.<class>` |
| The agent's `update_config`, after the owner approves | the agent tier only |

```
conduit settings keys
conduit settings list [--json]
conduit settings get ai.providers.alpha.model
conduit settings set ai.providers.alpha.timeout_seconds 120
conduit settings set 'tool_policy.classes."message.group"' deny
conduit settings set ai.subagent_default_model --remove
conduit settings unset ai.providers.alpha.timeout_seconds
conduit settings history
```

- A value is JSON; anything that does not parse as JSON is a string.
- A key segment that contains dots (an action class, a model name) is
  written in double quotes.
- `set --remove` stores that the key is absent, whatever the file says.
  `unset` drops the stored row, so the file's value applies again.
- Secrets are accepted only as `${VAR}` references, as in the file.
- Every change is validated first: the config file with all stored settings
  and the new one must load exactly as at startup, or nothing is stored.
- `set` and `unset` refuse to run from the agent's shell, and the Bash tool
  refuses commands that spell them.

`update_config` never writes the owner tier, with or without approval: the
agent must not be able to widen what it may do without asking.

## How rows are trusted

Each row is sealed with an HMAC under a key derived from the gateway's token
secret. A row whose seal does not match (written to the database some other
way) is ignored and reported, never applied. A row is also skipped, with
the reason in `conduit settings list` and the server log, when its key is no
longer a runtime key, when it names something the file no longer has (a
removed provider), or when the config would not validate with it. The
config file alone always starts the gateway.

Rotating the token secret invalidates the seals: stored settings are then
ignored until set again.

Changes are recorded in `settings_history` (key, old and new value, when,
by whom, from where; newest 1,000).

## Tables

Gateway DB migration 27: `settings` (key = JSON array of path segments,
value = JSON text, `deleted` for a stored removal, `rev`, seal),
`settings_history`, `settings_meta` (the revision counter the running
gateway watches). An older binary ignores them and runs on the file alone;
rollback is dropping the three tables.

Other commands that read the config (`conduit maintenance`, `conduit
member`, …) read `config.json` alone. No runtime key affects them.
