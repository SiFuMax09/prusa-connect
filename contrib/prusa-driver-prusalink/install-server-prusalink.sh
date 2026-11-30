#!/usr/bin/env bash
# Downloads the latest automated build of server-prusalink (prusa3d/
# prusa-connect's main, kept in sync with upstream daily, plus the
# prusalink/prusalink-push connector) from the "prusalink-latest" GitHub
# release and installs it over the running prusa-connect binary. The release
# moves every time main is rebuilt (see .github/workflows/build-prusalink.yml
# and sync-upstream.yml), so running this again later picks up whatever is
# newest. Run as root on the server.
#
#   curl -fsSL https://github.com/SiFuMax09/prusa-connect/releases/latest/download/install-server-prusalink.sh | bash
#
# or copy it over and run it directly.
set -euo pipefail

BASE_URL="https://github.com/SiFuMax09/prusa-connect/releases/download/prusalink-latest"
BIN_DIR="/var/lib/prusa-connect/bin"
BIN="$BIN_DIR/prusa-connect"
ORIG="$BIN_DIR/prusa-connect.orig"
TMP_DIR="$(mktemp -d)"

trap 'rm -rf "$TMP_DIR"' EXIT

if [ "$(id -u)" -ne 0 ]; then
  echo "run this as root" >&2
  exit 1
fi

echo "Downloading server-prusalink and its sha256 from $BASE_URL"
curl -fsSL -o "$TMP_DIR/server-prusalink" "$BASE_URL/server-prusalink"
curl -fsSL -o "$TMP_DIR/server-prusalink.sha256" "$BASE_URL/server-prusalink.sha256"

echo "Checking sha256"
( cd "$TMP_DIR" && sha256sum -c server-prusalink.sha256 )

echo "Stopping prusa-connect"
systemctl stop prusa-connect

if [ ! -f "$ORIG" ]; then
  echo "Backing up the current binary to $ORIG"
  cp "$BIN" "$ORIG"
fi

echo "Installing the new binary"
install -m 0755 "$TMP_DIR/server-prusalink" "$BIN"

echo "Starting prusa-connect"
systemctl start prusa-connect

sleep 2
systemctl is-active --quiet prusa-connect && echo "prusa-connect is active" || {
  echo "prusa-connect did not come up; check: journalctl -u prusa-connect -n 50 --no-pager" >&2
  exit 1
}

echo
echo "Recent log lines:"
journalctl -u prusa-connect --since "30 sec ago" --no-pager \
  | grep -E "starting version|connector mounted|connector dials|level=ERROR" || echo "(no matching lines yet; check journalctl -u prusa-connect -f)"
