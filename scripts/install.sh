#!/bin/sh
# Install gvx-actions-runner and rungvx as a systemd service.
#
#   curl -fsSL https://raw.githubusercontent.com/gosuda/gvx-serverless-actions-runner/main/scripts/install.sh | sudo sh -s -- [--version vX.Y.Z] [--rungvx-version vX] [--binary PATH]
#
# Then edit /etc/gvx-actions-runner/NAME.env and run:
#   systemctl enable --now gvx-actions-runner@NAME
set -eu

REPO=gosuda/gvx-serverless-actions-runner
VERSION=latest
RUNGVX_VERSION=
BINARY=
PREFIX=/usr/local/bin

while [ $# -gt 0 ]; do
  case "$1" in
    --version) VERSION=$2; shift 2 ;;
    --rungvx-version) RUNGVX_VERSION=$2; shift 2 ;;
    --binary) BINARY=$2; shift 2 ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
done

[ "$(id -u)" -eq 0 ] || { echo "run as root" >&2; exit 1; }
[ "$(uname -s)" = Linux ] || { echo "Linux only" >&2; exit 1; }
case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) echo "unsupported architecture: $(uname -m)" >&2; exit 1 ;;
esac

UNIT=/etc/systemd/system/gvx-actions-runner@.service
ENV_FILE=/etc/gvx-actions-runner/example.env

# The two binaries and template are shared by all instances. Only cycle
# instances that were active before this install, including on rollback.
instances() {
  result=0
  while read -r unit _; do
    case "$unit" in
      gvx-actions-runner@?*.service)
        systemctl "$@" "$unit" || result=1 ;;
    esac
  done < "$TMP/active"
  return "$result"
}

start_instances() {
  instances start || return 1
  # An earlier instance can exit while a later one is starting.
  instances is-active --quiet
}

TMP=$(mktemp -d)
BIN_STAGE=
UNIT_STAGE=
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
    if [ "$starting" = 1 ]; then instances stop || service_failed=1; fi
    restore "$BIN_STAGE/rungvx" "$PREFIX/rungvx" || files_failed=1
    restore "$BIN_STAGE/gvx-actions-runner" "$PREFIX/gvx-actions-runner" || files_failed=1
    restore "$UNIT_STAGE/unit" "$UNIT" || files_failed=1
    if [ "$created_env" = 1 ]; then rm -f "$ENV_FILE" || files_failed=1; fi
    if [ "$files_failed" = 0 ]; then
      systemctl daemon-reload || service_failed=1
      start_instances || service_failed=1
    fi
  fi
  if [ "$files_failed" = 1 ]; then
    echo "File rollback incomplete. Automatic restart skipped. Perform manual recovery before starting the service." >&2
  else
    rm -rf "$BIN_STAGE" "$UNIT_STAGE"
    if [ "$service_failed" = 1 ]; then
      echo "Files restored, but the previous systemd service state could not be restored" >&2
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
  actual=$(sha256sum < "$TMP/archive")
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
asset=rungvx-$RUNGVX_VERSION-linux-$ARCH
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
    "gvx-actions-runner-$VERSION-linux-$ARCH.tar.gz" gvx-actions-runner "$BINARY"
fi

HERE=$(cd "$(dirname "$0")" 2>/dev/null && pwd) || HERE=
if [ "$REF" = main ] && [ -f "$HERE/../deploy/systemd/gvx-actions-runner@.service" ]; then
  UNIT_SRC=$HERE/../deploy/systemd/gvx-actions-runner@.service
  ENV_SRC=$HERE/../deploy/systemd/example.env
else
  UNIT_SRC=$TMP/unit
  ENV_SRC=$TMP/example.env
  fetch "https://raw.githubusercontent.com/$REPO/$REF/deploy/systemd/gvx-actions-runner@.service" "$UNIT_SRC"
  fetch "https://raw.githubusercontent.com/$REPO/$REF/deploy/systemd/example.env" "$ENV_SRC"
fi
if ! grep -q '^\[Service\]' "$UNIT_SRC" || ! grep -q '^ExecStart=' "$UNIT_SRC" || [ ! -s "$ENV_SRC" ]; then
  echo "Invalid systemd configuration" >&2
  exit 1
fi

mkdir -p "$PREFIX"
BIN_STAGE=$(mktemp -d "$PREFIX/.gvx-install.XXXXXX")
UNIT_STAGE=$(mktemp -d "${UNIT%/*}/.gvx-install.XXXXXX")
stage 0755 "$TMP/rungvx" "$BIN_STAGE/rungvx" "$PREFIX/rungvx"
stage 0755 "$BINARY" "$BIN_STAGE/gvx-actions-runner" "$PREFIX/gvx-actions-runner"
stage 0644 "$UNIT_SRC" "$UNIT_STAGE/unit" "$UNIT"
"$BIN_STAGE/rungvx" version > "$TMP/version"
head -1 "$TMP/version"
"$BIN_STAGE/gvx-actions-runner" version

systemctl list-units --plain --no-legend --no-pager --state=active 'gvx-actions-runner@*.service' > "$TMP/active"
id gvx-runner >/dev/null 2>&1 || useradd --system --no-create-home --home-dir /var/cache/gvx-actions-runner --shell /usr/sbin/nologin gvx-runner
install -d -m 0755 /etc/gvx-actions-runner
rollback=1
instances stop
mv -f "$BIN_STAGE/rungvx" "$PREFIX/rungvx"
mv -f "$BIN_STAGE/gvx-actions-runner" "$PREFIX/gvx-actions-runner"
mv -f "$UNIT_STAGE/unit" "$UNIT"
if [ ! -e "$ENV_FILE" ] && [ ! -L "$ENV_FILE" ]; then
  created_env=1
  install -m 0600 "$ENV_SRC" "$ENV_FILE"
fi
systemctl daemon-reload
starting=1
start_instances
rollback=0

cat <<MSG

Installed. Next steps:
  cp /etc/gvx-actions-runner/example.env /etc/gvx-actions-runner/NAME.env
  \$EDITOR /etc/gvx-actions-runner/NAME.env
  systemctl enable --now gvx-actions-runner@NAME
  journalctl -fu gvx-actions-runner@NAME
MSG
