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

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
fetch() { curl -fsSL --retry 3 -o "$2" "$1"; }

if [ "$VERSION" = latest ] && [ -z "$BINARY" ]; then
  VERSION=$(curl -fsSL "https://api.github.com/repos/$REPO/releases/latest" | sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p')
fi
if [ -z "$RUNGVX_VERSION" ]; then
  if [ -n "$BINARY" ]; then
    RUNGVX_VERSION=$(curl -fsSL "https://raw.githubusercontent.com/$REPO/main/RUNGVX_VERSION")
  else
    RUNGVX_VERSION=$(curl -fsSL "https://raw.githubusercontent.com/$REPO/$VERSION/RUNGVX_VERSION")
  fi
fi

echo "Installing rungvx $RUNGVX_VERSION"
A="rungvx-${RUNGVX_VERSION}-linux-${ARCH}.tar.gz"
fetch "https://github.com/gfire-sigs/gvx/releases/download/${RUNGVX_VERSION}/${A}" "$TMP/$A"
fetch "https://github.com/gfire-sigs/gvx/releases/download/${RUNGVX_VERSION}/SHA256SUMS" "$TMP/RUNGVX_SUMS"
(cd "$TMP" && grep " ${A}\$" RUNGVX_SUMS | sha256sum -c -)
tar -xzf "$TMP/$A" -C "$TMP"
install -m 0755 "$TMP/rungvx-${RUNGVX_VERSION}-linux-${ARCH}/rungvx" "$PREFIX/rungvx"

if [ -n "$BINARY" ]; then
  echo "Installing gvx-actions-runner from $BINARY"
  install -m 0755 "$BINARY" "$PREFIX/gvx-actions-runner"
else
  echo "Installing gvx-actions-runner $VERSION"
  B="gvx-actions-runner-${VERSION}-linux-${ARCH}.tar.gz"
  fetch "https://github.com/$REPO/releases/download/${VERSION}/${B}" "$TMP/$B"
  fetch "https://github.com/$REPO/releases/download/${VERSION}/SHA256SUMS" "$TMP/SUMS"
  (cd "$TMP" && grep " ${B}\$" SUMS | sha256sum -c -)
  tar -xzf "$TMP/$B" -C "$TMP"
  install -m 0755 "$TMP/gvx-actions-runner" "$PREFIX/gvx-actions-runner"
  fetch "https://raw.githubusercontent.com/$REPO/${VERSION}/deploy/systemd/gvx-actions-runner@.service" "$TMP/unit"
  fetch "https://raw.githubusercontent.com/$REPO/${VERSION}/deploy/systemd/example.env" "$TMP/example.env"
fi

UNIT_SRC=$TMP/unit
ENV_SRC=$TMP/example.env
HERE=$(cd "$(dirname "$0")" 2>/dev/null && pwd) || HERE=
if [ -n "$BINARY" ] && [ -f "$HERE/../deploy/systemd/gvx-actions-runner@.service" ]; then
  UNIT_SRC=$HERE/../deploy/systemd/gvx-actions-runner@.service
  ENV_SRC=$HERE/../deploy/systemd/example.env
elif [ -n "$BINARY" ]; then
  fetch "https://raw.githubusercontent.com/$REPO/main/deploy/systemd/gvx-actions-runner@.service" "$UNIT_SRC"
  fetch "https://raw.githubusercontent.com/$REPO/main/deploy/systemd/example.env" "$ENV_SRC"
fi

id gvx-runner >/dev/null 2>&1 || useradd --system --no-create-home --home-dir /var/cache/gvx-actions-runner --shell /usr/sbin/nologin gvx-runner
install -d -m 0755 /etc/gvx-actions-runner
[ -f /etc/gvx-actions-runner/example.env ] || install -m 0600 "$ENV_SRC" /etc/gvx-actions-runner/example.env
install -m 0644 "$UNIT_SRC" /etc/systemd/system/gvx-actions-runner@.service
systemctl daemon-reload

"$PREFIX/rungvx" version | head -1
"$PREFIX/gvx-actions-runner" version
cat <<MSG

Installed. Next steps:
  cp /etc/gvx-actions-runner/example.env /etc/gvx-actions-runner/NAME.env
  \$EDITOR /etc/gvx-actions-runner/NAME.env
  systemctl enable --now gvx-actions-runner@NAME
  journalctl -fu gvx-actions-runner@NAME
MSG
