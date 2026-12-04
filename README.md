# quickshare-cli

Cross-platform Linux Quick Share (Nearby Share) CLI and interactive TUI powered by [`ignotusbucius/open-quickshare`](https://github.com/ignotusbucius/open-quickshare) (`rqs_lib` in `core_lib/`).

## Features
- **Interactive TUI**: Clickable & keyboard-driven main menu, terminal file manager, live device picker, transfer confirmation, and persistent settings (`~/.config/quickshare/config.json`)
- **Wi-Fi LAN**: mDNS discovery & TCP transfer (default port `45333`)
- **Off-LAN BLE Receiver**: `0xFEF3` extended + 17-byte header/PSM, BlueZ GATT Slot-0 + Weave socket, and LE CoC `L2capServer`
- **Off-LAN BLE Sender**: `0xFE2C` FastInit, `0xFEF3` live scan, and BLE L2CAP client dialer
- **Bandwidth Upgrade Negotiation**: `WIFI_LAN`, `WIFI_DIRECT` group client/owner, `WIFI_HOTSPOT` SoftAP via `nmcli` (multiplexed onto port `45333` for `ufw` compatibility), plus `UPGRADE_PATH_REQUEST` role switch and BLE fallback
- **Payloads**: Files/folders (inbound/outbound), Text, URLs, and Wi-Fi credentials (inbound)

## Build
```bash
cargo build --release --bin quickshare
./target/release/quickshare --help
```

## Usage
```bash
# Launch interactive TUI (Send / Receive / Settings)
./quickshare

# Receive files (Wi-Fi LAN + off-LAN BLE/Hotspot/Direct)
./quickshare receive -y

# Discover nearby phones/PCs over mDNS + BLE
./quickshare discover --timeout 8

# Send files, text, or a URL (over LAN or off-LAN via BLE L2CAP + Wi-Fi upgrade)
./quickshare send ~/file.jpg
./quickshare send --ble --to "Phone" -y ~/file.jpg
./quickshare send --text "Meet at 5pm" --to "Phone"
./quickshare send --url "https://github.com/amitpadhan525/quickshare-cli"

# Manage persistent settings
./quickshare config show
./quickshare config set download_dir ~/Downloads
```

## Install on Ubuntu / Debian

Quickest way — one-time setup, then `apt update && apt install quickshare-cli` always gets the latest:

```bash
# Add the GPG key and APT repository
curl -fsSL https://amitpadhan525.me/quickshare-cli/quickshare-cli.gpg | sudo tee /usr/share/keyrings/quickshare-cli.gpg >/dev/null
echo "deb [signed-by=/usr/share/keyrings/quickshare-cli.gpg] https://amitpadhan525.me/quickshare-cli stable main" | sudo tee /etc/apt/sources.list.d/quickshare-cli.list

# Install (core only — LAN transfers work)
sudo apt update
sudo apt install quickshare-cli

# Optional: hotspot dependencies for off-LAN transfers (internet stays on while phone connects)
sudo apt install iw hostapd dnsmasq

# pkexec (polkit) is needed for the helper script to start/teardown the hotspot:
# Ubuntu: sudo apt install policykit-1
# Debian: sudo apt install polkitd
```

Or download and install the `.deb` directly:

```bash
VER=2.0.0
curl -fsSL -O "https://github.com/amitpadhan525/quickshare-cli/releases/download/v${VER}/quickshare-cli_${VER}_amd64.deb"
sudo apt install ./quickshare-cli_${VER}_amd64.deb
```

## Off-LAN Hotspot Prerequisites (Linux)
- `bluez` & `networkmanager` active
- For PC-hosted Wi-Fi hotspot (large off-LAN receives): `dnsmasq` installed and firewall allowing TCP `45333` + hotspot DHCP (`67/udp`):
  ```bash
  sudo pacman -S dnsmasq   # Arch Linux
  sudo ufw allow 45333/tcp
  sudo ufw allow in on wlo1 proto udp to any port 67
  ```
