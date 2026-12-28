#!/bin/sh
# Install gvx-actions-runner and rungvx as a launchd LaunchAgent on Apple Silicon macOS.
# Runs as the current user; no sudo is needed.
#
#   curl -fsSL https://raw.githubusercontent.com/gosuda/gvx-serverless-actions-runner/main/scripts/install-macos.sh | sh -s -- --name NAME [--version vX.Y.Z] [--binary PATH]
#
# Then edit ~/.config/gvx-actions-runner/NAME.env and run:
#   launchctl kickstart -k gui/$(id -u)/dev.gosuda.gvx-actions-runner.NAME
set -eu

REPO=gosuda/gvx-serverless-actions-runner
VERSION=latest
RUNGVX_VERSION=
BINARY=
NAME=
PREFIX=${GVX_PREFIX:-$HOME/.local/bin}
CONFIG=$HOME/.config/gvx-actions-runner
LOGS=$HOME/Library/Logs/gvx-actions-runner
CACHE=$HOME/Library/Caches/gvx-actions-runner

while [ $# -gt 0 ]; do
  case "$1" in
    --name) NAME=$2; shift 2 ;;
    --version) VERSION=$2; shift 2 ;;
    --rungvx-version) RUNGVX_VERSION=$2; shift 2 ;;
    --binary) BINARY=$2; shift 2 ;;
    --uninstall) UNINSTALL=1; shift ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
done

[ -n "$NAME" ] || { echo "--name is required (the instance and env file name)" >&2; exit 2; }
[ "$(uname -s)" = Darwin ] || { echo "macOS only" >&2; exit 1; }
[ "$(uname -m)" = arm64 ] || { echo "gvx needs Apple Silicon (arm64)" >&2; exit 1; }

LABEL=dev.gosuda.gvx-actions-runner.$NAME
PLIST=$HOME/Library/LaunchAgents/$LABEL.plist
DOMAIN=gui/$(id -u)
launchctl print "$DOMAIN" >/dev/null 2>&1 || DOMAIN=user/$(id -u)

if [ "${UNINSTALL:-}" = 1 ]; then
  launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true
  rm -f "$PLIST"
  echo "Removed $LABEL. Binaries in $PREFIX and $CONFIG/$NAME.env were kept."
  exit 0
fi

ENV_FILE=$CONFIG/$NAME.env

TMP=$(mktemp -d)
BIN_STAGE=
PLIST_STAGE=
rollback=0
starting=0
created_env=0
finish() {
  status=$?
  trap - EXIT
  trap '' HUP INT TERM
  service_failed=0
  files_failed=0
  if [ "$rollback" = 1 ]; then
    echo "Installation failed, restoring the previous installation" >&2
    if [ "$starting" = 1 ] && launchctl print "$DOMAIN/$LABEL" >/dev/null 2>&1; then
      launchctl bootout "$DOMAIN/$LABEL" || service_failed=1
    fi
    restore "$BIN_STAGE/rungvx" "$PREFIX/rungvx" || files_failed=1
    restore "$BIN_STAGE/gvx-actions-runner" "$PREFIX/gvx-actions-runner" || files_failed=1
    restore "$PLIST_STAGE/unit" "$PLIST" || files_failed=1
    if [ "$created_env" = 1 ]; then rm -f "$ENV_FILE" || files_failed=1; fi
    if [ "$files_failed" = 0 ] && [ "$running" = 1 ]; then
      if ! launchctl print "$DOMAIN/$LABEL" >/dev/null 2>&1; then
        launchctl bootstrap "$DOMAIN" "$PLIST" || service_failed=1
      fi
      wait_for_agent || service_failed=1
    fi
  fi
  if [ "$files_failed" = 1 ]; then
    echo "File rollback incomplete. Automatic restart skipped. Perform manual recovery before starting the agent." >&2
  else
    rm -rf "$BIN_STAGE" "$PLIST_STAGE"
    if [ "$service_failed" = 1 ]; then
      echo "Files restored, but the previous launchd agent state could not be restored" >&2
    fi
  fi
  rm -rf "$TMP"
  exit "$status"
}
trap finish EXIT
trap 'exit 1' HUP INT TERM

# These scripts are also piped directly to sh. Keep the download and file
# staging helpers self-contained in each installer.
fetch() { curl -fsSL --retry 3 -o "$2" "$1"; }

fetch_binary() {
  fetch "$1/$2" "$TMP/archive"
  fetch "$1/SHA256SUMS" "$TMP/sums"
  expected=$(awk -v file="$2" '$2 == file || $2 == "*" file {print tolower($1)}' "$TMP/sums")
  actual=$(shasum -a 256 < "$TMP/archive")
  [ "$expected" = "${actual%% *}" ] || { echo "Checksum mismatch for $2" >&2; exit 1; }

  # Accept exactly one copy of the release member. Stream only its bytes to
  # our own filename so an archive cannot create links or overwrite other files.
  tar -tzf "$TMP/archive" > "$TMP/paths"
  member=$(awk -v file="$3" '
    /^\// || /(^|\/)\.\.(\/|$)/ || /\\/ { bad = 1 }
    $0 == file || $0 == "./" file { name = $0; count++ }
    END { if (bad || count != 1) exit 1; print name }
  ' "$TMP/paths") || { echo "Invalid archive paths in $2" >&2; exit 1; }
  tar -xOzf "$TMP/archive" "$member" > "$4"
  [ -s "$4" ] || { echo "Empty binary in $2" >&2; exit 1; }
}

# stage MODE SOURCE STAGED DESTINATION
# Keep the pending file and backup on the same filesystem as the destination.
stage() {
  install -m "$1" "$2" "$3"
  if [ -e "$4" ] || [ -L "$4" ]; then
    [ -f "$4" ] || { echo "Not a regular file: $4" >&2; exit 1; }
    cp -pP "$4" "$3.old"
  fi
}

restore() {
  [ ! -e "$1" ] || return 0  # The rename never happened.
  if [ -e "$1.old" ] || [ -L "$1.old" ]; then
    if ! mv -f "$1.old" "$2"; then
      echo "Cannot restore $2. Backup kept at $1.old" >&2
      return 1
    fi
  else
    rm -f "$2"
  fi
}

if [ "$VERSION" = latest ] && [ -z "$BINARY" ]; then
  VERSION=$(curl -fsSL "https://api.github.com/repos/$REPO/releases/latest" | sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p')
fi
REF=$VERSION
[ -n "$BINARY" ] && REF=main
[ -n "$RUNGVX_VERSION" ] || RUNGVX_VERSION=$(curl -fsSL "https://raw.githubusercontent.com/$REPO/$REF/RUNGVX_VERSION")
for tag in "$REF" "$RUNGVX_VERSION"; do
  case "$tag" in ''|*[!a-zA-Z0-9._+-]*) echo "Invalid release tag" >&2; exit 1 ;; esac
done

echo "Preparing rungvx $RUNGVX_VERSION"
asset=rungvx-$RUNGVX_VERSION-darwin-arm64
fetch_binary "https://github.com/gfire-sigs/gvx/releases/download/$RUNGVX_VERSION" \
  "$asset.tar.gz" "$asset/rungvx" "$TMP/rungvx"
if [ -n "$BINARY" ]; then
  if [ ! -f "$BINARY" ] || [ ! -s "$BINARY" ]; then
    echo "Invalid binary: $BINARY" >&2
    exit 1
  fi
else
  echo "Preparing gvx-actions-runner $VERSION"
  BINARY=$TMP/gvx-actions-runner
  fetch_binary "https://github.com/$REPO/releases/download/$VERSION" \
    "gvx-actions-runner-$VERSION-darwin-arm64.tar.gz" gvx-actions-runner "$BINARY"
fi

HERE=$(cd "$(dirname "$0")" 2>/dev/null && pwd) || HERE=
TEMPLATE=$HERE/../deploy/launchd/dev.gosuda.gvx-actions-runner.plist
if [ ! -f "$TEMPLATE" ]; then
  TEMPLATE=$TMP/template.plist
  fetch "https://raw.githubusercontent.com/$REPO/$REF/deploy/launchd/dev.gosuda.gvx-actions-runner.plist" "$TEMPLATE"
fi

PLIST_SRC=$TMP/agent.plist
sed -e "s|@NAME@|$NAME|g" -e "s|@PREFIX@|$PREFIX|g" -e "s|@CONFIG@|$CONFIG|g" -e "s|@LOGS@|$LOGS|g" "$TEMPLATE" > "$PLIST_SRC"
plutil -lint "$PLIST_SRC" >/dev/null
ENV_SRC=$TMP/example.env
cat > "$ENV_SRC" <<ENVFILE
# Every flag has a GVX_RUNNER_<FLAG> variable; run gvx-actions-runner -h for the list.
GVX_RUNNER_URL=https://github.com/OWNER/REPO
GVX_RUNNER_NAME=$NAME
GVX_RUNNER_TOKEN=
GVX_RUNNER_MIN_RUNNERS=0
GVX_RUNNER_MAX_RUNNERS=2
GVX_RUNNER_RUNNER_MEMORY=4g
GVX_RUNNER_RUNNER_CPUS=2
GVX_RUNNER_WORK_DISK_SIZE=20g
GVX_RUNNER_CACHE_DIR=$CACHE
GVX_RUNNER_HEALTH_ADDR=127.0.0.1:9469
ENVFILE

mkdir -p "$PREFIX" "$CONFIG" "$LOGS" "$CACHE" "$HOME/Library/LaunchAgents"
BIN_STAGE=$(mktemp -d "$PREFIX/.gvx-install.XXXXXX")
PLIST_STAGE=$(mktemp -d "${PLIST%/*}/.gvx-install.XXXXXX")
stage 0755 "$TMP/rungvx" "$BIN_STAGE/rungvx" "$PREFIX/rungvx"
stage 0755 "$BINARY" "$BIN_STAGE/gvx-actions-runner" "$PREFIX/gvx-actions-runner"
stage 0644 "$PLIST_SRC" "$PLIST_STAGE/unit" "$PLIST"
xattr -d com.apple.quarantine "$BIN_STAGE/rungvx" 2>/dev/null || true
xattr -d com.apple.quarantine "$BIN_STAGE/gvx-actions-runner" 2>/dev/null || true
"$BIN_STAGE/rungvx" version > "$TMP/version"
head -1 "$TMP/version"
"$BIN_STAGE/gvx-actions-runner" version

agent_running() {
  grep -q '^[[:space:]]*state = running[[:space:]]*$' "$TMP/state"
}

# A successful bootstrap only means the job was registered. Give launchd
# time to spawn a previously running agent on both upgrade and rollback.
wait_for_agent() {
  remaining=10
  while :; do
    if launchctl print "$DOMAIN/$LABEL" > "$TMP/state" 2>/dev/null; then
      if agent_running; then return 0; fi
      if grep -q '^[[:space:]]*last exit code = [1-9]' "$TMP/state"; then break; fi
    fi
    [ "$remaining" -gt 0 ] || break
    remaining=$((remaining - 1))
    sleep 1 || return 1
  done
  echo "$LABEL failed to reach the running state" >&2
  return 1
}

# A new agent is loaded immediately. Leave an intentionally stopped or
# unloaded agent alone on update, including when a file replacement fails.
running=0
load=0
if launchctl print "$DOMAIN/$LABEL" > "$TMP/state" 2>/dev/null; then
  [ -f "$PLIST" ] || { echo "Missing plist for loaded agent $LABEL" >&2; exit 1; }
  if agent_running; then running=1; load=1; fi
elif [ ! -f "$PLIST" ]; then
  load=1
fi

rollback=1
if [ "$running" = 1 ]; then launchctl bootout "$DOMAIN/$LABEL"; fi
mv -f "$BIN_STAGE/rungvx" "$PREFIX/rungvx"
mv -f "$BIN_STAGE/gvx-actions-runner" "$PREFIX/gvx-actions-runner"
mv -f "$PLIST_STAGE/unit" "$PLIST"
if [ ! -e "$ENV_FILE" ] && [ ! -L "$ENV_FILE" ]; then
  created_env=1
  install -m 0600 "$ENV_SRC" "$ENV_FILE"
fi
if [ "$load" = 1 ]; then
  starting=1
  launchctl bootstrap "$DOMAIN" "$PLIST"
  if [ "$running" = 1 ]; then
    wait_for_agent
  else
    # A fresh install still needs credentials before it can run.
    launchctl print "$DOMAIN/$LABEL" >/dev/null
  fi
fi
rollback=0

cat <<MSG

Installed $LABEL ($DOMAIN).
  Config:  $ENV_FILE
  Logs:    tail -f $LOGS/$NAME.log
  Restart: launchctl kickstart -k $DOMAIN/$LABEL
  Remove:  sh install-macos.sh --name $NAME --uninstall
MSG
