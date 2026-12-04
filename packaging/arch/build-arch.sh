#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 4 ]]; then
  echo "Usage: $0 <version> <arch: x86_64|aarch64> <binary-path> <output-pkg-tar-zst>" >&2
  exit 1
fi

VERSION="$1"
ARCH="$2"
BIN_PATH="$3"
OUT_PKG="$4"
PKGVER="${VERSION//-/.}"

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR"' EXIT

cp "$BIN_PATH" "$WORK_DIR/quickshare"
cp "$ROOT_DIR/LICENSE" "$WORK_DIR/LICENSE"
cp "$ROOT_DIR/README.md" "$WORK_DIR/README.md"
cp "$ROOT_DIR/packaging/quickshare-cli.desktop" "$WORK_DIR/quickshare-cli.desktop"
cp "$ROOT_DIR/packaging/quickshare-cli.svg" "$WORK_DIR/quickshare-cli.svg"
cp "$ROOT_DIR/scripts/qs-hotspot.sh" "$WORK_DIR/qs-hotspot"
cp "$ROOT_DIR/scripts/qs-doctor.sh" "$WORK_DIR/qs-doctor"

cat > "$WORK_DIR/PKGBUILD" <<EOF
pkgname=quickshare-cli
pkgver=${PKGVER}
pkgrel=1
pkgdesc="Cross-platform Quick Share CLI compatible with Android, Windows 11, and Linux"
arch=('${ARCH}')
url="https://github.com/amitpadhan525/quickshare-cli"
license=('Apache-2.0')
depends=('glibc' 'dbus' 'bluez' 'networkmanager' 'iw' 'hostapd' 'dnsmasq' 'polkit' 'python')
optdepends=('dnsmasq: Wi-Fi hotspot DHCP for off-LAN large file receive')
provides=('quickshare')
conflicts=('quickshare')
options=('!debug' '!strip')

package() {
  install -Dm755 "\${startdir}/quickshare" "\${pkgdir}/usr/bin/quickshare"
  install -Dm755 "\${startdir}/qs-hotspot" "\${pkgdir}/usr/bin/qs-hotspot"
  install -Dm755 "\${startdir}/qs-doctor" "\${pkgdir}/usr/bin/qs-doctor"
  install -Dm644 "\${startdir}/LICENSE" "\${pkgdir}/usr/share/licenses/\${pkgname}/LICENSE"
  install -Dm644 "\${startdir}/README.md" "\${pkgdir}/usr/share/doc/\${pkgname}/README.md"
  install -Dm644 "\${startdir}/quickshare-cli.desktop" "\${pkgdir}/usr/share/applications/quickshare-cli.desktop"
  install -Dm644 "\${startdir}/quickshare-cli.svg" "\${pkgdir}/usr/share/icons/hicolor/scalable/apps/quickshare-cli.svg"
}
EOF

chmod -R a+rX "$WORK_DIR"
mkdir -p "$(dirname "$OUT_PKG")"

if [[ "$(id -u)" -eq 0 ]]; then
  id builder >/dev/null 2>&1 || useradd -m -s /bin/bash builder
  chown -R builder:builder "$WORK_DIR"
  su -s /bin/bash builder -c "cd '$WORK_DIR' && CARCH='${ARCH}' PKGEXT='.pkg.tar.zst' makepkg -f --nodeps --noconfirm"
else
  (cd "$WORK_DIR" && CARCH="${ARCH}" PKGEXT='.pkg.tar.zst' makepkg -f --nodeps --noconfirm)
fi

BUILT_PKG="$(find "$WORK_DIR" -maxdepth 1 -name '*.pkg.tar.zst' | head -n 1)"
if [[ -z "$BUILT_PKG" ]]; then
  echo "error: makepkg produced no .pkg.tar.zst" >&2
  exit 1
fi

cp -f "$BUILT_PKG" "$OUT_PKG"
echo "Built $OUT_PKG"
