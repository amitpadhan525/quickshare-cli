# Implementation Notes

## Phase 1: Transport Abstraction

### What was implemented
- Added [internal/session/transport.go](internal/session/transport.go): `Medium`, `IsLowBandwidthMedium`, `Transport` interface (`io.ReadWriteCloser`, deadline setters, `Medium()`, `RemoteLabel()`, `LocalIP()`, `CloseWrite()`), `NewNetConnTransport` (safe no-op `CloseWrite()` when half-close is unsupported, adapter-edge medium inference), and `NewPrefixedTransport`.
- Migrated `wireConn`, `HandleInbound`, `SendOutbound`, and `upgradeState` in [internal/session/common.go](internal/session/common.go), [inbound.go](internal/session/inbound.go), [outbound.go](internal/session/outbound.go), and [upgrade.go](internal/session/upgrade.go) to `Transport`.
- Wrapped sockets at the boundary in [cmd/quickshare/receive.go](cmd/quickshare/receive.go), [cmd/quickshare/send.go](cmd/quickshare/send.go), and [internal/session/session_test.go](internal/session/session_test.go).

### Protocol / Reference Citations
- Length-prefixed `OfflineFrame` framing: [proto/offline_wire_formats.proto](proto/offline_wire_formats.proto) and [internal/protocol/framing.go](internal/protocol/framing.go#L12-L51).
- Medium separation matching `ConnectionRequestFrame.Medium`: [proto/offline_wire_formats.proto](proto/offline_wire_formats.proto#L74-L89).

---

## Phase 2: BlueZ BLE Advertising & Scanning

### What was implemented
- Receiver advertising (`0xFEF3`) & FastInit wake-up (`0xFE2C`) over `org.bluez.LEAdvertisingManager1` and `org.bluez.GattManager1` in [internal/ble/ble_linux.go](internal/ble/ble_linux.go), [internal/ble/payload.go](internal/ble/payload.go), and [internal/ble/weave_linux.go](internal/ble/weave_linux.go):
  - Full `0x48` extended advertisement + 15/17-byte `0x41`/`0x51` header with 80-bit NearbySharing Murmur3 Bloom filter and FNV-1a deduplication hash.
  - Connectable `peripheral` instances (`Discoverable: true`), `uint32` `MinInterval`/`MaxInterval` with BlueZ `-E` fallback, and post-disconnect instance cycling.
  - All-zero BR/EDR MAC (`IncludeBTMAC: false`) so Android prefers pairing-free BLE Weave / BLE L2CAP over Classic BT pairing prompts.
  - GATT Slot-0 (`00000000-0000-3000-8000-000000000000`) plus Nearby Weave write (`00000100-0004-1000-8000-001a11000101`) & notify (`00000100-0004-1000-8000-001a11000102`) characteristics.
- Scanner (`ScanPeers`) in [internal/ble/ble_linux.go](internal/ble/ble_linux.go) decodes full/fast `0xFEF3` advertisements and falls back to GATT Slot-0 reads for 15/17-byte headers, upgrading cached entries when live RSSI arrives.
- Added `--ble` and `--ble-debug` flags (raw TX/RX hex frame logging via `ble.SetDebugLogger`) in [cmd/quickshare/discover.go](cmd/quickshare/discover.go), [cmd/quickshare/receive.go](cmd/quickshare/receive.go), and [cmd/quickshare/send.go](cmd/quickshare/send.go), plus table-driven parser tests in [internal/ble/ble_test.go](internal/ble/ble_test.go).

### Protocol / Reference Citations
- `0xFEF3` Nearby v2 header, extended bit (`0x10`), MurmurHash3_x64_128 Bloom filter, and `0xFE2C` FastInit service UUID: Google `nearby` (`ble_advertisement.cc`, `ble_advertisement_header.cc`), `Martichou/rquickshare` (`rqs_lib::hdl::blea`), and `open-quickshare` (`blea.rs`, `ble_client.rs`, `gatt.rs`).

---

## Phase 3: Bluetooth Transport Handshake (UKEY2 + Introduction)

### What was implemented
- Three Bluetooth transports wrapped into `session.Transport`:
  1. **BLE GATT Weave** ([internal/ble/weave.go](internal/ble/weave.go), [weave_linux.go](internal/ble/weave_linux.go)): Weave control/fragmentation + `SOCKET_CTRL_INTRODUCTION` / `SOCKET_CTRL_PACKET_ACK`.
  2. **BLE L2CAP CoC** ([internal/bt/ble_l2cap.go](internal/bt/ble_l2cap.go), [ble_l2cap_linux.go](internal/bt/ble_l2cap_linux.go)): GmsCore `u32`-framed `[0x03]->[0x17]` and direct `[fc 9f 5e]` dialects, async FIFO packet ACKs (`ackLoop`), local adapter MAC bind, stale ACL `Disconnect()` + `ENOTCONN` retries, and bare C++ fallback.
  3. **Classic RFCOMM fallback** ([internal/bt/bt_linux.go](internal/bt/bt_linux.go), [agent_linux.go](internal/bt/agent_linux.go)): BlueZ `Profile1` + `Agent1` auto-accept.
- Drives standard `UKEY2ClientInit/ServerInit/ClientFinish` ([internal/ukey2/ukey2.go](internal/ukey2/ukey2.go)), `ConnectionRequest` / `ConnectionResponse` (`OsInfo_WINDOWS` on off-LAN BLE links), `PairedKeyEncryption` / `PairedKeyResult`, and `Introduction` over `session.Transport`.

### Protocol / Reference Citations
- Nearby `Ukey2Message` (`P256_SHA512`, `AES_256_CBC-HMAC_SHA256`), `ConnectionRequestFrame`, `ConnectionResponseFrame`: [proto/ukey.proto](proto/ukey.proto) and [proto/offline_wire_formats.proto](proto/offline_wire_formats.proto#L71-L210).
- Sharing `Frame`, `PairedKeyEncryptionFrame`, `PairedKeyResultFrame`, `IntroductionFrame`, `ConnectionResponseFrame`: [proto/wire_format.proto](proto/wire_format.proto).

---

## Phase 4: Bandwidth Upgrade Negotiation & NetworkManager Hotspot / Direct

### What was implemented
- [internal/session/upgrade.go](internal/session/upgrade.go) & [internal/session/common.go](internal/session/common.go):
  - Handles incoming `UPGRADE_PATH_AVAILABLE` (`WIFI_LAN`, `WIFI_HOTSPOT`, `WIFI_DIRECT` including IPv6 link-local and `192.168.49.1` fallback) and `UPGRADE_PATH_REQUEST` (`WIFI_HOTSPOT` & `WIFI_DIRECT`), plus outgoing LAN/Hotspot/Direct offers with channel frequency lookup.
  - Sends plaintext `CLIENT_INTRODUCTION` (echoing `supports_disabling_encryption`), awaits `CLIENT_INTRODUCTION_ACK`, exchanges `LAST_WRITE_TO_PRIOR_CHANNEL` / `SAFE_TO_CLOSE_PRIOR_CHANNEL` under prior UKEY2 encryption, sends best-effort plaintext `DISCONNECTION` on the prior channel, switches `wireConn` atomically, and disables UKEY2 encryption on WPA2 upgraded channels when `supports_disabling_encryption == true`.
  - Defers receiver-hosted SoftAP until after user consent (`consentGate` / `onConsentAccepted`).
- [internal/wifi/wifi_linux.go](internal/wifi/wifi_linux.go) & [wifi_parse.go](internal/wifi/wifi_parse.go):
  - `ConnectTemporary` joins phone-hosted WPA2 SSIDs (including hidden SSIDs) via `nmcli` with rescan retries and DHCP IPv4 polling, then deletes the temporary profile and restores the prior `prevUUID` Wi-Fi connection on cleanup.
  - `StartHotspot` creates `DIRECT-XX-quickshare` on 2.4 GHz `bg` band (`con-name quickshare-hotspot`), reads operating MHz via `iw dev <iface> info`, and restores prior Wi-Fi on cleanup.
- Added wire-byte table-driven tests in [internal/session/upgrade_test.go](internal/session/upgrade_test.go) and NM/`iw` parser tests in [internal/wifi/wifi_test.go](internal/wifi/wifi_test.go).

### Protocol / Reference Citations
- `BandwidthUpgradeNegotiationFrame`, `UpgradePathInfo` (`WifiHotspotCredentials`, `WifiDirectCredentials`, `WifiLanSocket`, `UpgradePathRequest`), `ClientIntroduction`, `ClientIntroductionAck`: [proto/offline_wire_formats.proto](proto/offline_wire_formats.proto#L212-L370).
- Role-switch (`UPGRADE_PATH_REQUEST` `WIFI_DIRECT`), LAN-preference backoff, and `supports_disabling_encryption` behavior: `open-quickshare` (`outbound.rs`, `inbound.rs`, `hotspot.rs`).

---

## Phase 5: Fallback, Hardening & Systemd User Service

### What was implemented
- Automatic fallback to Bluetooth-only completion (`3 KB` `lowBandwidthFileChunkSize` chunk cap in [internal/session/outbound.go](internal/session/outbound.go)) when Wi-Fi upgrade fails or times out, verified end-to-end by `TestEndToEndFallbackToBluetoothWhenUpgradeFails` in [internal/session/upgrade_test.go](internal/session/upgrade_test.go).
- Added bounded `maxHotspotRetries = 2` on `UPGRADE_FAILURE` in [internal/session/upgrade.go](internal/session/upgrade.go) and clean timer/cleanup teardown on context cancellation.
- Added user-level systemd service [packaging/systemd/quickshare.service](packaging/systemd/quickshare.service) and installed it in [packaging/deb/build-deb.sh](packaging/deb/build-deb.sh).

### Still Unverified
- Live over-the-air end-to-end phone transfers (off-LAN Phone -> Laptop and Laptop -> Phone) have not been executed against a physical phone from this session.
- If `ufw` is active on your laptop (`systemctl is-active ufw` -> `active`), unsolicited incoming hotspot TCP connections on port `45333` require `sudo ufw allow 45333/tcp`.

---

## Off-LAN Bug Fixes (Live Air Capture + BlueZ/Upgrade Audit)
- [internal/ble/payload.go](internal/ble/payload.go): Fixed `ParseReceiverServiceData` for real Android `0x4a` fast BLE advertisements (omits the 3-byte `service_id_hash`, placing `EndpointID` at offset `1` per `open-quickshare/ble_client.rs#L88-L115`), and guarded PSM extraction (`!isFast`) so trailing TLV bytes on fast beacons cannot fabricate a fake L2CAP PSM. Verified against captured live air bytes in `TestParseFastAdvWithoutServiceHashAndTrailingNonPSM`.
- [internal/ble/ble_linux.go](internal/ble/ble_linux.go): Retried `registerSet()` on transient BlueZ `RegisterAdvertisement` failures (such as `Failed (0x03)` on 2-slot controllers) during advertisement cycling instead of abandoning receiver BLE adverts.
- [internal/bt/ble_l2cap_linux.go](internal/bt/ble_l2cap_linux.go): Resolved `localAdapterMAC()` in `ListenBLEL2CAP` when callers pass `[6]byte{}`, matching `open-quickshare/l2cap.rs#L139-L143`.
- [internal/session/common.go](internal/session/common.go) & [internal/session/upgrade.go](internal/session/upgrade.go): Guarded `offerLocalHotspotUpgrade` against `u.inFlight` / `wc.isUpgraded()` so deferred consent (`consentGate`) cannot start a competing local SoftAP after a peer Wi-Fi Direct / Hotspot upgrade is already in progress or active (`TestConsentGateSkipsLocalHotspotWhenAlreadyUpgraded`).
