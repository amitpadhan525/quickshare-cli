#!/usr/bin/env bash
#
# scripts/uninstall.sh - Remove QuickShare from the system.
#
# Removes:
#   /usr/bin/quickshare, /usr/bin/qs-hotspot, /usr/bin/qs-doctor
#   /usr/share/licenses/quickshare-cli/LICENSE
#   /usr/share/doc/quickshare-cli/README.md
#   /usr/share/applications/quickshare-cli.desktop
#   /usr/share/icons/hicolor/scalable/apps/quickshare-cli.svg
#
# Does NOT remove user config (~/.config/quickshare) or data (~/.local/state/quickshare).
#
# Usage:
#   sudo ./scripts/uninstall.sh
set -euo pipefail

PREFIX="${PREFIX:-/usr}"

if [ "$(id -u)" -ne 0 ]; then
  echo "error: uninstall.sh must be run as root (use sudo)" >&2
  exit 1
fi

echo "==> Removing quickshare"
rm -f "${PREFIX}/bin/quickshare"
rm -f "${PREFIX}/bin/qs-hotspot"
rm -f "${PREFIX}/bin/qs-doctor"
rm -f "${PREFIX}/share/licenses/quickshare-cli/LICENSE"
rm -f "${PREFIX}/share/doc/quickshare-cli/README.md"
rm -f "${PREFIX}/share/applications/quickshare-cli.desktop"
rm -f "${PREFIX}/share/icons/hicolor/scalable/apps/quickshare-cli.svg"

echo "Uninstallation complete."
echo "  User config and data are preserved at:"
echo "    ~/.config/quickshare/"
echo "    ~/.local/state/quickshare/"
