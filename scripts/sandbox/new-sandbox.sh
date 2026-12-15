#!/usr/bin/env bash
# new-sandbox.sh: build a throwaway Conduit install for testing a branch,
# isolated from any gateway already running on this machine.
#
# It creates DIR with its own binary, config, data directory, pidfile, token
# secret, workspace and port, copies only the provider keys the config
# references, approves the config and makes an owner token. It never starts,
# stops or reads the state of another gateway. See docs/sandbox.md.
#
#   scripts/sandbox/new-sandbox.sh --dir ~/conduit-sandbox \
#     [--port 18990] [--ai-from /path/to/config.json] \
#     [--secrets /path/to/.secrets]... [--key NAME]... \
#     [--tools Read,Glob,...] [--plugin-entry '{"name":...}']... \
#     [--token-days 7]
set -euo pipefail

die() { echo "new-sandbox: $*" >&2; exit 1; }
need() { command -v "$1" >/dev/null 2>&1 || die "needs $1 on PATH"; }

DIR="" PORT=18990 AI_FROM="" TOOLS="Read,Glob,Find,Context,SessionStatus,Gateway,Widget" TOKEN_DAYS=7
SECRETS=() KEYS=() PLUGINS=()
while [ $# -gt 0 ]; do
  case "$1" in
    --dir) DIR="$2"; shift 2 ;;
    --port) PORT="$2"; shift 2 ;;
    --ai-from) AI_FROM="$2"; shift 2 ;;
    --secrets) SECRETS+=("$2"); shift 2 ;;
    --key) KEYS+=("$2"); shift 2 ;;
    --tools) TOOLS="$2"; shift 2 ;;
    --plugin-entry) PLUGINS+=("$2"); shift 2 ;;
    --token-days) TOKEN_DAYS="$2"; shift 2 ;;
    -h|--help) sed -n '2,15p' "$0"; exit 0 ;;
    *) die "unknown argument $1 (see --help)" ;;
  esac
done

need go; need jq; need curl
[ -n "$DIR" ] || die "--dir is required"
case "$PORT" in ''|*[!0-9]*) die "--port must be a number" ;; esac
case "$TOKEN_DAYS" in ''|*[!0-9]*) die "--token-days must be a number" ;; esac
# An absolute path for a directory that may not exist yet. `realpath -m`
# is GNU only, so this also runs on a Mac.
DIR=$(python3 -c 'import os, sys; print(os.path.realpath(sys.argv[1]))' "$DIR")
if [ -e "$DIR" ] && [ -n "$(ls -A "$DIR" 2>/dev/null)" ]; then
  die "$DIR exists and is not empty; pick a new directory"
fi
if curl -s -m 2 -o /dev/null "http://127.0.0.1:$PORT/health"; then
  die "something already answers on port $PORT; pick another --port"
fi
REPO=$(cd "$(dirname "$0")/../.." && pwd)
[ -f "$REPO/cmd/gateway/main.go" ] || die "run this script from a Conduit checkout"

# The AI section: copied from an existing config, or one Anthropic provider.
# Credentials must be ${VAR} references: a config with literal keys is refused,
# so no key is ever written into the sandbox's config.json.
if [ -n "$AI_FROM" ]; then
  [ -r "$AI_FROM" ] || die "cannot read $AI_FROM"
  AI=$(jq -e '.ai' "$AI_FROM") || die "$AI_FROM has no ai section"
  TZ_CFG=$(jq -r '.timezone // empty' "$AI_FROM")
else
  AI='{"default_provider":"anthropic","providers":[{"name":"anthropic","type":"anthropic","model":"claude-sonnet-5-5","api_key":"${ANTHROPIC_API_KEY}"}]}'
  TZ_CFG=""
fi
LITERAL=$(jq -r '[paths(strings) as $p | select(($p[-1]|tostring|ascii_downcase) | test("key|token|secret|password"))
  | getpath($p) as $v | select($v | test("^\\$\\{[A-Za-z_][A-Za-z0-9_]*\\}$") | not) | $p | map(tostring) | join(".")] | join(", ")' <<<"$AI")
[ -z "$LITERAL" ] || die "the ai section holds literal credentials at: $LITERAL (use \${VAR} references)"

# The variables the AI section references, plus any --key.
# (A read loop and the ${A[@]+...} form: bash 3.2, as on a Mac, has no
# mapfile and treats an empty array as unset.)
VARS=()
while IFS= read -r v; do VARS+=("$v"); done < <({ grep -oE '\$\{[A-Za-z_][A-Za-z0-9_]*\}' <<<"$AI" | tr -d '${}'; printf '%s\n' ${KEYS[@]+"${KEYS[@]}"}; } | grep . | sort -u)

umask 077
mkdir -p "$DIR"/{bin,data,workspace,logs}
chmod 700 "$DIR"

echo "Building conduit from $REPO ($(git -C "$REPO" rev-parse --abbrev-ref HEAD 2>/dev/null || echo '?'))"
(cd "$REPO" && go build -o "$DIR/bin/conduit" ./cmd/gateway)
chmod 755 "$DIR/bin" "$DIR/bin/conduit"
cp "$REPO"/configs/workspace-templates/*.md "$DIR/workspace/"

# .secrets: only the referenced variables, last value wins, never printed.
: > "$DIR/.secrets"
MISSING=()
for v in ${VARS[@]+"${VARS[@]}"}; do
  line=""
  for f in ${SECRETS[@]+"${SECRETS[@]}"}; do
    [ -r "$f" ] || die "cannot read $f"
    l=$(grep -E "^(export[[:space:]]+)?$v=" "$f" | tail -n 1 || true)
    [ -n "$l" ] && line="${l#export }"
  done
  if [ -n "$line" ]; then printf '%s\n' "$line" >> "$DIR/.secrets"; else MISSING+=("$v"); fi
done

PLUGIN_JSON=$(printf '%s\n' ${PLUGINS[@]+"${PLUGINS[@]}"} | jq -s 'map(select(. != null))') || die "a --plugin-entry is not JSON"

jq -n --arg S "$DIR" --argjson port "$PORT" --argjson ai "$AI" --arg tz "$TZ_CFG" \
  --arg tools "$TOOLS" --argjson plugins "$PLUGIN_JSON" '
  {
    port: $port,
    data_dir: ($S + "/data"),
    secrets_file: ($S + "/.secrets"),
    database: {path: ($S + "/data/gateway.db")},
    ai: $ai,
    agent: {name: "Sandbox", personality: "conduit"},
    workspace: {context_dir: ($S + "/workspace")},
    tools: {
      enabled_tools: ($tools | split(",") | map(select(. != ""))),
      max_tool_chains: 25,
      sandbox: {workspace_dir: ($S + "/workspace"), allowed_paths: [($S + "/workspace")]}
    },
    channels: [],
    surface: {enabled: true},
    skills: {enabled: false}, brain: {enabled: false}, vector: {enabled: false},
    search: {enabled: true}, mqtt: {enabled: false}, home: {enabled: false},
    cameras: {enabled: false}, tailnet: {enabled: false}, ssh: {enabled: false},
    tls: {enabled: false},
    plugins: {entries: $plugins}
  } + (if $tz != "" then {timezone: $tz} else {} end)' > "$DIR/config.json"

# sb: this install's conduit. Clears every variable that could point the
# binary at another install, and always names this pidfile, so ./sb stop or
# ./sb restart can only ever signal this sandbox.
cat > "$DIR/sb" <<EOF
#!/bin/sh
# Run this sandbox's conduit: its own config, data dir and pidfile; never another install's.
S='$DIR'
cd "\$S" || exit 1
exec env -u CONDUIT_CONFIG -u CONDUIT_HOME -u CONDUIT_WORKSPACE -u CONDUIT_DB_PATH \\
  -u CONDUIT_ENV_FILE -u CONDUIT_MCP_TOKEN -u CONDUIT_TOKEN_SECRET -u CONDUIT_RECALL_EVENTS \\
  -u RUNTIME_DIRECTORY \\
  CONDUIT_DATA_DIR="\$S/data" \\
  "\$S/bin/conduit" --config "\$S/config.json" --pidfile "\$S/data/conduit.pid" "\$@"
EOF
cat > "$DIR/ask" <<EOF
#!/bin/sh
# One chat turn through /api/test/message: ./ask "message" [user_id]
S='$DIR'
jq -n --arg m "\$1" --arg u "\${2:-sandbox-test}" '{message:\$m,user_id:\$u}' |
curl -s -m 600 -H "Authorization: Bearer \$(cat "\$S/data/owner.token")" -H 'Content-Type: application/json' \\
  --data-binary @- http://127.0.0.1:$PORT/api/test/message
EOF
cat > "$DIR/start" <<EOF
#!/bin/sh
# Start this sandbox's gateway in the background and wait for /health.
S='$DIR'
if [ -f "\$S/data/conduit.pid" ] && kill -0 "\$(cat "\$S/data/conduit.pid")" 2>/dev/null; then
  echo "already running (pid \$(cat "\$S/data/conduit.pid"))"; exit 0
fi
nohup "\$S/sb" server >> "\$S/logs/server.log" 2>&1 &
for i in \$(seq 1 30); do
  curl -sf http://127.0.0.1:$PORT/health >/dev/null && { echo "up on port $PORT (pid \$(cat "\$S/data/conduit.pid"))"; exit 0; }
  sleep 1
done
echo "did not answer within 30 s; see \$S/logs/server.log" >&2; exit 1
EOF
cat > "$DIR/stop" <<EOF
#!/bin/sh
# Stop this sandbox's gateway, by its own pidfile only.
S='$DIR'
[ -f "\$S/data/conduit.pid" ] || { echo "not running"; exit 0; }
kill "\$(cat "\$S/data/conduit.pid")" && for i in \$(seq 1 20); do [ -f "\$S/data/conduit.pid" ] || exit 0; sleep 1; done
EOF
chmod 700 "$DIR/sb" "$DIR/ask" "$DIR/start" "$DIR/stop"

cat > "$DIR/README.md" <<EOF
# Conduit sandbox

Made by scripts/sandbox/new-sandbox.sh from $REPO on $(date -u +%Y-%m-%d).
Its own port ($PORT), config, data directory, pidfile, token secret and
workspace; channels, MQTT, home, cameras, tailnet, SSH and TLS are off.
See docs/sandbox.md in the Conduit repo.

- ./start / ./stop     start (logs/server.log) or stop this gateway
- ./sb <args>          conduit against this install (./sb plugins list, ./sb config accept)
- ./ask "message" [id] one chat turn via /api/test/message (owner token in data/owner.token)
- bin/conduit          rebuild: go build -o $DIR/bin/conduit ./cmd/gateway, then ./stop; ./start

After editing config.json: ./sb config accept --yes, then restart.
EOF

"$DIR/sb" config accept --yes >/dev/null
"$DIR/sb" token create --client-name sandbox-test --role owner --expires-in "${TOKEN_DAYS}d" 2>&1 |
  grep -oE 'conduit_v1_[A-Za-z0-9_.-]+' | head -n 1 > "$DIR/data/owner.token"
[ -s "$DIR/data/owner.token" ] || die "could not create the owner token (run ./sb token create by hand)"

echo "Sandbox ready in $DIR (port $PORT)."
[ ${#VARS[@]} -eq 0 ] || echo "Copied into .secrets: $(( ${#VARS[@]} - ${#MISSING[@]} )) of ${#VARS[@]} referenced variables."
[ ${#MISSING[@]} -eq 0 ] || echo "Not found in the --secrets files (add them to $DIR/.secrets): ${MISSING[*]}"
echo "Start it with $DIR/start, then try: $DIR/ask 'hello'"
