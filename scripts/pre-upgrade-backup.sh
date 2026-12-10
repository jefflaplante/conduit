#!/usr/bin/env bash
#
# scripts/pre-upgrade-backup.sh
#
# Cold backup of a Conduit deployment before upgrading the binary.
# Stops the service, copies state + the current binary, verifies the copy,
# and leaves the service STOPPED (pass --restart to start it again).
#
# The copy does not depend on any Conduit code. Gateway DB migrations are
# forward-only, so this copy plus the old binary is the rollback path.
#
# Usage:
#   scripts/pre-upgrade-backup.sh              # back up, leave stopped
#   scripts/pre-upgrade-backup.sh --restart    # back up, start old build again
#   scripts/pre-upgrade-backup.sh --dry-run    # show what would happen
#
# Everything below can be overridden from the environment, e.g.
#   STATE_DIR=/etc/conduit SYSTEMCTL="systemctl --user" scripts/pre-upgrade-backup.sh
#
# See BACKUPS.md.

set -euo pipefail

# ---- settings (override via environment) -----------------------------------
SERVICE="${SERVICE:-conduit}"                  # systemd unit name
SYSTEMCTL="${SYSTEMCTL:-sudo systemctl}"       # or: "systemctl --user"
STATE_DIR="${STATE_DIR:-$HOME/ocgo}"           # directory with config, secrets, databases
DATA_DIR="${DATA_DIR:-${CONDUIT_DATA_DIR:-$HOME/.conduit}}"   # data directory
CONFIG="${CONFIG:-$STATE_DIR/config.json}"
CONDUIT_BIN="${CONDUIT_BIN:-$(command -v conduit || true)}"
WORKSPACE_DIR="${WORKSPACE_DIR:-}"             # default: workspace.context_dir from CONFIG
BACKUP_ROOT="${BACKUP_ROOT:-$HOME}"            # where the backup directory goes
STOP_TIMEOUT="${STOP_TIMEOUT:-60}"             # seconds to wait for a clean stop
# -----------------------------------------------------------------------------

RESTART=0
DRY_RUN=0
for arg in "$@"; do
  case "$arg" in
    --restart) RESTART=1 ;;
    --dry-run) DRY_RUN=1 ;;
    -h|--help) sed -n '2,20p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "unknown argument: $arg" >&2; exit 2 ;;
  esac
done

say()  { printf '==> %s\n' "$*"; }
warn() { printf 'WARNING: %s\n' "$*" >&2; }
die()  { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
run()  { if (( DRY_RUN )); then printf '    [dry-run] %s\n' "$*"; else "$@"; fi; }

# Resolve a path without requiring it to exist beyond its parent.
abspath() { ( cd "$(dirname "$1")" 2>/dev/null && printf '%s/%s\n' "$(pwd -P)" "$(basename "$1")" ); }

# ---- preflight --------------------------------------------------------------
command -v sqlite3 >/dev/null || die "sqlite3 is required for the integrity check"
[[ -d "$STATE_DIR" ]] || die "STATE_DIR not found: $STATE_DIR"
[[ -d "$DATA_DIR" ]] || warn "DATA_DIR not found, skipping: $DATA_DIR"
[[ -n "$CONDUIT_BIN" && -x "$CONDUIT_BIN" ]] \
  || die "conduit binary not found; set CONDUIT_BIN=/path/to/conduit"

# Workspace: explicit override wins; otherwise try to read it from the config.
# A relative path is resolved against the config's directory.
if [[ -z "$WORKSPACE_DIR" && -f "$CONFIG" ]] && command -v jq >/dev/null; then
  # Same rule as `conduit backup create`: workspace.context_dir, relative to
  # the config's directory, "./workspace" when unset.
  ws="$(jq -r '.workspace.context_dir // empty' "$CONFIG" 2>/dev/null || true)"
  ws="${ws:-./workspace}"
  ws="${ws/#\~/$HOME}"
  [[ "$ws" = /* ]] || ws="$(dirname "$CONFIG")/$ws"
  WORKSPACE_DIR="$ws"
fi
COPY_WORKSPACE=0
if [[ -n "$WORKSPACE_DIR" && -d "$WORKSPACE_DIR" ]]; then
  ws_abs="$(abspath "$WORKSPACE_DIR")"
  state_abs="$(abspath "$STATE_DIR")"
  data_abs="$( [[ -d "$DATA_DIR" ]] && abspath "$DATA_DIR" || echo /nonexistent )"
  case "$ws_abs/" in
    "$state_abs"/*|"$data_abs"/*) ;;            # already covered by another copy
    *) COPY_WORKSPACE=1 ;;
  esac
elif [[ -n "$WORKSPACE_DIR" ]]; then
  warn "workspace path does not exist, skipping: $WORKSPACE_DIR (set WORKSPACE_DIR if that is wrong)"
else
  warn "could not determine the workspace path (jq not installed, or no config file)."
  warn "if it lives outside $STATE_DIR, re-run with WORKSPACE_DIR=/path"
fi

DEST="$BACKUP_ROOT/conduit-pre-upgrade-$(date +%Y%m%d-%H%M%S)"
[[ ! -e "$DEST" ]] || die "destination already exists: $DEST"

# The destination must not be inside anything we copy.
dest_abs="$(abspath "$DEST")"
for src in "$STATE_DIR" "$DATA_DIR" ${WORKSPACE_DIR:+"$WORKSPACE_DIR"}; do
  [[ -d "$src" ]] || continue
  case "$dest_abs/" in "$(abspath "$src")"/*) die "BACKUP_ROOT is inside $src; pick another";; esac
done

# Free space: need the sum of the sources plus 10 %.
need_kb=0
for src in "$STATE_DIR" "$DATA_DIR" $( (( COPY_WORKSPACE )) && echo "$WORKSPACE_DIR" ); do
  [[ -d "$src" ]] && need_kb=$(( need_kb + $(du -sk "$src" | cut -f1) ))
done
need_kb=$(( need_kb + need_kb / 10 ))
free_kb="$(df -Pk "$BACKUP_ROOT" | awk 'NR==2 {print $4}')"
(( free_kb > need_kb )) \
  || die "not enough free space in $BACKUP_ROOT: need ~$(( need_kb / 1024 )) MiB, have $(( free_kb / 1024 )) MiB"

say "Plan"
echo "    service:     $SERVICE  (via: $SYSTEMCTL)"
echo "    state:       $STATE_DIR"
[[ -d "$DATA_DIR" ]] && echo "    data dir:    $DATA_DIR"
(( COPY_WORKSPACE )) && echo "    workspace:   $WORKSPACE_DIR"
echo "    binary:      $CONDUIT_BIN"
echo "    destination: $DEST  (~$(( need_kb / 1024 )) MiB needed)"
echo "    after:       $( (( RESTART )) && echo 'restart the service' || echo 'leave the service stopped' )"

# ---- stop -------------------------------------------------------------------
say "Stopping $SERVICE"
# shellcheck disable=SC2086  # SYSTEMCTL is intentionally word-split
run $SYSTEMCTL stop "$SERVICE"

if (( ! DRY_RUN )); then
  # Wait until no process is running the binary we are about to back up.
  deadline=$(( SECONDS + STOP_TIMEOUT ))
  while pgrep -f -- "^$CONDUIT_BIN( |\$)" >/dev/null 2>&1 || pgrep -x "$(basename "$CONDUIT_BIN")" >/dev/null 2>&1; do
    (( SECONDS < deadline )) || die "a conduit process is still running after ${STOP_TIMEOUT}s; not copying live databases. Check: pgrep -a conduit"
    sleep 1
  done
fi

restart_on_exit() {
  rc=$?
  if (( RESTART && ! DRY_RUN )); then
    say "Starting $SERVICE again"
    # shellcheck disable=SC2086
    $SYSTEMCTL start "$SERVICE" || warn "could not start $SERVICE"
  elif (( rc != 0 && ! DRY_RUN )); then
    warn "backup FAILED and $SERVICE is stopped. Start it with: $SYSTEMCTL start $SERVICE"
  fi
  exit "$rc"
}
trap restart_on_exit EXIT

# ---- copy -------------------------------------------------------------------
say "Copying"
run mkdir -m 700 "$DEST"
run cp -a "$STATE_DIR" "$DEST/state"
if [[ -d "$DATA_DIR" ]]; then run cp -a "$DATA_DIR" "$DEST/dot-conduit"; fi
if (( COPY_WORKSPACE )); then run cp -a "$WORKSPACE_DIR" "$DEST/workspace"; fi
run cp -a "$CONDUIT_BIN" "$DEST/conduit.old"

if (( DRY_RUN )); then
  say "Dry run complete; nothing was stopped or copied."
  exit 0
fi

"$DEST/conduit.old" version > "$DEST/VERSION.txt" 2>&1 || warn "could not record the old version"

# ---- verify -----------------------------------------------------------------
say "Verifying SQLite databases in the copy"
bad=0
count=0
while IFS= read -r -d '' db; do
  # Only real SQLite files (skip maintenance backups named *.db.backup.* etc.).
  head -c 15 "$db" 2>/dev/null | grep -q '^SQLite format 3' || continue
  count=$(( count + 1 ))
  # "|| true": a damaged file makes sqlite3 exit non-zero; report it below
  # instead of letting set -e end the script without saying which file.
  result="$(sqlite3 -readonly "$db" 'PRAGMA integrity_check;' 2>&1 | head -n 5 || true)"
  if [[ "$result" == "ok" ]]; then
    printf '    ok    %s\n' "${db#"$DEST"/}"
  else
    printf '    FAIL  %s\n          %s\n' "${db#"$DEST"/}" "$result"
    bad=$(( bad + 1 ))
  fi
done < <(find "$DEST" -type f -name '*.db' -print0)

(( count > 0 )) || die "no SQLite databases found in the copy; check STATE_DIR/DATA_DIR"
(( bad == 0 ))  || die "$bad database(s) failed the integrity check; do NOT upgrade on this backup"

say "Writing checksums"
( cd "$DEST" && find . -type f ! -name SHA256SUMS -print0 | sort -z | xargs -0 sha256sum > SHA256SUMS )

cat > "$DEST/ROLLBACK.txt" <<EOF
Conduit pre-upgrade backup, taken $(date -Is) on $(hostname)

Sources
  $STATE_DIR            -> state/
  $DATA_DIR            -> dot-conduit/
  ${WORKSPACE_DIR:-<not copied>}  -> workspace/ (only if it was outside the above)
  $CONDUIT_BIN         -> conduit.old   (see VERSION.txt)

Roll back (do not run the old binary against a database the new one migrated):
  $SYSTEMCTL stop $SERVICE
  mv "$STATE_DIR" "$STATE_DIR.failed-upgrade"
  mv "$DATA_DIR" "$DATA_DIR.failed-upgrade"
  cp -a "$DEST/state" "$STATE_DIR"
  cp -a "$DEST/dot-conduit" "$DATA_DIR"
  cp -a "$DEST/conduit.old" "$CONDUIT_BIN"      # may need sudo
  $SYSTEMCTL start $SERVICE

Verify this backup later:
  cd "$DEST" && sha256sum -c SHA256SUMS --quiet
EOF
chmod 600 "$DEST/ROLLBACK.txt" "$DEST/SHA256SUMS"

say "Backup complete: $DEST  ($(du -sh "$DEST" | cut -f1), $count database(s) ok)"
echo "    This directory contains secrets. It is mode 700; keep it that way."
if (( RESTART )); then
  echo "    The service will now be started again on the OLD build."
else
  echo "    $SERVICE is STOPPED. Build and deploy the new binary, then:"
  echo "        $SYSTEMCTL start $SERVICE && conduit version"
fi
