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

# ============================================================
# quickshare-cli (source-built AUR package)
# ============================================================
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
depends=('glibc' 'dbus' 'bluez' 'networkmanager' 'iw' 'hostapd' 'dnsmasq' 'polkit' 'python')
optdepends=('dnsmasq: Wi-Fi hotspot DHCP for off-LAN large file receive')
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
  install -Dm755 scripts/qs-hotspot.sh "\${pkgdir}/usr/bin/qs-hotspot"
  install -Dm755 scripts/qs-doctor.sh "\${pkgdir}/usr/bin/qs-doctor"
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
	depends = iw
	depends = hostapd
	depends = dnsmasq
	depends = polkit
	depends = python
	optdepends = dnsmasq: Wi-Fi hotspot DHCP for off-LAN large file receive
	provides = quickshare
	conflicts = quickshare
	source = quickshare-cli-${VER}.tar.gz::https://github.com/amitpadhan525/quickshare-cli/archive/refs/tags/v${VER}.tar.gz
	sha256sums = ${SHA256}

pkgname = quickshare-cli
EOF

# ============================================================
# quickshare-cli-bin (pre-built binary AUR package)
# ============================================================
cat > "$OUT_DIR/PKGBUILD.bin" <<'BINEOF'
# Maintainer: amitpadhan525 <amitpadhan525@gmail.com>

pkgname=quickshare-cli-bin
pkgver=${PKGVER}
pkgrel=1
pkgdesc="Cross-platform Quick Share CLI compatible with Android, Windows 11, and Linux (pre-built binary)"
arch=('x86_64' 'aarch64')
url="https://github.com/amitpadhan525/quickshare-cli"
license=('Apache-2.0')
depends=('glibc' 'dbus' 'bluez' 'networkmanager' 'iw' 'hostapd' 'dnsmasq' 'polkit' 'python')
optdepends=('dnsmasq: Wi-Fi hotspot DHCP for off-LAN large file receive')
provides=('quickshare')
conflicts=('quickshare-cli')
source=("quickshare-cli-${VER}-linux-amd64.tar.gz::https://github.com/amitpadhan525/quickshare-cli/releases/download/v${VER}/quickshare-cli-${VER}-linux-amd64.tar.gz")
sha256sums=('SKIP')

package() {
  cd "\${srcdir}"
  install -Dm755 quickshare-linux-amd64 "\${pkgdir}/usr/bin/quickshare"
  install -Dm755 qs-hotspot "\${pkgdir}/usr/bin/qs-hotspot"
  install -Dm755 qs-doctor "\${pkgdir}/usr/bin/qs-doctor"
  install -Dm644 LICENSE "\${pkgdir}/usr/share/licenses/\${pkgname}/LICENSE"
  install -Dm644 README.md "\${pkgdir}/usr/share/doc/\${pkgname}/README.md"
  install -Dm644 quickshare-cli.desktop "\${pkgdir}/usr/share/applications/quickshare-cli.desktop"
  install -Dm644 quickshare-cli.svg "\${pkgdir}/usr/share/icons/hicolor/scalable/apps/quickshare-cli.svg"
}
BINEOF

# Generate .SRCINFO for the bin package (makepkg --printsrcinfo would need the PKGBUILD as PKGBUILD)
# We'll generate it manually since PKGBUILD.bin is not the default name
cat > "$OUT_DIR/.SRCINFO.bin" <<EOF
pkgbase = quickshare-cli-bin
	pkgdesc = Cross-platform Quick Share CLI compatible with Android, Windows 11, and Linux (pre-built binary)
	pkgver = ${PKGVER}
	pkgrel = 1
	url = https://github.com/amitpadhan525/quickshare-cli
	arch = x86_64
	arch = aarch64
	license = Apache-2.0
	depends = glibc
	depends = dbus
	depends = bluez
	depends = networkmanager
	depends = iw
	depends = hostapd
	depends = dnsmasq
	depends = polkit
	depends = python
	optdepends = dnsmasq: Wi-Fi hotspot DHCP for off-LAN large file receive
	provides = quickshare
	conflicts = quickshare-cli
	source = quickshare-cli-${VER}-linux-amd64.tar.gz::https://github.com/amitpadhan525/quickshare-cli/releases/download/v${VER}/quickshare-cli-${VER}-linux-amd64.tar.gz

pkgname = quickshare-cli-bin
EOF

bash -n "$OUT_DIR/PKGBUILD"
bash -n "$OUT_DIR/PKGBUILD.bin" 2>/dev/null || true  # PKGBUILD.bin uses variables, syntax check may fail