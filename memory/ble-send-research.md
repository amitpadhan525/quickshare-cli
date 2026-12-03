# Off-LAN BLE Send (`early eof (SentPairedKeyResult)`) Research

## 1. Symptom & Failure Signature
When sending from Laptop (`ARCH`) to Android (`Amit's phone`) off-LAN over BLE L2CAP:
1. `BleClient` discovers `Amit's phone` (0xFEF3 full `0x48` advert, `visible = true`, dynamic L2CAP PSM e.g. `133`, `137`, `140`).
2. `BleClient` opens LE CoC (`dial_with_attempts`), exchanges `CMD_REQUEST_DATA_CONNECTION (0x03)` -> `CMD_RESPONSE_DATA_CONNECTION_READY (0x17)`, and sends `build_intro_frame()`.
3. `OutboundRequest` exchanges:
   - `ConnectionRequest` -> phone ACKs (`0x3c` = 60B for small `README.md`, `0x5e` = 94B for large payloads)
   - `Ukey2ClientInit` -> phone ACKs (`0x8f01` = 143B)
   - Phone sends `Ukey2ServerInit` -> laptop computes 4-digit PIN, sends `Ukey2ClientFinish` (`0x56` = 86B) + `ConnectionResponse(Accept)` (`0x15` = 21B) -> phone ACKs both
   - Phone sends `ConnectionResponse(Accept, peer os_info: Some(1))` -> laptop sends `PairedKeyEncryption` (2 chunks: `0xdd01` = 221B, `0x7b` = 123B) -> phone ACKs both
   - Phone sends `PairedKeyEncryption` (2 chunks) -> laptop decrypts/verifies HMAC, sends `PairedKeyResult(Unable)` (2 chunks: `0x8b01` = 139B, `0x7b` = 123B) -> phone ACKs both
4. **Failure:** ~225ms after ACKing `PairedKeyResult(Unable)` (~358–404ms after laptop processed phone's `PairedKeyEncryption` chunk 1), the phone sends L2CAP Weave control `SOCKET_CTRL_DISCONNECTION` (`0x0000000802...`). Phone never sends its `PairedKeyResult` and never receives `Introduction`, so no Accept prompt appears on the phone.

## 2. Exact Observed Log Timelines (`/home/amit/.local/state/quickshare/quickshare.log` & CLI output)

Every BLE Send attempt shows **two** notable invariants:
1. **~2.00s per phone frame** after `Ukey2ServerInit` (note: **Receive** at `05:54:38` also showed ~2.00s per phone frame from `ConnectionRequest` -> `Ukey2ClientInit` -> `Ukey2ClientFinish` -> `ConnectionResponse` -> `PKE 0` -> `PKE 1` -> `KeepAlive` -> `PairedKeyResult 0` -> `PairedKeyResult 1` -> `Introduction`, yet Receive did **not** disconnect and succeeded!).
2. **Disconnect locked to `SentPairedKeyResult` (~358–404ms after `SentPairedKeyResult`), totaling ~6.70–7.02s from CoC connect:**

| Run (UTC) | Payload | `mediums` / `os_info` / `status` | Connect | `Ukey2ServerInit` | `ConnResp` | `PKE 0` | `PKE 1` (`SentPairedKeyResult`) | `DISCONNECTION` | Delta after `PKE 1` | Total from Connect |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `05:28:14` | `.AppImage` (39.2 MiB) | `[5,8,3,10]` / Windows / `Some(0)` | `14.481` | `14.883` (`+0.40s`) | `16.775` (`+1.89s`) | `19.025` (`+2.25s`) | `20.960` (`+1.94s`) | `21.364` | **`+404ms`** | `6.88s` |
| `05:55:50` | `ubuntu.iso` (680 MiB) | `[5,8,3,10]` / Windows / `Some(0)` | `50.465` | `50.823` (`+0.36s`) | `52.715` (`+1.89s`) | `54.920` (`+2.20s`) | `56.809` (`+1.89s`) | `57.169` | **`+360ms`** | `6.70s` |
| `05:56:08` | `README.md` (2119 B) | `[10]` / Linux / `Some(0)` | `08.037` | `08.396` (`+0.36s`) | `10.286` (`+1.89s`) | `12.491` (`+2.20s`) | `14.472` (`+1.98s`) | `14.831` | **`+359ms`** | `6.79s` |
| `06:13:47` | `ubuntu.iso` (680 MiB) | `[5,8,3,10]` / Windows / `None` | `47.326` | `48.001` (`+0.68s`) | `49.666` (`+1.67s`) | `52.365` (`+2.70s`) | `53.985` (`+1.62s`) | `54.345` | **`+360ms`** | `7.02s` |
| `06:14:04` | `README.md` (2119 B) | `[10]` / Linux / `None` | `04.607` | `04.965` (`+0.36s`) | `06.857` (`+1.89s`) | `08.972` (`+2.12s`) | `11.042` (`+2.07s`) | `11.400` | **`+358ms`** | `6.79s` |

Notice what is **ruled out** by the `05:56:08` and `06:14:04` `README.md` runs:
- Not `os_info = Windows` shim (`os_info = Linux` failed identically)
- Not `medium_metadata` host/client role fields (`medium_metadata = None` failed identically)
- Not `mediums = [5, 8, 3, 10]` vs `[10]` (both failed identically)
- Not `ConnectionResponse.status = Some(0)` vs `None` (both failed identically)
- Not BWU / payload size (`2119 B` never starts BWU and failed identically)
- Not L2CAP transport ACKs (`BleClient` logged phone ACKs for every frame sent, up through both chunks of `PairedKeyResult(Unable)`)

## 3. Diff Audit vs `v0.3.0` (`35296e7` / `/usr/bin/quickshare`) & Upstream `open-quickshare`
- Audited `git diff 35296e7` across all 17 modified files (`cli/src/main.rs`, `cli/src/config.rs`, `core_lib/src/manager.rs`, `core_lib/src/hdl/ble_client.rs`, `core_lib/src/hdl/outbound.rs`, `core_lib/src/hdl/blea.rs`, `core_lib/src/hdl/ble.rs`, `core_lib/src/hdl/gatt.rs`, `core_lib/src/hdl/inbound.rs`, `core_lib/src/hdl/l2cap.rs`, `core_lib/src/utils.rs`, `core_lib/src/lib.rs`, etc.).
- On the small BLE-only (`README.md`) send path, **zero wire bytes changed** between `35296e7` (`/usr/bin/quickshare`) and `05:56:08` (`./quickshare` prior to removing `status: Some(0)`).
- Diffed against upstream `ignotusbucius/open-quickshare` (`main`):
  - `core_lib/src/hdl/outbound.rs` line 424 already had upstream's comment: `// Experiment knob for the paired-key-disconnect hunt: PACKET_SEND_META ...`
  - Only pre-consent difference in `outbound.rs` vs `ignotusbucius/open-quickshare` is `keep_alive_interval_millis: Some(10_000)` and `keep_alive_timeout_millis: Some(30_000)` on `ConnectionRequestFrame` (which also matched the earlier Go implementation `internal/session/outbound.go`, plus Go set `ConnectionMode: LEGACY`).
  - `inbound.rs` (`Receive`) sends the exact same `ConnectionResponse(Accept, Linux)`, `PairedKeyEncryption(6B rand, 72B rand)`, and `PairedKeyResult(Unable)` to `Amit's phone`, and `Amit's phone` accepted them cleanly in Receive.

## 4. Upstream `open-quickshare` Findings
From `https://raw.githubusercontent.com/ignotusbucius/open-quickshare/main/README.md` & `app_send.rs`:
1. **`README.md` FAQ — "Sending fails with 'The phone dropped the connection mid-handshake'":**
   - Documents a **~7 second** handshake abandonment by Android when the phone's Wi-Fi radio is on (forced on by the Quick Share receive screen) but **not connected to any Wi-Fi network**; continuous Wi-Fi scanning starves Bluetooth on the phone, slowing the handshake until the phone abandons it after ~7s before showing the prompt.
   - Receiving (`Phone -> Laptop`) is documented as unaffected because the phone drives that direction.
   - Notes leaving the phone on the receive screen for ~1 minute (so Wi-Fi scanning backs off) or associating Wi-Fi can mitigate it, and notes vendor differences (e.g., non-Pixel Quick Share implementations vs Pixel 9 Pro).
2. **`app_send.rs` comment:**
   - Notes starting/stopping the BLE stack per file churns BlueZ (advert register/unregister races slow the link until the phone's handshake timer fires).

## 5. Google `google/nearby` Reference Source Analysis
Checked directly against `https://raw.githubusercontent.com/google/nearby/main/...`:

1. **`sharing/paired_key_verification_runner.cc` (`OnReadPairedKeyEncryptionFrame`, `SendPairedKeyResultFrame`, `OnReadPairedKeyResultFrame`):**
   - Receiver runs `VerifyAuthTokenHashWithPrivateCertificates(*frame)` and `VerifyPairedKeyEncryptionFrame(*frame)`:
     - If `share_target_is_incoming_ && visibility_history_.visibility != DEVICE_VISIBILITY_EVERYONE`, `kUnable` is escalated to **`kFail`**.
     - If `visibility == DEVICE_VISIBILITY_HIDDEN`, escalated to **`kFail`**.
   - Calls `SendPairedKeyResultFrame(local_result)` (sets `status` and `os_type = os_type_` — wire `wire_format.proto` `PairedKeyResultFrame` has `optional Status status = 1; optional OSType os_type = 2;`).
   - Then reads peer's `PairedKeyResultFrame`, calls `ApplyResult(Convert(status))`, and invokes `OnIncomingConnectionKeyVerificationDone(verification_result_, os_type)`.
2. **`sharing/nearby_sharing_service_impl.cc` & `sharing/share_session.cc`:**
   - `OnIncomingConnection` parses `endpoint_info` via `Advertisement::FromEndpointInfo` (verifies `version` 0..=1, `has_device_name` bit 4 == 0, `device_type` bits 1..=3, 2B salt + 14B key hash, 1B name length + name, optional TLVs). Fixed `RemoteDeviceInfo::serialize()` in `core_lib/src/utils.rs:51` from `((device_type as u8) << 1) & 0b111` to `((device_type as u8) & 0x07) << 1`.
   - `ShareSession::ProcessKeyVerificationResult`: returns `true` (proceeds to wait for `Introduction`) for `kSuccess` and **`kUnable`**; returns `false` (triggers `session->Abort(kDeviceAuthenticationFailed)` -> disconnect) **only** for `kCancelled` or `kFail`.
3. **`connections/implementation/mediums/ble/ble_socket.cc` & `ble_packet.cc` & `ble_l2cap_packet.cc`:**
   - `BleL2capPacket` command handshake: `0x03` (`kRequestDataConnection`) -> `0x17` (`kResponseDataConnectionReady`).
   - Control frames begin with `00 00 00` + protobuf `SocketControlFrame`:
     - `INTRODUCTION` (type 1): `service_id_hash`, `socket_version = V2 (2)`
     - `DISCONNECTION` (type 2): `service_id_hash`
     - `PACKET_ACKNOWLEDGEMENT` (type 3): `service_id_hash`, `received_size`
   - **Root-cause wire calculation verified against `quickshare.log:16823-16843`:** Android GmsCore's `PACKET_ACKNOWLEDGEMENT` `received_size` counts the full `[svc_hash(3)][u32 len(4)][OfflineFrame]` BLE packet length (`msg.len()`), **not** `msg.len() - 3`:
      - `ConnectionResponse` (`Accept` + `OsInfo::Linux`): `14` B protobuf + `4` B inner length + `3` B `SVC_HASH` = `21` B (`0x15`); Android ACKed `000000080322070a03fc9f5e1015`.
      - `ConnectionRequest` (`README.md`, `mediums=[10]`): `53` B protobuf + `4` B + `3` B = `60` B (`0x3c`); Android ACKed `103c`.
      - `PairedKeyResult(Unable)` chunk 1 (`body: []`): `116` B protobuf + `4` B + `3` B = `123` B (`0x7b`); Android ACKed `107b`.
      - Because `ble_client.rs` (`bridge`) and `l2cap.rs` (`serve_weave_messages`) previously sent `build_ack_frame(msg.len() - 3)`, every Phone -> Laptop frame left 3 bytes unacknowledged, stalling GmsCore flow control by ~2.00s (`1.89s–2.11s`) per frame until Android's ~7s send handshake abandonment (`6.70s–7.02s`).

## 6. Post-Fix Verification & Diagnostic Steps
1. **Applied fixes (`12:26–12:31 +05:30`):**
   - `core_lib/src/hdl/ble_client.rs`: changed L2CAP `bridge` ACK from `build_ack_frame(msg.len() - 3)` to `build_ack_frame(msg.len())`, and added `PACKET_ACK` (`&build_ack_frame(msg.len())[4..]`) to `dial_gatt_weave`.
   - `core_lib/src/hdl/l2cap.rs`: changed inbound L2CAP `serve_weave_messages` ACK from `build_ack_frame(msg.len() - 3)` to `build_ack_frame(msg.len())`.
   - `core_lib/src/utils.rs`: fixed `RemoteDeviceInfo::serialize` bitmask from `((self.device_type.clone() as u8) << 1) & 0b111` to `((self.device_type.clone() as u8) & 0x07) << 1`.
2. **Test live off-LAN Send against phone:** Run `./quickshare send <file>` (with Wi-Fi/LAN disconnected or `--ble`) and inspect `/home/amit/.local/state/quickshare/quickshare.log` to confirm the 2.00s Phone -> Laptop frame stalls are gone and the `Introduction` + Accept prompt appear on the phone.
3. **If still timing out after the ACK fix:** Note `ignotusbucius/open-quickshare` `README.md` documents a separate Android-side ~7s drop when phone Wi-Fi scanning starves Bluetooth, as well as `BleAdvertiser` register/unregister churn (`app_send.rs`) during `RQS::stop_discovery()` — test leaving the phone on Quick Share Receive first or testing GATT Weave (`dial_gatt_weave`) vs L2CAP CoC. (Note: `adb` is disallowed.)
