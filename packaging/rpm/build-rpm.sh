#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 4 ]]; then
  echo "Usage: $0 <version> <arch: x86_64|aarch64> <binary-path> <output-rpm>" >&2
  exit 1
fi

VERSION="$1"
ARCH="$2"
BIN_PATH="$3"
OUT_RPM="$4"
RPM_VER="${VERSION//-/.}"

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR"' EXIT

mkdir -p "$WORK_DIR"/{BUILD,BUILDROOT,RPMS,SOURCES,SPECS,SRPMS}

cp "$BIN_PATH" "$WORK_DIR/SOURCES/quickshare"
cp "$ROOT_DIR/scripts/qs-hotspot.sh" "$WORK_DIR/SOURCES/qs-hotspot"
cp "$ROOT_DIR/scripts/qs-doctor.sh" "$WORK_DIR/SOURCES/qs-doctor"
cp "$ROOT_DIR/README.md" "$WORK_DIR/SOURCES/README.md"
cp "$ROOT_DIR/LICENSE" "$WORK_DIR/SOURCES/LICENSE"
cp "$ROOT_DIR/packaging/quickshare-cli.desktop" "$WORK_DIR/SOURCES/quickshare-cli.desktop"
cp "$ROOT_DIR/packaging/quickshare-cli.svg" "$WORK_DIR/SOURCES/quickshare-cli.svg"

cat > "$WORK_DIR/SPECS/quickshare-cli.spec" <<EOF
Name:           quickshare-cli
Version:        ${RPM_VER}
Release:        1%{?dist}
Summary:        Cross-platform Quick Share CLI for Linux
License:        Apache-2.0
URL:            https://github.com/amitpadhan525/quickshare-cli
Requires:       dbus-libs, bluez, NetworkManager, iw, hostapd, dnsmasq, polkit, python3
Suggests:       dnsmasq

%global _build_id_links none

%description
Command-line and interactive TUI Quick Share client compatible with Android
phones and tablets, Windows 11 Quick Share, and Linux peers over Wi-Fi LAN
and off-LAN BLE/Hotspot.

%install
mkdir -p %{buildroot}%{_bindir}
mkdir -p %{buildroot}%{_docdir}/%{name}
mkdir -p %{buildroot}%{_licensedir}/%{name}
mkdir -p %{buildroot}%{_datadir}/applications
mkdir -p %{buildroot}%{_datadir}/icons/hicolor/scalable/apps
install -m 0755 %{_sourcedir}/quickshare %{buildroot}%{_bindir}/quickshare
install -m 0755 %{_sourcedir}/qs-hotspot %{buildroot}%{_bindir}/qs-hotspot
install -m 0755 %{_sourcedir}/qs-doctor %{buildroot}%{_bindir}/qs-doctor
install -m 0644 %{_sourcedir}/README.md %{buildroot}%{_docdir}/%{name}/README.md
install -m 0644 %{_sourcedir}/LICENSE %{buildroot}%{_licensedir}/%{name}/LICENSE
install -m 0644 %{_sourcedir}/quickshare-cli.desktop %{buildroot}%{_datadir}/applications/quickshare-cli.desktop
install -m 0644 %{_sourcedir}/quickshare-cli.svg %{buildroot}%{_datadir}/icons/hicolor/scalable/apps/quickshare-cli.svg

%files
%{_bindir}/quickshare
%{_bindir}/qs-hotspot
%{_bindir}/qs-doctor
%{_docdir}/%{name}/README.md
%{_licensedir}/%{name}/LICENSE
%{_datadir}/applications/quickshare-cli.desktop
%{_datadir}/icons/hicolor/scalable/apps/quickshare-cli.svg
EOF

rpmbuild -bb \
  --target "$ARCH" \
  --define "_topdir $WORK_DIR" \
  --define "_binary_payload w2.xzdio" \
  "$WORK_DIR/SPECS/quickshare-cli.spec"

BUILT_RPM="$(find "$WORK_DIR/RPMS" -name '*.rpm' | head -n 1)"
if [[ -z "$BUILT_RPM" ]]; then
  echo "error: rpmbuild produced no .rpm" >&2
  exit 1
fi

mkdir -p "$(dirname "$OUT_RPM")"
cp -f "$BUILT_RPM" "$OUT_RPM"
echo "Built $OUT_RPM"
