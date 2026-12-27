# Conduit Gateway Security Guide

This guide covers security considerations, best practices, and deployment checklist for the Conduit Go Gateway authentication system.

## Table of Contents

1. [Security Architecture](#security-architecture)
2. [Token Management](#token-management)
3. [Rate Limiting & DoS Prevention](#rate-limiting--dos-prevention)
4. [Information Leakage Prevention](#information-leakage-prevention)
5. [Database Security](#database-security)
6. [Logging & Monitoring](#logging--monitoring)
7. [Configuration Security](#configuration-security)
8. [Deployment Checklist](#deployment-checklist)
9. [Incident Response](#incident-response)

## Recent Security Hardening (2026-03)

The following security fixes were applied based on a red team audit. Operators upgrading from earlier versions should review this section for any configuration changes.

### WebSocket Origin Validation

**What changed:** The WebSocket upgrader now validates the `Origin` header on all upgrade requests. Previously all origins were accepted.

**Default behavior (no config change needed):** When `allowed_origins` is not set, only same-origin requests (no `Origin` header) and localhost origins (`http://localhost:*`, `http://127.0.0.1:*`, `http://[::1]:*`) are permitted. All other origins are rejected and logged.

**If you access Conduit from a web application on a different domain**, add those origins to your config:

```json
{
  "allowed_origins": [
    "https://myapp.example.com",
    "https://internal.corp.net:8443"
  ]
}
```

- Origins are compared case-insensitively.
- Include the scheme and port (if non-standard). No trailing slash.
- Requests with no `Origin` header (non-browser clients, curl, SDKs) are always allowed regardless of this setting.
- Rejected origins are logged: `WebSocket origin rejected: <origin>`.

**If you use the TUI or SSH adapter exclusively**, no change is needed — these use in-process connections, not WebSocket.

### Backup Restore Hardening

**What changed:** `conduit backup restore` now validates every tar entry before extraction:

1. **Path traversal protection** — Entries with absolute paths (`/etc/passwd`) or directory escape (`../../secret`) are rejected.
2. **Symlink/hardlink rejection** — Only regular files and directories are extracted. Symlink and hard link entries are skipped with a warning.

**Impact on operators:** Backups created by Conduit are unaffected (they only contain regular files). If you have third-party tooling that modifies backup archives, ensure entries do not contain symlinks or path traversal sequences.

Rejected entries appear in restore output as warnings:
```
WARNING: rejected database/../../etc/shadow: path traversal in tar entry: database/../../etc/shadow
WARNING: rejected workspace/link.conf: symlink entry not allowed: workspace/link.conf -> /etc/shadow
```

### Tool Sandbox Path Validation

**What changed:** The file sandbox (`tools.sandbox.allowed_paths`) now uses proper directory boundary checking instead of string prefix matching.

**Previous behavior (vulnerable):** An allowed path of `/data/workspace` would also permit access to `/data/workspace-private` because `/data/workspace-private` starts with the string `/data/workspace`.

**New behavior:** Only paths that are actually inside (or equal to) an allowed directory pass validation. `/data/workspace-private` no longer matches `/data/workspace`.

**Impact on operators:** If you relied on the old prefix behavior to allow multiple directories sharing a prefix, you must now list each one explicitly:

```json
{
  "tools": {
    "sandbox": {
      "allowed_paths": [
        "/data/workspace",
        "/data/workspace-private"
      ]
    }
  }
}
```

### File Sandbox: One Symlink-Aware Resolver (conduit-31jg.6)

**What changed:** Read, Write, Edit, Glob, and the Bash `cwd` check now share one resolver, `internal/sandbox`. Before this, Read/Write and Edit used two different checkers. Neither one resolved symlinks.

**The rule:**

1. **Roots.** The roots are `tools.sandbox.allowed_paths` plus `tools.sandbox.workspace_dir`. Relative roots resolve against the gateway's working directory. Each root is then canonicalized (symlinks resolved).
2. **Canonicalizing a path.** The path is made absolute and cleaned. Symlinks are resolved on its deepest existing ancestor, and any components that do not exist yet are appended as-is. If a missing component is a dangling symlink, the path is rejected, because writing through it would create the file wherever the link points.
3. **Containment.** A path is allowed if its canonical form equals a canonical root or sits inside one. The test uses `filepath.Rel` with a proper `..` path-segment check, so a file or folder named `..notes` is allowed.
4. **No roots.** If no roots are configured, every path is denied. Edit used to allow everything in this case.
5. **Where tools do I/O.** Tools read and write the canonical path, so the path that was checked is the path that gets opened.

**Impact on operators:**

- `workspace_dir` now counts as a root for Read and Write, not just for Edit. This only grants access; it never takes any away.
- Relative `allowed_paths` entries such as `./workspace` now work for Read and Write. Before, they never matched.
- A symlink inside a root that points outside all roots is now denied. At startup the gateway logs a `[Sandbox] WARNING: <link> -> <target> ...` line for each such top-level link. To keep access through a link like that, add its target to `allowed_paths`, for example:

```json
{ "tools": { "sandbox": { "allowed_paths": ["/srv/agent", "/mnt/shared"] } } }
```

> **This sandbox is defense-in-depth, not a security boundary, whenever the Bash tool is enabled.** A shell can read or write anything the gateway's OS user can reach, including creating new symlinks. The file sandbox stops an agent from wandering by accident through the structured file tools, and it blocks escapes planted through symlinks in cloned repos or unpacked archives. It cannot contain an agent that has shell access. For a hard boundary, run the gateway as a dedicated low-privilege user (the systemd units already set `UMask=0077`), or disable Bash.

### Bash Command Policy (conduit-23hg)

Before running a command, the Bash tool checks it against `tools.sandbox.command_denylist`, or the built-in list when that key is unset. The check only reads the command string; it never runs anything. Like the file sandbox above, **the denylist is defense-in-depth, not a security boundary.** It catches obvious mistakes and careless commands. An agent that wants to get around it can always find a way, for example with a script file or an interpreter other than a shell.

`tools.sandbox.denylist_mode` picks one of two matchers:

| Mode | How entries match | Trade-off |
|---|---|---|
| `legacy` (**default**) | Case-insensitive substring anywhere in the command, with runs of spaces collapsed. | False positives on text: `grep asphalt` matches `halt`, `ls \|shuf` matches `\|sh`, `echo "rm -rf /"` is blocked. Easy to get around: `/bin/rm -r -f /` is not caught. |
| `command_position` | The command is tokenized and entries match only what the shell would execute. | Quoted text, heredoc bodies and ordinary arguments are not checked. |

How `command_position` works (`internal/tools/shell_lexer.go`, `internal/tools/bash_policy.go`):

- **Splitting.** The command line is split into simple commands at `;`, `&&`, `||`, `|`, `&`, newlines, `( )`, `$( )`, backticks and `<( )`. Substitutions inside double quotes count as commands too.
- **Command word.** For each simple command, the lexer finds the command word. It skips `VAR=value` prefixes, shell reserved words (`if`, `then`, `do`, `{`, `!`, …) and wrappers with their options (`sudo`, `doas`, `env`, `nice`, `ionice`, `nohup`, `timeout`, `command`, `builtin`, `exec`, `xargs`, `stdbuf`, `time`, `busybox`, `setsid`, `chroot`). It then strips quotes and takes the basename, so `"shutdown"`, `/sbin/shutdown` and `sudo shutdown` all match `shutdown`.
- **Entries with arguments.** An entry such as `rm -rf /` or `chown -R` matches when the command word matches and the simple command contains every listed flag and argument. Short flags are compared as a set, so `-rf`, `-r -f` and `-fr` are the same. `--recursive` and `--force` count as `-r` and `-f`. Path arguments are cleaned, so `//` equals `/`. The match on arguments is exact, which means `rm -rf /tmp/x` does **not** match `rm -rf /`, although legacy mode blocks it.
- **Entry name prefixes.** An entry ending in `.` (such as `mkfs.`) matches command words that start with it (`mkfs.ext4`).
- **`|sh`-style entries.** These match when the command after a pipe is that interpreter: `curl … | sh` and `… | sudo bash`.
- **`> target` entries.** These match a redirection to that target. Targets under `/dev/` also match by prefix.
- **Nested commands.** Strings passed to `sh`/`bash`/`zsh`/… `-c`, the arguments of `eval`, and `env -S` strings are parsed and checked the same way, recursively.
- **Entries with no command shape** (for example the built-in fork-bomb string) keep literal substring matching.
- **Fail closed.** In each of these cases the legacy substring check runs over the affected text:
  - The command, or a nested `-c` string, cannot be tokenized (unbalanced quotes, an unterminated `$(`, or nesting deeper than 16 levels).
  - A command word is itself an expansion (`$CMD`, `$(…)`).
  - An unquoted heredoc body or a `${…}` expansion contains a command substitution.

**`strict_autonomous`** (default `true`) applies only in `command_position` mode. When a session has no live human, the legacy substring check runs **in addition to** command-position matching. That covers heartbeat, cron and sub-agent sessions (session keys `heartbeat_`, `cron_`, `subagent_`), any wake (`types.WakeSource`) and turns marked non-interactive by `approval.WithNonInteractive`. Nobody is watching those sessions, so they keep the stricter behavior, including its false positives. Set it to `false` to use command-position matching everywhere.

A denied command returns `command_denied` with the matched entry, the mode and the reason (for example `command word "rm" in command position`). The same details go to the `[Exec] DENIED` log line, which helps the agent understand the block instead of rephrasing the command to get past it.

**Opting in.** Set the mode in config and restart the gateway:

```json
{ "tools": { "sandbox": { "denylist_mode": "command_position" } } }
```

To revert, remove the key or set it to `"legacy"`.

### Outbound HTTP: WebFetch SSRF Guard and Bounded Bodies (conduit-31jg.7)

**SSRF guard.** WebFetch uses its own HTTP client, built in `internal/httpsafe`. That client resolves each hostname itself and checks every **resolved IP** at connect time, then dials only the IP it checked. A socket-level `Control` hook checks the final address again. Every redirect hop goes through the same dialer. Because the check runs on the connect-time IP, DNS rebinding cannot bypass it. The client ignores environment proxies, because routing through a proxy would skip the per-IP check.

| Destination | Default | Configurable |
|---|---|---|
| Link-local `169.254.0.0/16` (incl. cloud metadata `169.254.169.254`), `fe80::/10`, `0.0.0.0/8`, `::`, multicast, broadcast | **Always blocked** | No |
| Loopback `127.0.0.0/8`, `::1` (the gateway's own API on :18789) | Blocked | Allow specific `host:port` via `allowed_hosts` |
| Private RFC1918, ULA `fc00::/7`, CGNAT `100.64.0.0/10` | **Allowed** (homelab LAN devices) | Block with `block_private_networks` |
| Everything else | Allowed | — |

```json
{
  "tools": {
    "web": {
      "block_private_networks": false,
      "allowed_hosts": ["localhost:8123", "192.168.1.20:80", "127.0.0.1:*"]
    }
  }
}
```

In `allowed_hosts`, each host must be an IP literal or `localhost`, where `localhost` matches any loopback address. The port can be `*`. These entries can reopen a loopback or private address, but never a link-local one.

**Bounded bodies.** Every `io.ReadAll(resp.Body)` on an external response now goes through `httpsafe.ReadLimited`. Tool-side `json.NewDecoder(resp.Body)` calls go through `httpsafe.LimitReader`. Oversized bodies return `ErrBodyTooLarge`. The limits are 64 KiB for error bodies, 1 MiB for small control-plane replies, 32 MiB for API JSON, 10 MiB for WebFetch pages, and 50 MiB for media. WebFetch keeps the part of a page that fits the limit and marks the result `truncated`.

## Human-in-the-Loop Approvals (conduit-31jg.43)

Some tool actions are too risky to let the model perform alone. For these, the `internal/approval` package makes the agent ask the human who started the turn. The only action wired to it so far is **sending email as the owner's account** through the gog/email skill (`account` or `from` set to one of `skills.gog.owner_aliases`; see CONFIG.md). Reading, searching and listing the owner inbox is unchanged. Sends from the agent's own account (`skills.gog.agent_aliases`) need no approval.

**Interactive turns (Telegram, TUI over SSH, WebSocket chat).** The tool sends nothing. It registers a pending approval and returns "NOT SENT YET — awaiting the owner's approval" to the model. The gateway posts a prompt in the same chat showing the owner identity, recipients, subject and body, with a 6-character code. The human replies `YES <code>` or `NO <code>`. On Telegram they can instead tap the Approve/Deny inline buttons, which send exactly that text. On YES the gateway runs the frozen, approved send and reports the result in the chat. It also adds a `[System note: ...]` to the session so the model learns the outcome on its next turn.

**Non-interactive turns (heartbeat, cron, sub-agents, session wake, HTTP test API, anything unknown).** The request hard-fails with `NOT SENT: ... non-interactive (origin: <source>)`. Nothing is prompted and nothing is sent.

Guarantees:

| Property | How |
|---|---|
| Only the human can approve | Approval replies are accepted only by `approval.Manager.HandleReply`. That function is called solely from human inbound paths: `handleIncomingMessage`, `handleWebSocketChat` and `DirectClient.SendChatWithID`. Tool args, assistant text, `SessionsSend` and wakes never reach it. The code is not shown to the model. |
| Bound to exact parameters | The approved send runs a deep copy of the args that was frozen at request time. A SHA-256 fingerprint over (skill, action, canonical args) is re-checked before it runs. Approving A never authorizes B. Each request gets its own code. |
| Bound to origin | The reply must come from the same channel, user and session that requested it. |
| Single use, short-lived | The code is deleted on first use. TTL is 5 minutes. Three unmatched codes in a session cancel every pending approval in that session. |
| No deadlock | Approval does not block the turn. The tool returns at once, so the per-session turn lock (`ai.Router.turnLocks`) is released normally. The reply is consumed before the busy-ack, the transcript write and the router call, so it is never queued behind an in-flight turn. |
| Fail closed | An unknown or non-interactive origin, a channel that cannot prompt, no approver configured, a timeout, a NO, a wrong code or an execution error all mean nothing is sent. |
| Audit | Every request, prompt failure, approval, denial, timeout, rejected reply and execution result is logged with slog (`component=approval`, `event=approval.*`). Recipient, subject and body length are logged. The body is never logged. |

**Reusing it for other risky tools** (for example conduit-w3l7 runbook gates, or SSH/K8s actions that currently return "requires approval"): build an `approval.Action` with a Kind, Title, display Fields, loggable Audit fields and a `Fingerprint`. Then call `Manager.Request(ctx, action, execFn)` from the tool and return a pending result. `execFn` runs only after a bound human approves. Interactive entry points attach the origin with `approval.WithInteractiveOrigin`. New non-interactive entry points should call `approval.WithNonInteractive(ctx, "<source>")`, although an unmarked context already fails closed.

### Deleting files and stopping jobs

The prompt tells the model to ask before it deletes something the owner did not name, but models do not always obey. So the gateway asks:

- **Bash** (`internal/tools/bash_delete.go`): a command that runs `rm`, `rmdir`, `unlink`, `shred`, `find -delete`, `find -exec rm`, `git clean` or `rsync --delete`. Wrappers (`sudo`, `env`, `xargs`, `sh -c`) and loops are looked through; quoted text such as `echo "rm a"` is not a delete. The whole command is held, not only the delete, and it runs exactly as shown, in the directory shown. The denylist and the protected paths are checked before the prompt and again after the yes.
- **Cron** (`internal/tools/scheduling/cron_confirm.go`): `cancel`, `disable` and `heartbeat_disable`. If a job was edited while the prompt was open, nothing is done.

Not asked:

- `rm`, `rmdir`, `unlink` and `shred` when every operand is a literal path below `/tmp`, `/var/tmp` or `$TMPDIR` and outside the workspace.
- Work the owner arranged that runs with nobody there: scheduled jobs, the heartbeat, and a swipe that runs an approved chain. A Bash delete there is logged (`[Exec] DELETE without approval`).

Refused, because nobody can answer: sub-agents, wakes (for example an MQTT event), MCP clients and the HTTP test API. A sub-agent has to report back so the main chat can ask.

**This is a safety net, not a sandbox.** It does not see a file removed by a script or an interpreter (`python -c`, `make clean`), emptied by a redirect, overwritten by the Write tool, or moved away with `mv`.

## MCP Endpoint Auth (conduit-31jg.8)

The claude-code MCP bridge (`127.0.0.1:18791`) exposes Bash/Write/Message, so it requires `Authorization: Bearer <token>`. The token is a dedicated 0600 secret (`{data_dir}/auth/mcp_token`), compared in constant time; the SDK's DNS-rebinding and cross-origin protections remain enabled. `mcp.require_auth` unset = warn-only transition (unauthenticated requests served and logged, wrong tokens rejected); set it to `true` once clients send the header. MCP tool calls go through the ExecutionEngine (timeout, truncation, reflection, panic recovery) and are non-interactive for approvals, so owner-account email sends fail closed. Details: [docs/claude-code-provider.md](../docs/claude-code-provider.md#authentication).

## Home Control

Home devices (`home` config, see [Home Control](home.md)) let a rich client
and the agent switch real devices: lights, but also locks, garage doors and
an alarm. This section is the threat model in short. The full rules are in
[docs/rich-client.md, "Home devices"](../docs/rich-client.md#home-devices).

**Who can command.** Only an owner connection that declares the `entities`
capability receives device names and states or may send `entity_command`.
Every other connection is answered `denied` and sees nothing. Tokens without
an explicit role count as owner, and the gateway logs a warning when such a
token declares `entities`; tag tokens that must not switch devices with
`conduit token set-role <id> automation`. A client can only command
devices on an `entity` node of a scene it is currently shown (`not_shown`
otherwise), so it cannot reach arbitrary ids.

**Tap versus agent.** A tap is the owner acting: the tier decides
(`direct` acts, `confirm` asks in the client, `locked` acts only for ids on
`home.control.allow`, after a confirmation). The agent never gets a tap's
trust. Its `Home` tool needs the owner's `YES <code>` approval for every
command except a `direct` zigbee2mqtt device whose command topic the owner
exempted in `mqtt.approval`, and that shortcut applies only in a live
conversation (never cron, heartbeat, sub-agent, wake, MCP, automation token
or a turn resumed after a restart). Locked devices and scenes or scripts are
refused outright from a turn nobody can answer. The agent can never disarm
and never supplies an alarm code.

**Confirmations are bound.** A confirmation token is issued by the gateway,
single use, valid 60 seconds, and bound to the connection, the device's
identity, the action and the value; a mismatch gets a fresh confirmation.
The prompt is written from the registry name and the id, never from a tile
label or model text. Agent approvals freeze the validated command (numbers
rounded to what the prompt shows), and what runs is that command for the
device it was checked against.

**Alarm codes.** A code is accepted only with a token from a code step for
that connection, device, action and value. It is used for that one command
and never logged, audited or stored; the frame and request types print it
as `[redacted]` under every format. Five wrong codes in 10 minutes for one
alarm refuse its coded commands from the gateway for 5 minutes; only one
coded command runs per alarm at a time, and each reserves its attempt before
it runs, so slow panels and parallel connections cannot bypass the limit.
A failed Home Assistant disarm that is not a transport, missing-service or
token failure counts as a wrong code (fail closed).

**Identity checks.** Every entity carries the identity of the physical
device behind its id (`ha:<platform>:<unique id>` for Home Assistant). A
command is refused (`unavailable`) when the id now names another device.
When Home Assistant reports an entity or device registry change, the
affected entities take no commands until the registries have been fetched
again; the health check warns if that takes over 30 seconds.

**Keys the agent cannot change.** `update_config` refuses `home.enabled`,
everything under `home.control` (tiers, allow list, rate limits) and
everything under `home.home_assistant` (URL, token, CA, which devices are
taken, `read_only`), even with approval, as it refuses `tool_policy`. It can
propose `mqtt.publish_allowed` and `mqtt.approval` changes, which the owner
approves; a change that widens an exemption is flagged `LOWERS HUMAN
APPROVAL`. Read those prompts with care: an exempt topic is one the agent
and direct-publish buttons can switch without asking.

**The Home Assistant token.** It is expanded from `${HA_TOKEN}` at load and
never written back: the config file is only rewritten from its own text,
`Config.Save` refuses a parsed config holding the token, and a token equal
to the redaction marker `[redacted]` is a load error. It is never logged or
put into errors. TLS is always verified (`ca_file` adds a private CA), no
proxy is used, redirects are not followed. An `http://` URL sends the token
in clear: the gateway warns at startup and the health check warns.

**Known limitation: `secrets_file` is not protected.** The config file, its
`.bak` and its approved snapshot are in the sandbox-protected set: the
`Write` and `Edit` tools refuse them, and the `Bash` tool refuses commands
that could write them. That `Bash` refusal is best-effort pattern matching
(`internal/tools/bash_protect.go`): a path assembled at run time gets past
it, and the startup check of the approved config catches what it misses.
The `secrets_file` and the process environment are in no protected set and
have no startup check. A value written as `${VAR}` in config.json is
therefore only as safe as the place it comes from.

- Keeping `secrets_file` outside `tools.sandbox.allowed_paths` keeps it from
  the `Read`, `Write` and `Edit` tools only. `Bash` confines its working
  directory to the sandbox, not the paths a command names
  (`internal/tools/exec.go`), so an agent with the `Bash` tool can in
  principle read or rewrite the secrets file. A Home Assistant token (or
  any other `${VAR}` value) kept there is only as protected as the host
  account the gateway runs as.
- The real defence for the Home Assistant URL is to write
  `home.home_assistant.url` literally in config.json (never `${HA_URL}`).
  Then the destination of the token and of every command can only change
  through the config file, which the agent cannot write without the
  owner's approval and the startup check. A rewritten token alone still
  goes to that literal URL.

**Untrusted device text.** Device names, areas and sensor text come from the
broker and Home Assistant. The registry strips control and format
characters and bounds their length, and the `Home` tool's output (and a
`Chain` result that includes it) is wrapped as untrusted content.

**Raw MQTT buttons.** An `action` node's fixed MQTT publish is sent without
a turn only for approval-exempt topics. With a zigbee2mqtt source, a
publish under its base topic must also pass a guard: only `<device>/set`
of a known device whose every entity is `direct` and controllable, with
keys those entities govern. Bridge requests, `/get`, state and
availability topics are refused, so a button cannot forge device state or
reach a lock through raw MQTT.

**Policy classes.** Device commands are classified
`home.<domain>.<action>` (for example `home.lock.unlock`, `home.scene.run`;
`home.invalid` for a malformed frame), direct publishes `home.mqtt.publish`,
and `Device` tool calls `device.call.<tool>`. On the two tap paths the
`tool_policy` table is enforced even in shadow mode (`deny` refuses; `ask`
refuses an entity tap and turns an MQTT button tap into a turn); for the
agent's tools it is recorded like every other tool. Every tap decision,
refused or carried out, and every agent `act` is written to
`<data_dir>/logs/policy-decisions.jsonl` (origin `tap` or `agent`, never a
value or code), reviewable with `conduit policy report`. Frames over the
per-connection rate and frames from connections that may not command are
not recorded, so a client cannot flood the log.

## Security Architecture

### Authentication Flow

The authentication system uses a token-based approach with the following security properties:

1. **Token Generation**
   - Uses `crypto/rand` for cryptographically secure random bytes
   - 256-bit tokens (32 bytes) for strong entropy
   - Prefix `conduit_` for easy identification

2. **Token Storage**
   - Tokens are **never stored in plaintext**
   - Only SHA256 hashes are persisted in the database
   - Hashes use constant-time comparison to prevent timing attacks
   - Token IDs are UUIDs for anonymization

3. **Token Validation**
   - Incoming tokens are hashed with SHA256
   - Hash is compared against stored hashes
   - Timing-safe comparison prevents timing attacks
   - Response doesn't reveal whether token exists or is invalid

4. **Expiration Enforcement**
   - Expiration times are checked on every validation
   - Expired tokens are rejected immediately
   - No background cleanup needed (lazy evaluation)

### Threat Model

We protect against:

| Threat | Mitigation |
|--------|-----------|
| Token interception | HTTPS required in production, store in secrets |
| Token replay | Tokens are stateless; IP restriction optional |
| Brute force guessing | 256-bit entropy; 2^256 possible tokens |
| Timing attacks | Constant-time hash comparison |
| Database compromise | Only hashes stored; raw token is unrecoverable |
| Token leakage in logs | Tokens masked in error messages |
| Expired token use | Checked on validation; immediate rejection |
| DoS attacks | Rate limiting per IP and per client |

## Token Management

### Token Lifecycle

#### Creation Phase

```bash
conduit token create --client-name "my-app" --role automation --expires-in "90d"
```

**What happens:**
1. 256-bit random token generated
2. SHA256 hash computed and stored in database
3. Raw token returned once (never retrievable again)
4. Token ID (UUID) associated with client name

**Best practices:**
- Create tokens with reasonable expiration (30-90 days for prod, 1 year for dev)
- Add metadata to track purpose and owner
- Store returned token immediately in secrets management

#### Active Phase

**Valid requests with token:**
```bash
curl -H "Authorization: Bearer conduit_abc123..." http://localhost:18789/api/...
```

**What happens:**
1. Token extracted from request
2. Hash computed from provided token
3. Database queried for matching hash
4. Expiration checked
5. `last_used_at` timestamp updated

**Security properties:**
- No plaintext token passes through logs
- Hash comparison prevents token visibility
- Expiration prevents indefinite token use
- `last_used_at` helps identify abandoned tokens

#### Rotation Phase

```bash
# Create new token
conduit token create --client-name "my-app" --role automation

# Update application with new token

# Revoke old token
conduit token revoke <old-token-id>
```

**Best practices:**
- Rotate tokens at least every 6 months
- Rotate immediately if compromised
- Maintain one-week overlap during rotation
- Monitor token usage to ensure rotation was successful

#### Revocation Phase

```bash
conduit token revoke <token-id>
```

**What happens:**
1. Token marked as inactive in database
2. Any request with that token is rejected
3. Action is immediate and irreversible
4. No cleanup or async tasks needed

**Emergency revocation:**
```sql
-- Direct database access if CLI unavailable
UPDATE auth_tokens SET is_active = 0 WHERE token_id = 'uuid-here';
```

### Token Storage Checklist

- [ ] Tokens stored in environment variables or secrets manager
- [ ] Never committed to version control
- [ ] Never logged or printed to stdout
- [ ] File permissions restricted (600 for secrets files)
- [ ] In production, use secrets manager (e.g., HashiCorp Vault, AWS Secrets Manager)
- [ ] Tokens rotated every 90 days or sooner
- [ ] Old tokens revoked after rotation overlap period

## Rate Limiting & DoS Prevention

### Rate Limit Configuration

The gateway implements two-tier rate limiting:

```json
{
  "ratelimit": {
    "enabled": true,
    "anonymous": {
      "windowSeconds": 60,
      "maxRequests": 100
    },
    "authenticated": {
      "windowSeconds": 60,
      "maxRequests": 1000
    },
    "cleanupIntervalSeconds": 300
  }
}
```

**Behavior:**
- Anonymous (no token): 100 req/min per IP
- Authenticated (with token): 1000 req/min per client token
- Sliding window (not fixed window) prevents time-boundary bursts

### Rate Limit Mechanics

1. **Identification**
   - Anonymous: Client IP address
   - Authenticated: Token/client identifier

2. **Tracking**
   - Requests tracked in memory using sliding window
   - Window size: 60 seconds (configurable)
   - Per-identifier counters maintained

3. **Enforcement**
   - Requests exceeding limit rejected with 429 status
   - `Retry-After` header indicates wait time
   - Remaining quota in `X-RateLimit-Remaining` header

4. **Cleanup**
   - Old window data purged periodically
   - Memory-bounded: windows older than `cleanupIntervalSeconds` removed
   - No unbounded memory growth

### Rate Limit Bypass Prevention

**Potential bypasses and mitigations:**

| Attack | Mitigation |
|--------|-----------|
| Distributed IPs | Track per-token not IP for auth requests |
| Token enumeration | Same 429 response regardless of token validity |
| Slow requests | Timeout + rate limiting apply to request count, not duration |
| WebSocket keepalive | Each message counts toward limit |

### DoS Protection Recommendations

1. **Configure appropriately for your load:**
   ```bash
   # For high-traffic apps
   authenticated.maxRequests = 5000  # per minute
   anonymous.maxRequests = 500       # per minute per IP
   ```

2. **Monitor rate limiting:**
   ```bash
   # Check logs for rate limit hits
   journalctl -u conduit | grep "Rate limit exceeded"
   ```

3. **Implement client-side backoff:**
   ```python
   # Clients should respect Retry-After header
   retry_after = int(response.headers["Retry-After"])
   time.sleep(retry_after)
   ```

4. **Use reverse proxy limits:**
   ```nginx
   limit_req_zone $binary_remote_addr zone=per_ip:10m rate=100r/m;
   limit_req zone=per_ip burst=10;
   ```

5. **Monitor for attack patterns:**
   - Track 429 responses per IP
   - Alert on sudden spikes in rate limit hits
   - Block IPs with sustained attacks

## Information Leakage Prevention

### Error Messages

All authentication errors return generic messages:

```json
// Token missing
{"error": "unauthorized", "message": "Authentication required"}

// Token invalid/expired
{"error": "forbidden", "message": "Access denied"}

// Rate limited
{"error": "rate_limit_exceeded", "message": "Rate limit exceeded", "retry_after": 45}
```

**Why generic messages?**
- Prevent attackers from enumerating tokens
- Don't reveal whether token exists or is expired
- Prevent timing attacks based on error messages

### Logging

**What IS logged:**
- Request path and method
- Client name (authenticated requests only)
- Token source (header, parameter, etc.)
- Rate limit violations
- Request timing metrics

**What IS NOT logged:**
- Raw tokens or token hashes
- Token details in error paths
- Query parameters (which may contain tokens)
- Request/response bodies

**Example safe log:**
```
[Auth] Request authenticated: client=my-app path=/api/channels/status source=bearer_header
[RateLimit] Rate limit exceeded: GET /api/test (identifier: my-app, type: authenticated_client)
[WS Auth] Connection authenticated: client=my-app source=websocket_protocol
```

### Header Handling

The gateway strips sensitive headers from logs:

- `Authorization` header values not logged
- `X-API-Key` header values not logged
- Only header names appear in debug logs

### Database Query Logs

If database query logging is enabled:

- Token hashes ARE logged (safe, not reversible)
- Avoid logging full query results
- Redact any identifiable information

## Database Security

### SQLite Configuration

```sql
-- Enable secure defaults
PRAGMA foreign_keys = ON;        -- Enforce referential integrity
PRAGMA journal_mode = WAL;       -- Write-ahead logging for crash recovery
PRAGMA synchronous = FULL;       -- Ensure durability
```

### Table Schema

```sql
CREATE TABLE auth_tokens (
    token_id TEXT PRIMARY KEY,
    client_name TEXT NOT NULL,
    hashed_token TEXT UNIQUE NOT NULL,    -- SHA256, not reversible
    created_at DATETIME NOT NULL,
    expires_at DATETIME,                   -- NULL = no expiration
    last_used_at DATETIME,
    is_active BOOLEAN DEFAULT 1,           -- Soft delete
    metadata TEXT DEFAULT '{}'             -- JSON metadata
);

-- Index for fast lookups
CREATE INDEX idx_auth_tokens_hashed_token ON auth_tokens(hashed_token);
CREATE INDEX idx_auth_tokens_client_name ON auth_tokens(client_name);
```

### Security Properties

1. **No plaintext tokens**
   - Only SHA256 hashes stored
   - Hashes are not reversible
   - Database compromise doesn't leak tokens

2. **Referential integrity**
   - Foreign keys enabled
   - Data consistency enforced

3. **Audit trail**
   - `created_at` timestamp
   - `last_used_at` for usage tracking
   - Soft deletes via `is_active` flag

4. **Metadata constraints**
   - Arbitrary key-value pairs
   - Stored as JSON
   - Searchable and queryable

### File Permissions

```bash
# Database file permissions
-rw------- 1 conduit developers gateway.db  # Readable/writable by the conduit user only

# Ensure proper ownership
sudo chown conduit:developers /path/to/gateway.db
sudo chmod 600 /path/to/gateway.db   # also applies to gateway.db-wal / gateway.db-shm

# Directory permissions
drwx------ conduit developers /path/to/data/dir   # chmod 700
```

### Backup Security

Back up with `conduit backup create` (or scheduled backups, `maintenance.backups`), never by copying `gateway.db` while the gateway runs. **Archives contain credentials by default**: the token-signing key, OAuth tokens, the MCP token, TLS, tailnet and SSH private keys, `.env` and every credential file the config names. See [DEPLOYMENT.md](../DEPLOYMENT.md#backup-and-restore).

1. **Keep them owner-only:** archives are written 0600 (scheduled ones in a 0700 directory; the housekeeping report warns `backup_mode` about wider modes). Use `umask 077` when copying them.
2. **Encrypt before they leave the host:**
   ```bash
   gpg --encrypt --recipient owner@example.com conduit-backup.tar.gz
   ```
3. **Leave secrets out when the copy does not need them:** `--no-secrets` (or `maintenance.backups.no_secrets`). The databases and the config stay in the archive either way, so an inline secret in the config is still there.
4. **Verify:** scheduled archives are verified after writing (stream checksums, per-entry SHA-256, `quick_check` of the gateway database, a restore plan) and get a `.sha256` file; `conduit backup restore --dry-run <archive>` prints what a restore would write.
5. **Restoring is privileged:** credentials kept outside the data directory are restored only with `--restore-external`, and `authorized_keys` and config-named SSH keys only with `--restore-ssh-keys`.

The agent cannot redirect or strip scheduled backups: `update_config` refuses `maintenance.backups.dir` and `maintenance.backups.no_secrets`. It also refuses `threads.deletion`, `threads.summary_review_days`, a shorter `threads.archive_retention_days`, every `maintenance.retention.*` key and the policy of a retention task; destructive housekeeping commands (`run-task --apply`, `token prune --yes`, `pairing prune --yes`, `thread delete`, `thread retention accept-clock`) refuse to run from the agent's tool shell (`CONDUIT_TOOL_SHELL`, best effort).

## Logging & Monitoring

### Log Levels

Configure logging appropriately:

```json
{
  "logging": {
    "level": "info"  // debug, info, warn, error
  }
}
```

**For production:** Use `info` level
**For troubleshooting:** Use `debug` level temporarily

### Log Destinations

```bash
# View gateway logs
journalctl -u conduit -f

# Log file (if configured)
tail -f /var/log/conduit/gateway.log

# Structured logging (JSON)
journalctl -u conduit -o json | jq .
```

### Metrics to Monitor

1. **Authentication metrics:**
   ```
   - Successful authentications per minute
   - Failed authentications per minute (should be low)
   - Token creation rate
   - Token revocation rate
   ```

2. **Rate limiting metrics:**
   ```
   - 429 responses per minute
   - Rate limit hits by identifier
   - Max requests approaching limit threshold
   ```

3. **Performance metrics:**
   ```
   - Auth middleware latency (p50, p95, p99)
   - Token validation cache hit rate
   - Database query time
   ```

4. **Security metrics:**
   ```
   - Invalid token attempts (should match failed auth)
   - Expired token attempts
   - Anonymous vs authenticated request ratio
   ```

### Alert Thresholds

Set up alerts for:

- `Failed authentications > 10/min` - Possible attack
- `Rate limit hits > 100/min from single IP` - Potential DoS
- `Token creation > 10/hour` - Unusual pattern
- `Auth middleware latency p95 > 100ms` - Performance degradation

## Configuration Security

### Secure Defaults

The gateway comes with secure defaults:

```json
{
  "auth": {
    "enabled": true,
    "required": true
  },
  "ratelimit": {
    "enabled": true,
    "anonymous": {
      "windowSeconds": 60,
      "maxRequests": 100
    },
    "authenticated": {
      "windowSeconds": 60,
      "maxRequests": 1000
    }
  },
  "logging": {
    "level": "info",
    "maskTokens": true
  }
}
```

### Configuration Validation

Never disable security features in production:

```bash
# ✓ GOOD - auth required
conduit server --config config.json  # Has "auth.required": true

# ✗ BAD - auth disabled (security risk)
# Config with "auth.enabled": false
```

### Configuration Files

Protect configuration files:

```bash
# Restrict permissions
chmod 600 config.json

# Remove from version control
echo "config.json" >> .gitignore
echo "*.db" >> .gitignore
echo ".env" >> .gitignore
```

## Deployment Checklist

### Pre-Deployment

- [ ] **Authentication enabled** - `auth.enabled: true` in config
- [ ] **Auth required for protected endpoints** - `auth.required: true`
- [ ] **Rate limiting enabled** - `ratelimit.enabled: true`
- [ ] **Database encrypted at rest** - Use encrypted storage or LUKS
- [ ] **HTTPS enabled** - TLS certificates installed
- [ ] **Secrets stored securely** - Not in code or config files
- [ ] **Logging configured** - Log level set appropriately
- [ ] **Backups configured** - Daily encrypted backups
- [ ] **Monitoring enabled** - Alerts set up for key metrics

### Initial Deployment

- [ ] **Database initialized** - Tables created with proper schema
- [ ] **Admin token created** - For initial setup
- [ ] **File permissions correct** - 600 for DB, 600 for config
- [ ] **Service account created** - Limited privileges
- [ ] **Process running as unprivileged user** - Not root
- [ ] **SSL/TLS configured** - Certificate valid and not self-signed
- [ ] **Firewall rules in place** - Only allow necessary ports
- [ ] **Backup tested** - Restore process verified

### Ongoing Operations

- [ ] **Token rotation schedule** - Quarterly or sooner
- [ ] **Database maintenance** - Monthly `VACUUM`, integrity checks
- [ ] **Log rotation** - Prevent unbounded disk usage
- [ ] **Monitoring review** - Alert thresholds appropriate
- [ ] **Security patches** - Apply Go updates and dependencies
- [ ] **Incident response plan** - Documented and tested
- [ ] **Access audit** - Review who has access to tokens

## Incident Response

### Suspected Token Compromise

If you believe a token has been compromised:

**Immediate actions (within minutes):**

```bash
# 1. Revoke the token immediately
conduit token revoke <token-id>

# 2. Check token usage logs
journalctl -u conduit | grep "client=<client-name>"

# 3. Monitor for unauthorized access
journalctl -u conduit | grep -i "error\|failed"
```

**Follow-up actions (within hours):**

1. Create new replacement token
2. Update all systems using old token
3. Analyze logs for unauthorized activity
4. Check for persistence (backdoors, additional tokens)

**Reporting:**

```bash
# Create incident report
cat > incident-report.md << EOF
## Token Compromise Incident

- **Time discovered:** 2026-02-07 14:30 UTC
- **Token ID:** uuid-here
- **Client:** my-app
- **Created:** 2026-01-15
- **Last rotated:** 2026-01-30
- **Revoked:** 2026-02-07 14:35
- **Compromise source:** (suspected source)
- **Duration exposed:** ~5 minutes
- **Unauthorized requests:** (check logs)
- **Remediation:** New token created and deployed

## Follow-up
- [ ] Change all related passwords
- [ ] Enable additional monitoring
- [ ] Review access logs for other tokens
- [ ] Document lessons learned
EOF
```

### Database Compromise

If the database file is exposed:

**Risk assessment:**
- Raw tokens are **NOT recoverable** from hashes
- Attacker gains knowledge of active tokens (but not their values)
- Attacker knows client names and metadata

**Response:**

```bash
# 1. Revoke ALL tokens immediately
# (SQL query if CLI unavailable)
sqlite3 gateway.db "UPDATE auth_tokens SET is_active = 0 WHERE token_id != '';"

# 2. Create new tokens for all clients
for client in $(openclw-go token list | awk '{print $2}'); do
    conduit token create --client-name "$client" --role automation
done

# 3. Distribute new tokens securely
# (use secure channel - not email, not Slack)

# 4. Verify no unauthorized tokens created
conduit token list --include-revoked | tail -20

# 5. Review access logs for suspicious activity
journalctl -u conduit -n 1000 | grep -i error
```

### Denial of Service

If experiencing DoS attacks:

1. **Check rate limit logs:**
   ```bash
   journalctl -u conduit | grep "Rate limit exceeded"
   ```

2. **Identify attack source:**
   ```bash
   journalctl -u conduit | grep "Rate limit" | awk '{print $NF}' | sort | uniq -c | sort -rn
   ```

3. **Temporarily increase limits** (if under attack):
   ```json
   {
     "ratelimit": {
       "anonymous": { "maxRequests": 500 },  // Increased temporarily
       "authenticated": { "maxRequests": 5000 }
     }
   }
   ```

4. **Implement IP blocking:**
   ```bash
   # In reverse proxy (nginx)
   deny 192.168.1.100;
   deny 192.168.1.101;
   ```

5. **Scale infrastructure:**
   - Load balance across multiple gateway instances
   - Each instance tracks rate limits independently
   - Use shared rate limit service for consistency

### Support Escalation

When to escalate:

- Suspected compromise with evidence of unauthorized access
- Database corruption or data loss
- Widespread service outages
- Suspicious patterns not covered by monitoring

Contact Conduit support with:
- Timeline of events
- Relevant log excerpts
- Current risk assessment
- Steps already taken

## Security Testing

### Penetration Testing

Test your deployment:

```bash
# 1. Valid token auth
curl -H "Authorization: Bearer $VALID_TOKEN" \
  http://localhost:18789/api/test  # Should succeed

# 2. Invalid token
curl -H "Authorization: Bearer invalid" \
  http://localhost:18789/api/test  # Should fail with 403

# 3. Missing token
curl http://localhost:18789/api/test  # Should fail with 401

# 4. Rate limiting
for i in {1..150}; do
  curl -H "Authorization: Bearer $TOKEN" http://localhost:18789/api/test
done
# After 100 requests, should get 429

# 5. Expired token
conduit token create --client-name test --role owner --expires-in "-1h"
# Should be rejected immediately
```

### Vulnerability Scanning

Scan dependencies for vulnerabilities:

```bash
# Go security scanner
go list -json ./... | nancy sleuth

# Or using govulncheck
govulncheck ./...

# OWASP Dependency-Check
dependency-check --project "Conduit Gateway" --scan .
```

## Further Reading

- [OWASP Authentication Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/Authentication_Cheat_Sheet.html)
- [OWASP API Security Top 10](https://owasp.org/www-project-api-security/)
- [Go Security Best Practices](https://golang.org/security)
- [SQLite Security](https://www.sqlite.org/security.html)
