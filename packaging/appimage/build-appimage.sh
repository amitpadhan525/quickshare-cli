#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 4 ]]; then
  echo "Usage: $0 <version> <arch: x86_64|aarch64> <binary-path> <output-appimage>" >&2
  exit 1
fi

VERSION="$1"
ARCH_NAME="$2"
BIN_PATH="$3"
OUT_APPIMAGE="$4"

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
APPIMAGETOOL="${APPIMAGETOOL:-appimagetool}"

if ! command -v "$APPIMAGETOOL" >/dev/null 2>&1 && [[ ! -x "$APPIMAGETOOL" ]]; then
  echo "error: appimagetool not found (set APPIMAGETOOL=/path/to/appimagetool)" >&2
  exit 1
fi

WORK_DIR="$(mktemp -d)"
trap 'rm -rf "$WORK_DIR"' EXIT

APPDIR="$WORK_DIR/AppDir"
mkdir -p \
  "$APPDIR/usr/bin" \
  "$APPDIR/usr/share/icons/hicolor/scalable/apps"

install -m 0755 "$BIN_PATH" "$APPDIR/usr/bin/quickshare"
install -m 0755 "$ROOT_DIR/scripts/qs-hotspot.sh" "$APPDIR/usr/bin/qs-hotspot"
install -m 0755 "$ROOT_DIR/scripts/qs-doctor.sh" "$APPDIR/usr/bin/qs-doctor"
install -m 0644 "$ROOT_DIR/packaging/quickshare-cli.desktop" "$APPDIR/quickshare-cli.desktop"
install -m 0644 "$ROOT_DIR/packaging/quickshare-cli.svg" "$APPDIR/quickshare-cli.svg"
install -m 0644 "$ROOT_DIR/packaging/quickshare-cli.svg" "$APPDIR/usr/share/icons/hicolor/scalable/apps/quickshare-cli.svg"
ln -sf quickshare-cli.svg "$APPDIR/.DirIcon"

cat > "$APPDIR/AppRun" <<'EOF'
#!/bin/sh
HERE="$(dirname "$(readlink -f "$0")")"
exec "${HERE}/usr/bin/quickshare" "$@"
EOF
chmod 0755 "$APPDIR/AppRun"

mkdir -p "$(dirname "$OUT_APPIMAGE")"

EXTRA_ARGS=()
if [[ -n "${RUNTIME_FILE:-}" ]]; then
  EXTRA_ARGS+=(--runtime-file "$RUNTIME_FILE")
fi

ARCH="$ARCH_NAME" APPIMAGE_EXTRACT_AND_RUN=1 \
  "$APPIMAGETOOL" "${EXTRA_ARGS[@]}" "$APPDIR" "$OUT_APPIMAGE"

chmod +x "$OUT_APPIMAGE"
echo "Built $OUT_APPIMAGE"
