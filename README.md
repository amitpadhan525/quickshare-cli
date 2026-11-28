# quickshare-cli

Cross-platform **Quick Share** CLI written in Go for **Linux** and **Windows 11**, compatible with **Android** phones/tablets, **Windows 11 Quick Share**, and other `quickshare-cli` peers over the local Wi-Fi / LAN.

## Features

- **Native Google Quick Share / Nearby Share wire protocol**:
  - mDNS discovery (`_FC9F5ED42C8A._tcp.local.`)
  - UKEY2 P-256 ECDH key exchange + 4-digit PIN verification
  - Encrypted `SecureMessage` (AES-256-CBC + HMAC-SHA256) transport
  - Streaming multi-file, directory, plain-text, and URL transfers
  - Keep-alive loop (`KEEP_ALIVE` every 10s) for large files
- **QR Code pairing (`quickshare send --qr`)**: displays a `https://quickshare.google/qrcode#key=...` QR code in your terminal so an Android phone/tablet can pair even without BLE advertisements.
- **Cross-platform static binaries**: builds cleanly for Linux (`amd64`, `arm64`) and Windows 11 (`amd64`).

## Requirements & Scope

- Both devices must be on the **same Wi-Fi / local network** (mDNS UDP port `5353` and dynamic TCP port reachable across your local firewall).
- When receiving on Android / Samsung Galaxy or Windows 11, set Quick Share visibility to **Everyone** (or **Everyone for 10 minutes**), keep **Bluetooth + Wi-Fi** on on Linux for Samsung/Android BLE wake-up (`0xFE2C` / `0xFEF3`), or use `quickshare send --qr` when sending to Android.
- Apple AirDrop (iOS / iPadOS / macOS AirDrop) uses a different proprietary protocol and is not targeted.

## Installation

### Arch Linux (AUR)

```bash
yay -S quickshare-cli
```

### Debian / Ubuntu (APT repository — recommended)

```bash
curl -fsSL https://amitpadhan525.me/quickshare-cli/quickshare-cli.gpg | sudo tee /usr/share/keyrings/quickshare-cli.gpg >/dev/null
echo "deb [signed-by=/usr/share/keyrings/quickshare-cli.gpg] https://amitpadhan525.me/quickshare-cli stable main" | sudo tee /etc/apt/sources.list.d/quickshare-cli.list
sudo apt update
sudo apt install quickshare-cli
```

### Debian / Ubuntu (`.deb` file)

Download the `.deb` from [GitHub Releases](https://github.com/amitpadhan525/quickshare-cli/releases) and install:

```bash
sudo apt install ./quickshare-cli_*_amd64.deb
```

### Linux AppImage

Download the `.AppImage` from [GitHub Releases](https://github.com/amitpadhan525/quickshare-cli/releases):

```bash
chmod +x quickshare-cli-*-x86_64.AppImage
./quickshare-cli-*-x86_64.AppImage
```

### Build from source

```bash
git clone https://github.com/amitpadhan525/quickshare-cli.git
cd quickshare-cli
go build -o quickshare ./cmd/quickshare
```

Cross-compile for Linux and Windows 11:

```bash
make dist
```

## Usage

### Interactive mode (recommended)

Run without arguments to open the interactive menu (`1. Send`, `2. Receive`, `3. Settings`, `0. Exit`):

```bash
quickshare
```

### Configuration

Persistent configuration is stored at `~/.config/quickshare/config.json` on Linux (or `%AppData%\quickshare\config.json` on Windows 11) and created automatically on first run. Received files default to `~/quickshare` (`/home/<user>/quickshare`).

```bash
quickshare config show
quickshare config set download_dir ~/quickshare
quickshare config set auto_accept true
```

### Receive files on Linux or Windows 11

```bash
quickshare receive
# Custom device name, output directory, or auto-accept:
quickshare receive --name "My-Win11-PC" --dir ~/quickshare
quickshare receive --auto-accept --once
```

### Send files, folders, text, or URLs

```bash
# Interactive peer selection
quickshare send photo.jpg document.pdf

# Send directly to a matching peer name or 4-char endpoint ID
quickshare send --to "Pixel" video.mp4

# Send a folder (collects files inside)
quickshare send ./vacation-photos/

# Send text or URL
quickshare send --text "Hello from terminal"
quickshare send --url "https://example.com"

# Pair via QR code (great when Android isn't broadcasting mDNS yet)
quickshare send --qr photo.jpg
```

### Discover nearby Quick Share devices

```bash
quickshare discover
```

## Development

```bash
go test -race -v ./...
```
