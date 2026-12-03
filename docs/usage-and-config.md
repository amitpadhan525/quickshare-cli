# Usage, Configuration & Troubleshooting

---

## 1. Interactive TUI Mode

Running `quickshare` with no subcommand starts the interactive terminal UI ([`cli/src/tui.rs`](../cli/src/tui.rs)) using raw mode, alternate screen, keyboard shortcuts, and mouse click/hover/scroll support (automatically falling back to plain line prompts when stdin/stdout is not a TTY).

```bash
quickshare
```

### Menu Structure
1. **`[1] Send`** — Opens the **Terminal File Manager**, then scans (`scan_timeout_seconds`) in the **Target Device Picker**, prints PIN + progress, and transfers files, text, or a URL.
2. **`[2] Receive`** — Starts mDNS + BLE (`0xFEF3` + L2CAP/GATT) on `port` (`45333` default), shows PIN & offer details in a clickable/keyed confirmation screen (unless `auto_accept = true`), and saves files to `download_dir`.
3. **`[3] Settings`** — Displays and edits every key in `~/.config/quickshare/config.json`.
4. **`[0] Exit`**

### Terminal File Manager Controls (`tui::pick_files`)

| Input / Shortcut | Action |
| --- | --- |
| `Up` / `Down` / `j` / `k` / Mouse hover or wheel | Move file cursor |
| `PageUp` / `PageDown` / `Home` / `End` | Page or jump in directory list |
| `Space` or Left-click file | Toggle `[✓]` check mark on file/folder |
| `Enter` on directory or `Right` | Enter directory (at `/`, opens **Drives & Quick Locations** such as Home, Downloads, `/media`, `/run/media`, `/mnt`) |
| `Backspace` / `Left` | Go to parent directory (or Quick Locations) |
| `Enter` on file / Double-click file / `s` / Click `Send(N)` | Send checked items (or highlighted item if none checked) |
| `/` | Interactive substring filename filter (`Enter` keeps filter, `Esc` clears) |
| `.` or Click `Dot` | Toggle dotfiles / hidden entries |
| `g` or Click `g:Drives` | Toggle **Drives & Quick Locations** view |
| `t` / `u` / `p` | Prompt to send a **Text** snippet, **URL**, or typed/pasted file/folder paths (`file://` & `~/` supported) |
| `b` / `Esc` | Back to main menu (first `Esc` clears active filter) |
| `0` / `q` / `Ctrl+C` | Exit |

### Live Device Picker Controls (`tui::pick_device`)
- Devices appear live as `[Wi-Fi]` (`ip:port`) or `[BLE/L2CAP]` (`MAC PSM #N`) rows.
- Click a device row or press its number key `1..9` (multi-digit + `Enter` if >9 devices), or press `r` (Rescan), `b`/`Esc` (Back), `0`/`Ctrl+C` (Exit).

---

## 2. CLI Reference

Global options (valid before or after subcommand):
- `--config <CONFIG>`: Custom path to `config.json`
- `-v, --verbose`: Sets tracing filter to `INFO,rqs_lib=TRACE,mdns_sd=ERROR,polling=ERROR,neli=ERROR,bluez_async=ERROR,bluer=INFO,btleplug=INFO` (unless overridden by `RUST_LOG`)

### `quickshare receive` (aliases: `recv`, `listen`)
```bash
quickshare receive [OPTIONS]
```
| Option | Default | Description |
| --- | --- | --- |
| `-n, --name <NAME>` | Config `device_name` | Device name advertised over mDNS and BLE `0xFEF3` |
| `-d, --dir <DIR>` | Config `download_dir` | Output directory for received files (and text if `save_received_text=true`) |
| `-p, --port <PORT>` | Config `port` (`45333`) | Preferred TCP listener & BWU port (`0` = ephemeral; falls back to ephemeral if busy) |
| `-y, --auto-accept` | Config `auto_accept` (`false`) | Skip consent prompt and accept transfers automatically |
| `--once` | `false` | Exit after one transfer completes, rejects, cancels, or disconnects |
| `--visibility <MODE>` | `visible` | Initial visibility: `visible`, `invisible`, or `temporarily` |
| `--no-l2cap` | `false` | Sets `PACKET_BLE_L2CAP=off` (forces GATT Weave instead of L2CAP CoC) |
| `--no-ble-listener` | `false` | Sets `PACKET_BLE_LISTENER=off` (stops `0xFE2C` wakeup scanning during receive) |
| `--advert-mode <MODE>` | `header` | Receiver `0xFEF3` advert mode: `header`, `dual`, or `full` |

### `quickshare discover` (aliases: `scan`, `ls`)
```bash
quickshare discover [-t <SECS>] [--ble-only] [--no-ble]
```
Prints live `[Wi-Fi]` and `[BLE/L2CAP]` endpoints with device type, `id`, and target address/PSM.

### `quickshare send`
```bash
quickshare send [OPTIONS] [<FILES>...]
```
| Option | Default | Description |
| --- | --- | --- |
| `<FILES>...` | — | File(s) or directories (directories are walked recursively) |
| `--text <TEXT>` | — | Send UTF-8 text payload instead of files |
| `--url <URL>` | — | Send URL payload instead of files |
| `--to <NAME_OR_ID>` | — | Case-insensitive substring filter on device name or `id`; stops scan as soon as target matches |
| `-t, --timeout <SECS>` | `12` | Discovery timeout (`6s` cap when `--to` is omitted) |
| `-n, --name <NAME>` | Config `device_name` | Device name presented to the recipient |
| `--ble` | `false` | Sets `PACKET_PREFER_BLE=on` (skips mDNS so send starts on BLE L2CAP + BWU) |
| `--no-ble` | Config `!beta_offline_transport` | Sets `PACKET_BLE_SEND=off` (Wi-Fi mDNS only) |
| `--send-meta <PROFILE>` | `auto` | Role/metadata profile: `auto`, `windows`, `linux`, `norole`, or `plain` |
| `-y, --yes` | `false` | Skip `[y/N]` prompt when exactly one target is found |

### `quickshare config` (aliases: `cfg`, `settings`)
- `quickshare config show` — Display config path and current JSON
- `quickshare config path` — Print config path
- `quickshare config init` (`reset`) — Write default JSON config
- `quickshare config set <KEY> <VALUE...>` — Set and validate a key

### `quickshare version`
Prints `quickshare <version> (<os>/<arch>)`.

---

## 3. Configuration File Schema (`config.json`)

Default path: `~/.config/quickshare/config.json` (auto-created with defaults on first run).

| Key | Default | Validation / Accepted Values |
| --- | --- | --- |
| `device_name` | System hostname | Non-empty UTF-8 string (also supports `"ARCH"`, custom names) |
| `device_type` | `"laptop"` | `laptop`, `phone`, or `tablet` (normalized lowercase) |
| `download_dir` | User `Downloads` (fallback `~/quickshare`) | Non-empty directory path (`~` expanded) |
| `port` | `45333` | `0..=65535` (set `45333` to match `ufw` multiplexed BWU rule) |
| `auto_accept` | `false` | `true`/`1`/`yes`/`on` or `false`/`0`/`no`/`off` |
| `scan_timeout_seconds` | `5` | `1..=300` |
| `qr_timeout_seconds` | `120` | `5..=600` |
| `save_received_text` | `false` | Saves incoming text/URL to `received-text-<unix_ms>.txt` in `download_dir` |
| `beta_offline_transport` | `true` | Enables BLE off-LAN send/discover when `true` |
| `verbose` | `false` | Enables trace logging globally |

---

## 4. Environment Variables

| Variable | Effect in `rqs_lib` / `cli` |
| --- | --- |
| `RUST_LOG` | Overrides `-v` / default tracing filter (`WARN,mdns_sd=OFF,rqs_lib::hdl::hotspot=INFO,rqs_lib::hdl::blea=INFO`) |
| `PACKET_RECEIVER=off\|0` | Disables `MDnsServer`, `L2capServer`, `ReceiverGattServer`, and `ReceiverAdvertiser` in `RQS::run` |
| `PACKET_BLE_LISTENER=off\|0` | Disables `BleListener` (`0xFE2C` scan) in `RQS::run` |
| `PACKET_BLE_L2CAP=off` | Disables `L2capServer` (phones fall back to GATT Slot-0 + Weave) |
| `PACKET_BLE_ADVERT=header\|dual\|full` | Selects `0xFEF3` receiver advert layout (`cli` defaults to `dual`; library defaults to `header` if unset) |
| `PACKET_BLE_SEND=off` | Disables `ble_discovery` during `RQS::discovery` |
| `PACKET_PREFER_BLE=on\|1` | Disables `MDnsDiscovery` during `RQS::discovery` |
| `PACKET_SEND_META=auto\|windows\|linux\|norole\|plain` | Controls outbound `ConnectionRequest.medium_metadata` & `ConnectionResponse.os_info` (`auto` uses `linux` client roles if `dnsmasq` is absent) |
| `PACKET_BLE_MAX_BYTES=<bytes>` | Overrides pure-BLE fallback cap when Wi-Fi upgrade fails (default `4194304` bytes = `4 MiB`) |
| `PACKET_BWU_LAN_PREF=off` | Disables declining the first `WIFI_DIRECT` / `WIFI_HOTSPOT` offer on BLE send |

---

## 5. System Prerequisites & Troubleshooting

### Linux Setup Checklist
```bash
# 1. Active daemons
sudo systemctl enable --now bluetooth NetworkManager

# 2. dnsmasq for PC-hosted off-LAN hotspot transfers
sudo pacman -S dnsmasq         # Arch Linux
# sudo apt install dnsmasq-base # Debian / Ubuntu

# 3. UFW rules (replace wlo1 if your Wi-Fi interface name differs)
sudo ufw allow 45333/tcp
sudo ufw allow in on wlo1 proto udp to any port 67
```

### Common Issues & Diagnostics
1. **Laptop doesn't appear on phone Quick Share sheet:**
   - Check no other `quickshare` instance is holding port `45333` or `hci0`: `pgrep -af quickshare`.
   - Confirm BlueZ has active `0xFEF3` adverts while `receive` is running:
     ```bash
     gdbus introspect --system --dest org.bluez --object-path /org/bluez/hci0 | grep -E 'ActiveInstances|Discoverable'
     ```
     You should see `Discoverable = true` and `ActiveInstances = 0x02` (`dual`) or `0x01` (`header`/`full`).
   - Test single-mode advertising without background BLE scanning:
     ```bash
     quickshare receive --no-ble-listener --advert-mode full
     quickshare receive --no-ble-listener --advert-mode header
     ```
2. **Off-LAN large transfer stalls or drops back to slow BLE:**
   - Verify `which dnsmasq` exists and `sudo ufw status` permits `45333/tcp` and `67/udp` on the Wi-Fi device (`nmcli -t -f DEVICE,TYPE device` should list a `:wifi` interface).
   - Run directly with `-v` or `RUST_LOG=rqs_lib=debug` outside the TUI alternate screen so you can inspect live `BWU`, `Hotspot`, `L2capServer`, and `BleClient` messages:
     ```bash
     RUST_LOG=rqs_lib=debug quickshare receive
     RUST_LOG=rqs_lib=debug quickshare send -y --to "Phone" /path/to/file
     ```
