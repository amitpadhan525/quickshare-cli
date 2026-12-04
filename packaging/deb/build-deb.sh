#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 4 ]]; then
  echo "Usage: $0 <version> <arch: amd64|arm64> <binary-path> <output-deb>" >&2
  exit 1
fi

VERSION="$1"
ARCH="$2"
BIN_PATH="$3"
OUT_DEB="$4"

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR"' EXIT

PKG_DIR="$WORK_DIR/pkg"
mkdir -p \
  "$PKG_DIR/DEBIAN" \
  "$PKG_DIR/usr/bin" \
  "$PKG_DIR/usr/share/doc/quickshare-cli" \
  "$PKG_DIR/usr/share/licenses/quickshare-cli" \
  "$PKG_DIR/usr/share/applications" \
  "$PKG_DIR/usr/share/icons/hicolor/scalable/apps"

install -m 0755 "$ROOT_DIR/scripts/qs-hotspot.sh" "$PKG_DIR/usr/bin/qs-hotspot"
install -m 0755 "$ROOT_DIR/scripts/qs-doctor.sh" "$PKG_DIR/usr/bin/qs-doctor"

install -m 0755 "$BIN_PATH" "$PKG_DIR/usr/bin/quickshare"
install -m 0644 "$ROOT_DIR/README.md" "$PKG_DIR/usr/share/doc/quickshare-cli/README.md"
install -m 0644 "$ROOT_DIR/LICENSE" "$PKG_DIR/usr/share/licenses/quickshare-cli/LICENSE"
install -m 0644 "$ROOT_DIR/packaging/quickshare-cli.desktop" "$PKG_DIR/usr/share/applications/quickshare-cli.desktop"
install -m 0644 "$ROOT_DIR/packaging/quickshare-cli.svg" "$PKG_DIR/usr/share/icons/hicolor/scalable/apps/quickshare-cli.svg"

INSTALLED_KB="$(du -sk "$PKG_DIR/usr" | awk '{print $1}')"

cat > "$PKG_DIR/DEBIAN/control" <<EOF
Package: quickshare-cli
Version: ${VERSION}
Section: net
Priority: optional
Architecture: ${ARCH}
Maintainer: amitpadhan525 <amitpadhan525@gmail.com>
Depends: libc6, libdbus-1-3, bluez, network-manager, iw, hostapd, dnsmasq, polkit, python3
Recommends: dnsmasq
Installed-Size: ${INSTALLED_KB}
Homepage: https://github.com/amitpadhan525/quickshare-cli
Description: Cross-platform Quick Share CLI for Linux
 Command-line and interactive TUI Quick Share client compatible with Android
 phones and tablets, Windows 11 Quick Share, and Linux peers over Wi-Fi LAN
 and off-LAN BLE/Hotspot.
EOF

mkdir -p "$(dirname "$OUT_DEB")"

if command -v dpkg-deb >/dev/null 2>&1; then
  dpkg-deb --build --root-owner-group "$PKG_DIR" "$OUT_DEB"
else
  printf '2.0\n' > "$WORK_DIR/debian-binary"
  tar --owner=0 --group=0 --numeric-owner -C "$PKG_DIR/DEBIAN" -czf "$WORK_DIR/control.tar.gz" .
  tar --owner=0 --group=0 --numeric-owner -C "$PKG_DIR" --exclude='./DEBIAN' -czf "$WORK_DIR/data.tar.gz" .
  rm -f "$OUT_DEB"
  ar rcs "$OUT_DEB" "$WORK_DIR/debian-binary" "$WORK_DIR/control.tar.gz" "$WORK_DIR/data.tar.gz"
fi

echo "Built $OUT_DEB"
