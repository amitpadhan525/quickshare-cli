#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 3 ]]; then
  echo "Usage: $0 <version> <sha256> <output-dir>" >&2
  exit 1
fi

VER="$1"
SHA256="$2"
OUT_DIR="$3"
PKGVER="${VER//-/.}"

mkdir -p "$OUT_DIR"

cat > "$OUT_DIR/PKGBUILD" <<EOF
# Maintainer: amitpadhan525 <amitpadhan525@gmail.com>

pkgname=quickshare-cli
pkgver=${PKGVER}
_tagver=${VER}
pkgrel=1
pkgdesc="Cross-platform Quick Share CLI compatible with Android, Windows 11, and Linux"
arch=('x86_64' 'aarch64')
url="https://github.com/amitpadhan525/quickshare-cli"
license=('Apache-2.0')
depends=('glibc' 'dbus' 'bluez' 'networkmanager')
optdepends=('dnsmasq: Wi-Fi hotspot for off-LAN large file receive')
makedepends=('cargo' 'protobuf' 'pkgconf')
provides=('quickshare')
conflicts=('quickshare')
source=("\${pkgname}-\${_tagver}.tar.gz::\${url}/archive/refs/tags/v\${_tagver}.tar.gz")
sha256sums=('${SHA256}')

prepare() {
  cd "\${pkgname}-\${_tagver}"
  export RUSTUP_TOOLCHAIN=stable
  cargo fetch --locked --target "\$(rustc -vV | sed -n 's/host: //p')"
}

build() {
  cd "\${pkgname}-\${_tagver}"
  export RUSTUP_TOOLCHAIN=stable
  export CARGO_TARGET_DIR=target
  cargo build --frozen --release --bin quickshare
}

check() {
  cd "\${pkgname}-\${_tagver}"
  export RUSTUP_TOOLCHAIN=stable
  export CARGO_TARGET_DIR=target
  cargo test --frozen --workspace
}

package() {
  cd "\${pkgname}-\${_tagver}"
  install -Dm755 target/release/quickshare "\${pkgdir}/usr/bin/quickshare"
  install -Dm644 LICENSE "\${pkgdir}/usr/share/licenses/\${pkgname}/LICENSE"
  install -Dm644 README.md "\${pkgdir}/usr/share/doc/\${pkgname}/README.md"
  install -Dm644 packaging/quickshare-cli.desktop "\${pkgdir}/usr/share/applications/quickshare-cli.desktop"
  install -Dm644 packaging/quickshare-cli.svg "\${pkgdir}/usr/share/icons/hicolor/scalable/apps/quickshare-cli.svg"
}
EOF

cat > "$OUT_DIR/.SRCINFO" <<EOF
pkgbase = quickshare-cli
	pkgdesc = Cross-platform Quick Share CLI compatible with Android, Windows 11, and Linux
	pkgver = ${PKGVER}
	pkgrel = 1
	url = https://github.com/amitpadhan525/quickshare-cli
	arch = x86_64
	arch = aarch64
	license = Apache-2.0
	makedepends = cargo
	makedepends = protobuf
	makedepends = pkgconf
	depends = glibc
	depends = dbus
	depends = bluez
	depends = networkmanager
	optdepends = dnsmasq: Wi-Fi hotspot for off-LAN large file receive
	provides = quickshare
	conflicts = quickshare
	source = quickshare-cli-${VER}.tar.gz::https://github.com/amitpadhan525/quickshare-cli/archive/refs/tags/v${VER}.tar.gz
	sha256sums = ${SHA256}

pkgname = quickshare-cli
EOF

bash -n "$OUT_DIR/PKGBUILD"
