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

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
fetch() { curl -fsSL --retry 3 -o "$2" "$1"; }

if [ "$VERSION" = latest ] && [ -z "$BINARY" ]; then
  VERSION=$(curl -fsSL "https://api.github.com/repos/$REPO/releases/latest" | sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p')
fi
REF=$VERSION
[ -n "$BINARY" ] && REF=main
[ -n "$RUNGVX_VERSION" ] || RUNGVX_VERSION=$(curl -fsSL "https://raw.githubusercontent.com/$REPO/$REF/RUNGVX_VERSION")

mkdir -p "$PREFIX" "$CONFIG" "$LOGS" "$CACHE" "$HOME/Library/LaunchAgents"

echo "Installing rungvx $RUNGVX_VERSION"
A="rungvx-${RUNGVX_VERSION}-darwin-arm64.tar.gz"
fetch "https://github.com/gfire-sigs/gvx/releases/download/${RUNGVX_VERSION}/${A}" "$TMP/$A"
fetch "https://github.com/gfire-sigs/gvx/releases/download/${RUNGVX_VERSION}/SHA256SUMS" "$TMP/RUNGVX_SUMS"
(cd "$TMP" && grep " ${A}\$" RUNGVX_SUMS | shasum -a 256 -c -)
tar -xzf "$TMP/$A" -C "$TMP"
install -m 0755 "$TMP/rungvx-${RUNGVX_VERSION}-darwin-arm64/rungvx" "$PREFIX/rungvx"
xattr -d com.apple.quarantine "$PREFIX/rungvx" 2>/dev/null || true

if [ -n "$BINARY" ]; then
  echo "Installing gvx-actions-runner from $BINARY"
  install -m 0755 "$BINARY" "$PREFIX/gvx-actions-runner"
else
  echo "Installing gvx-actions-runner $VERSION"
  B="gvx-actions-runner-${VERSION}-darwin-arm64.tar.gz"
  fetch "https://github.com/$REPO/releases/download/${VERSION}/${B}" "$TMP/$B"
  fetch "https://github.com/$REPO/releases/download/${VERSION}/SHA256SUMS" "$TMP/SUMS"
  (cd "$TMP" && grep " ${B}\$" SUMS | shasum -a 256 -c -)
  tar -xzf "$TMP/$B" -C "$TMP"
  install -m 0755 "$TMP/gvx-actions-runner" "$PREFIX/gvx-actions-runner"
fi
xattr -d com.apple.quarantine "$PREFIX/gvx-actions-runner" 2>/dev/null || true

HERE=$(cd "$(dirname "$0")" 2>/dev/null && pwd) || HERE=
TEMPLATE=$HERE/../deploy/launchd/dev.gosuda.gvx-actions-runner.plist
if [ ! -f "$TEMPLATE" ]; then
  TEMPLATE=$TMP/template.plist
  fetch "https://raw.githubusercontent.com/$REPO/$REF/deploy/launchd/dev.gosuda.gvx-actions-runner.plist" "$TEMPLATE"
fi

ENV=$CONFIG/$NAME.env
if [ ! -f "$ENV" ]; then
  umask 077
  cat > "$ENV" <<ENVFILE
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
  umask 022
  echo "Wrote $ENV; set GVX_RUNNER_URL and credentials, then kickstart the agent."
fi

sed -e "s|@NAME@|$NAME|g" -e "s|@PREFIX@|$PREFIX|g" -e "s|@CONFIG@|$CONFIG|g" -e "s|@LOGS@|$LOGS|g" "$TEMPLATE" > "$PLIST"
plutil -lint "$PLIST" >/dev/null
launchctl bootout "$DOMAIN/$LABEL" 2>/dev/null || true
launchctl bootstrap "$DOMAIN" "$PLIST"

"$PREFIX/rungvx" version | head -1
"$PREFIX/gvx-actions-runner" version
cat <<MSG

Installed $LABEL ($DOMAIN).
  Config:  $ENV
  Logs:    tail -f $LOGS/$NAME.log
  Restart: launchctl kickstart -k $DOMAIN/$LABEL
  Remove:  sh install-macos.sh --name $NAME --uninstall
MSG
