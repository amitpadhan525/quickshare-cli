# Implemented Fixes, Logging & UI Changes (vs `35296e7` / `v0.3.0`)

Summary of verified working-tree modifications currently built into `./quickshare` (`Dec 3 12:31`):

## 1. BLE Recipient Discovery & Target Resolution
- **`cli/src/main.rs` (`run_send`, `collect_endpoints`):**
  - Removed `timeout_secs.min(6)` scan truncation so full `scan_timeout_seconds` (bumped `5s -> 10s` in `cli/src/config.rs`) is honored.
  - Added 3s early-pull after first discovery in interactive/CLI send scan (`2s` grace if BLE matches first so Wi-Fi mDNS sibling can arrive if on LAN).
  - Sorted candidates by transport preference (`Wi-Fi` first unless `--ble`).
- **`core_lib/src/hdl/ble_client.rs`:**
  - Supports `15/17B` Nearby Connections v2 header adverts (`decode_receiver_header`, `resolve_header_l2cap`, `resolve_header_gatt`, `header_cache`) and `dial_gatt_weave` fallback when `target.psm` is `None`.
  - Sorted pending header probes to prioritize live + L2CAP-PSM targets before slow GATT-only targets; shortened `scan_window` `DISCOVERY_PAUSE` (`2s -> 1s`) and tightened deadline clamp (`1800ms`) + probe timeouts (`2500ms`/`2000ms`).
  - Re-polls `adapter.device_addresses()` at window end to catch BlueZ `PropertiesChanged` updates without `DeviceAdded`.
  - Extracted `read_qs_service_data` and `emit_ble_endpoint`.
  - **Verified in `quickshare.log`:** `Amit's phone` (`psm=Some(133)` / `Some(137)`) discovered within `1–2s`.

## 2. Bandwidth Upgrade, Hotspot & Off-LAN Receive (`Phone -> Laptop`)
- **`core_lib/src/utils.rs`:**
  - Added `is_phone_usb_tether` (filters `rndis_host`, `ipheth`, and multi-interface `cdc_ncm`/`cdc_ether` phone gadgets) and expanded `is_virtual_iface` prefixes so `local_ipv4()` ignores USB-tether/virtual NICs and prefers `wl*` Wi-Fi interfaces.
- **`core_lib/src/manager.rs`:**
  - Spawned `OutboundRunner::connect` via `tokio::spawn` so `TcpServer::run` continues servicing `tcp_listener.accept()` for hosted `BwuRouter` upgrades (`peek_bwu_intro` + `set_nodelay(true)`).
- **`core_lib/src/hdl/blea.rs` & `core_lib/src/hdl/ble.rs`:**
  - Default `PACKET_BLE_ADVERT` mode switched to `header` (15/17B legacy header + L2CAP/GATT Slot-0 fetch) with `dual` falling back to `0x41` if extended adv fails.
  - Added `BleAdvertPauseGuard` so `ReceiverAdvertiser` and `BleListener` pause during active hotspot transfers (2.4 GHz Wi-Fi/BT coexistence), plus 4s initial `BleListener` delay and `SCAN_WINDOW 2s / SCAN_PAUSE 12s`.
- **`core_lib/src/hdl/outbound.rs`:**
  - Changed `pending_bwu` to `VecDeque`, added `bwu_lan_failed`, bumped `BWU_OFFER_TIMEOUT` (`12s -> 20s`) and `BWU_RETRY_WAIT` (`15s -> 20s`), preferred `WifiHotspot` over `WifiDirect` when peer supports both, added `set_nodelay(true)` on upgraded TCP sockets.
  - **Note on `status: Some(0)`:** Removed deprecated `status: Some(0)` on `ConnectionResponseFrame` (`outbound.rs:614`) during protocol debugging; did not change the `SentPairedKeyResult` disconnect.

## 3. Persistent Rotating Log File & Noise Reduction
- **`cli/src/config.rs` & `cli/src/main.rs`:**
  - Added `resolve_log_path()` (`~/.local/state/quickshare/quickshare.log`, or `$QUICKSHARE_LOG`, rotating at 4 MiB to `.1`).
  - Dual-layer tracing: file layer always logs `DEBUG` (`TRACE` with `-v`); console layer defaults to `OFF` unless `-v` or `RUST_LOG` is set (written via `tui::tui_safe_log_writer` on `stderr`).
- **`core_lib/src/hdl/inbound.rs` & `core_lib/src/hdl/ble_client.rs`:**
  - Lowered per-64KB `PayloadType::File` / `SecureMessage` logs in `inbound.rs` to `trace!`.
  - Added `debug!` logs for `INTRODUCTION` / Weave control frames in `ble_client.rs:bridge`.

## 4. TUI & Progress Bar Polish (`cli/src/tui.rs`, `cli/src/main.rs`)
- Added `ProgressTracker` (`\x1b[2K\r`, 22-char Unicode bar, EMA speed, `MM:SS` ETA, completion summary).
- Cleaned device picker labels (replaced raw MAC/PSM/`Unknown` strings with clean transport/device labels in TUI), dynamic `toolbar_row`/`btn_row` hitboxes, streamlined file manager toolbar & Settings menu (instant toggles for `Auto-Accept`, `Save Received Text`, cycle for `Device Type`).

## 5. BLE L2CAP Flow-Control ACK & DeviceType Serialization (`12:26–12:31 +05:30`)
- **`core_lib/src/hdl/ble_client.rs` (`bridge`, `dial_gatt_weave`):**
  - Changed L2CAP `bridge` `PACKET_ACKNOWLEDGEMENT` from `build_ack_frame(msg.len() - 3)` to `build_ack_frame(msg.len())` so Android GmsCore's full `[svc_hash(3)][u32 len(4)][OfflineFrame]` packet length is acknowledged instead of leaving 3 bytes unacked (which caused a `~2.00s` stall per frame and the `~7s` send handshake drop).
  - Added `PACKET_ACK` (`&build_ack_frame(msg.len())[4..]`) transmission in `dial_gatt_weave`.
- **`core_lib/src/hdl/l2cap.rs` (`serve_weave_messages`):**
  - Changed inbound L2CAP `serve_weave_messages` `PACKET_ACKNOWLEDGEMENT` from `build_ack_frame(msg.len() - 3)` to `build_ack_frame(msg.len())`.
- **`core_lib/src/utils.rs` (`RemoteDeviceInfo::serialize`):**
  - Fixed bitmask bug from `((self.device_type.clone() as u8) << 1) & 0b111` to `((self.device_type.clone() as u8) & 0x07) << 1`.

## 6. Verification Run (`2026-12-03 12:31 +05:30`)
- `cargo test --workspace`:
  - `quickshare`: 5 passed, 0 failed
  - `rqs_lib`: 22 passed, 0 failed
- `cargo build --release --bin quickshare`:
  - Binary installed atomically to `./quickshare` (`8,715,280` B, `Dec 3 12:31`).
- **Pending:** Live off-LAN Send verification against `Amit's phone` after the `12:31` build.
