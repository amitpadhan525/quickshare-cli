# quickshare-cli (`rust/open-quickshare-cli`)

Linux Quick Share (Nearby Share) CLI powered directly by [`ignotusbucius/open-quickshare`](https://github.com/ignotusbucius/open-quickshare) (`rqs_lib` in `core_lib/`).

## Features Extracted
- **Wi-Fi LAN** mDNS discovery & TCP transfer
- **Off-LAN BLE Receiver** (`0xFEF3` extended + 17-byte PSM header, BlueZ GATT Slot-0 + Weave socket, and LE CoC `L2capServer`)
- **Off-LAN BLE Sender** (`0xFE2C` FastInit, `0xFEF3` live scan, and BLE L2CAP client dialer)
- **Bandwidth Upgrade Negotiation** (`WIFI_LAN`, `WIFI_DIRECT` group client/owner, `WIFI_HOTSPOT` SoftAP via `nmcli`, plus `UPGRADE_PATH_REQUEST` role switch and BLE fallback for small transfers)
- **Payloads**: Files (inbound/outbound), Text, URLs, and Wi-Fi credentials (inbound)

## Build
```bash
cargo build --release --bin quickshare
./target/release/quickshare --help
```

## Usage
```bash
# Receive files (Wi-Fi LAN + off-LAN BLE/Hotspot/Direct)
./quickshare receive --auto-accept

# Discover nearby phones/PCs over mDNS + BLE
./quickshare discover --timeout 8

# Send files (over LAN or off-LAN via BLE L2CAP + Wi-Fi Direct upgrade)
./quickshare send ~/file.jpg
./quickshare send --ble --to "Amit's phone" ~/file.jpg
```
