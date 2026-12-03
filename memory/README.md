# QuickShare CLI — Project Memory & Research Index

Last updated: `2026-12-03 12:31 +05:30`

## 1. Repository & Binary State
- **Workspace root:** `/home/amit/github/quickshare-cli`
- **Base commit (`HEAD` / `v0.3.0`):** `35296e7` (`Merge pull request #1 from amitpadhan525/rust/open-quickshare-cli`, `2026-12-02 21:14:13 +0530`)
- **System binary (untouched `v0.3.0`):** `/usr/bin/quickshare` (`6,668,600` bytes, `Dec 2 21:53`)
- **Local built binary (working tree):** `./quickshare` (`8,715,280` bytes, `Dec 3 12:31`)
- **Modified tracked files (`git status --short`):** 17 files across `cli/` and `core_lib/` (see `fixes-and-ui-notes.md`).
- **Untracked directories:** `docs/` (protocol/architecture documentation created `Dec 2 23:03`), `memory/` (this research & session memory).
- **Config file:** `~/.config/quickshare/config.json` (`device_name = "ARCH"`, `device_type = "laptop"`, `download_dir = "/home/amit/quickshare"`, `port = 45333`, `auto_accept = false`, `scan_timeout_seconds = 10`, `qr_timeout_seconds = 120`, `save_received_text = false`, `beta_offline_transport = true`, `verbose = false`)
- **Rotating log file:** `/home/amit/.local/state/quickshare/quickshare.log` (overrideable via `QUICKSHARE_LOG`, rotates at 4 MiB to `.1`)

## 2. Observed Environment & Constraints
- **Network state observed during debugging:**
  - `wlo1` (Wi-Fi): `disconnected`
  - `enp3s0f3u2i1` (`10.81.127.186/24`, `cdc_ncm` phone USB tether): `UP`
  - Bluetooth `hci0` (`94:BB:43:3A:06:4C`): `Powered: yes`; paired devices in `bluetoothctl`: `Biswajit S23` (`40:DE:24:FA:4E:36`) and `Boult Audio Airbass` (target phone `Amit's phone` is unbonded).
- **Hard constraint from user:** Do **not** run `adb` or request `adb` permission. Do **not** direct the user to retry over LAN when off-LAN BLE/Hotspot is requested.

## 3. Current Functional Status
- **BLE Discovery (`Laptop -> Phone` scan):** **Working** — `Amit's phone` (`psm=Some(133)` / `Some(137)`) discovered cleanly within `1–2s` after discovery window & probe ordering fixes.
- **Off-LAN Receive (`Phone -> Laptop` over BLE L2CAP + Hotspot BWU):** **Working** — verified in `quickshare.log` (`05:54:33–05:55:31`, hotspot `FILE-TRANSFER-z9`, 680 MiB file transferred cleanly).
- **Off-LAN Send (`Laptop -> Phone` over BLE L2CAP):** **Fix implemented & built (`12:31`); awaiting live phone verification.** Root cause identified via `google/nearby` + `quickshare.log` byte audit: both `ble_client.rs` and `l2cap.rs` were sending `build_ack_frame(msg.len() - 3)`, leaving 3 bytes unacknowledged on every Phone -> Laptop BLE packet (`ConnectionRequest`, `ConnectionResponse`, `PairedKeyResult`), triggering GmsCore's `2.00s` flow-control stall per frame and the ~6.7–7.0s handshake drop at `SentPairedKeyResult`. Fixed to `build_ack_frame(msg.len())` (plus `PACKET_ACK` added to `dial_gatt_weave`, and `RemoteDeviceInfo::serialize` bitmask fixed in `utils.rs`).
- **Test suite (`cargo test --workspace`):** **Passing** (`quickshare`: 5 passed, `rqs_lib`: 22 passed, 0 failed).

## 4. Files in This Folder
- [`ble-send-research.md`](./ble-send-research.md) — Deep protocol & timing forensics on the `early eof (SentPairedKeyResult)` BLE Send failure, `google/nearby` C++ reference analysis, upstream `ignotusbucius/open-quickshare` findings, and git diff verification.
- [`fixes-and-ui-notes.md`](./fixes-and-ui-notes.md) — Inventory of all fixes, logging, protocol cleanup, and TUI improvements currently in the working tree relative to `35296e7`.
