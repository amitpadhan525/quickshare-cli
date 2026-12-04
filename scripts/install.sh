#!/usr/bin/env bash
#
# scripts/install.sh - Install QuickShare binary, helper scripts, and docs.
#
# Installs:
#   /usr/bin/quickshare       - main application binary
#   /usr/bin/qs-hotspot       - privileged concurrent hotspot helper (pkexec)
#   /usr/bin/qs-doctor        - environment diagnostic helper
#   /usr/share/licenses/quickshare-cli/LICENSE
#   /usr/share/doc/quickshare-cli/README.md
#   /usr/share/applications/quickshare-cli.desktop
#   /usr/share/icons/hicolor/scalable/apps/quickshare-cli.svg
#
# Dependencies required on the host:
#   iw, hostapd, dnsmasq, NetworkManager, polkit, python3, bluez, dbus
#
# Usage:
#   sudo ./scripts/install.sh               # install from pre-built release binary
#   QUICKSHARE_BIN=./target/release/quickshare sudo ./scripts/install.sh
set -euo pipefail

REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$REPO_DIR"

BIN="${QUICKSHARE_BIN:-./target/release/quickshare}"
PREFIX="${PREFIX:-/usr}"

if [ ! -x "$BIN" ]; then
  echo "error: binary not found at $BIN" >&2
  echo "  Build first: cargo build --release --bin quickshare" >&2
  echo "  Or set QUICKSHARE_BIN=/path/to/quickshare" >&2
  exit 1
fi

if [ "$(id -u)" -ne 0 ]; then
  echo "error: install.sh must be run as root (use sudo)" >&2
  exit 1
fi

echo "==> Installing quickshare binary"
install -Dm755 "$BIN" "${PREFIX}/bin/quickshare"

echo "==> Installing helper scripts (pkexec privileged)"
install -Dm755 scripts/qs-hotspot.sh "${PREFIX}/bin/qs-hotspot"
install -Dm755 scripts/qs-doctor.sh "${PREFIX}/bin/qs-doctor"

echo "==> Installing license and docs"
install -Dm644 LICENSE "${PREFIX}/share/licenses/quickshare-cli/LICENSE"
install -Dm644 README.md "${PREFIX}/share/doc/quickshare-cli/README.md"

echo "==> Installing desktop entry and icon"
install -Dm644 packaging/quickshare-cli.desktop "${PREFIX}/share/applications/quickshare-cli.desktop"
install -Dm644 packaging/quickshare-cli.svg "${PREFIX}/share/icons/hicolor/scalable/apps/quickshare-cli.svg"

echo "==> Dependency check"
MISSING=""
for dep in iw hostapd dnsmasq nmcli pkexec python3; do
  if command -v "$dep" >/dev/null 2>&1; then
    echo "     [ OK ] $dep"
  else
    echo "     [ MISSING ] $dep"
    MISSING="$MISSING $dep"
  fi
done

if [ -n "$MISSING" ]; then
  echo
  echo "warning: missing dependencies:$MISSING"
  echo "Install them before using the hotspot feature:"
  echo "  Arch:    sudo pacman -S$MISSING"
  echo "  Debian:  sudo apt install$MISSING"
  echo "  Fedora:  sudo dnf install$MISSING"
fi

echo
echo "Installation complete."
echo "  Run:   quickshare --help"
echo "  Doctor: quickshare doctor --live"
