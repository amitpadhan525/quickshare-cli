# Wire Protocol, BLE Advertising & Cryptography Internals

This document details the low-level formats, UUIDs, constants, and cryptographic derivations implemented in `core_lib`.

---

## 1. mDNS Service Advertisement & Parsing

- **Service Type:** `_FC9F5ED42C8A._tcp.local.` (`core_lib/src/hdl/mdns.rs`, `mdns_discovery.rs`)
- **Port:** Default `45333` (`HOTSPOT_TCP_PORT`) or ephemeral (`0`)
- **Instance / Host Name (`gen_mdns_name` in `core_lib/src/utils.rs`):**
  ```text
  base64url_nopad([ 0x23, endpoint_id[4], 0xFC, 0x9F, 0x5E, 0x00, 0x00 ])
  ```
  - `0x23`: Version (`1`) | PCP (`0x03`, `kP2pClusterPcp`)
  - `FC 9F 5E`: First 3 bytes of `SHA-256("NearbySharing")` (`SVC_HASH`)
- **TXT Property `n` (`gen_mdns_endpoint_info`):**
  ```text
  base64url_nopad([ flags(1B), ENDPOINT_IDENTITY(16B), name_len(1B), utf8_name(N bytes) ])
  ```
  - `flags(1B)`: `(device_type & 0x07) << 1` (`Unknown=0`, `Phone=1`, `Tablet=2`, `Laptop=3`; bit `4` `0x10` = hidden/contacts visibility)
  - `ENDPOINT_IDENTITY(16B)`: Random per-process salt/identity shared verbatim with BLE `0xFEF3`
- **IPv4 Auto-Registration:** `enable_addr_auto(AddrType::V4)`; `MDnsDiscovery` rejects self-addresses via `is_not_self_ip()` and verifies reachability with `TcpStream::connect`.

---

## 2. BLE Service UUIDs & Packet Layouts

### A. Sender Wakeup Beacon (`0xFE2C` FastInit)
Emitted by `BleAdvertiser` (`core_lib/src/hdl/blea.rs`) as a `Broadcast` advertisement during `discover` / `send`:
- **Service UUID:** `0xFE2C`
- **Payload (24 bytes):** Fixed Google Nearby FastInit `SERVICE_DATA` alerting nearby `BleListener` / Android devices that a sender is nearby.

### B. Receiver Beacon (`0xFEF3` Nearby Connections BLE v2)
Emitted by `ReceiverAdvertiser` (`core_lib/src/hdl/blea.rs`) with `Type::Peripheral`, `discoverable = true`, and `min_interval = 100ms`, `max_interval = 150ms` (with automatic fallback to BlueZ defaults if experimental D-Bus interval properties are rejected):

#### 1. Full Extended Advertisement (`receiver_service_data`, `mode=full` or `dual` instance #1, & GATT Slot-0)
```text
[0x48]                      1B  version(2)<<5 | socket_version(2)<<? | fast=0
[FC 9F 5E]                  3B  SVC_HASH ("NearbySharing")
[data_len]                  4B  u32 big-endian length of Offline Advertisement
  ├── [0x23]                1B  version=1 | pcp=3
  ├── [FC 9F 5E]            3B  SVC_HASH
  ├── [endpoint_id]         4B  matches mDNS endpoint_id
  ├── [einfo_len]           1B
  ├── [einfo]               N   flags(1B) | ENDPOINT_IDENTITY(16B) | name_len(1B) | utf8_name
  └── [00 00 00 00 00 00 00 00]  8B  all-zero BT MAC(6) + extra(2) (prevents phones trying BR/EDR RFCOMM)
[device_token]              2B  random per-process token
[extra_mask]                1B  0x01 if L2CAP PSM present, else 0x00
[l2cap_psm]                 2B  (optional) u16 big-endian dynamic L2CAP PSM
```

#### 2. Legacy Header Advertisement (`build_advertisement_header`, `mode=header` or `dual` instance #2, 15B or 17B)
Fits inside the 31-byte legacy BLE advertising packet:
```text
[version_byte]              1B  (2 << 5) | (extended_on_air ? 0x10 : 0x00) | 1_slot
                                -> 0x41 (header-only) or 0x51 (extended full advert also on air)
[bloom_filter]             10B  80-bit Bloom filter populated with random 128B dummy id + "NearbySharing"
[advertisement_hash]        4B  chained SHA-256[:4] cache key over dummy id and slot-0 payload
[l2cap_psm]                 2B  (optional) u16 big-endian L2CAP PSM
```
- **Bloom Filter Hashing (`bloom_positions`):** Uses canonical `MurmurHash3 x64_128` (low 64 bits split into `hash1: i32` and `hash2: i32`), probing 5 positions `(hash1 + i * hash2)` (bit-flipped `~x` if negative) modulo `80` bits, setting `bytes[p / 8] |= 1 << (p % 8)`.

#### 3. Inbound Fast / Background Beacon Decoding (`decode_receiver_advert` in `ble_client.rs`)
Supports decoding both Android receive-screen `full` (`sd[0] >> 5 == 2`, `fast == 0`) and idle `fast` (`sd[0] & 0x02 != 0`) `0xFEF3` advertisements when scanning phones for outbound sends.

---

## 3. BlueZ GATT Server (`0xFEF3`) & Weave Framing (`gatt.rs`)

Used when phones scan the legacy header (`0x41`/`0x51`) and connect over GATT instead of direct L2CAP CoC:

| Attribute | UUID | Properties / Role |
| --- | --- | --- |
| **GATT Service** | `0xFEF3` (`0000fef3-...`) | Primary Nearby Connections service |
| **Adv Slot 0** | `00000000-0000-3000-8000-000000000000` | Read — returns full `receiver_service_data` bytes |
| **Weave ToPeripheral** | `00000100-0004-1000-8000-001a11000101` | Write (`WithoutResponse` / `Request`) — inbound packets (phone → PC) |
| **Weave FromPeripheral** | `00000100-0004-1000-8000-001a11000102` | Notify — outbound packets (PC → phone) |

- **Weave Packet Header:**
  - `WEAVE_CONTROL (0x80)`: Control frames (`WEAVE_CMD_CONN_REQUEST = 0`, `WEAVE_CMD_CONN_CONFIRM = 1`, `WEAVE_CMD_ERROR = 2`, protocol version `1`)
  - `WEAVE_FIRST_BIT (0x08)` / `WEAVE_LAST_BIT (0x04)`: Fragment reassembly across ATT MTU
  - `WEAVE_COUNTER_MASK (0x70)`: 3-bit packet sequence counter
- **BLE Socket Demux Inside Reassembled SDU:**
  - `[00, 00, 00, <SocketControlFrame>]`: Control messages (`1 = INTRODUCTION`, `2 = DISCONNECTION`, `3 = PACKET_ACK`)
  - `[FC, 9F, 5E, <entry>]`: Payload entries (`[u32 BE len][OfflineFrame]` passed to/from `InboundRequest`)
- **Timeouts:** `HANDSHAKE_TIMEOUT = 15s`, `LIVENESS_TICK = 2s`, `IDLE_LIMIT = 120s`, `EVICT_TIMEOUT = 2s`.

---

## 4. BLE L2CAP CoC Dialects (`l2cap.rs` & `ble_client.rs`)

- **Socket Parameters:** `Socket::<Stream>::new_stream()`, `SecurityLevel::Low` (`key_size: 0`, unbonded), `RECV_MTU = 4096`, bound to adapter address (`AddressType::LePublic`, dynamic server PSM `0`).
- **Incoming Dialect Sniffing (`L2capServer::serve_connection`):**
  1. `u32`-BE framed GmsCore BLE socket (`head[0..2] == 0x00 0x00`): Handles either Weave-style `[00 00 00 | FC 9F 5E]` frames directly or framed `BleL2capPacket` commands (`CMD_REQUEST_DATA_CONNECTION = 3` → `CMD_RESPONSE_DATA_CONNECTION_READY = 23`), followed by `build_intro_frame()` (`SocketControlFrame` type `1`, service hash `FC 9F 5E`, socket version `2`).
  2. `u16`-BE / bare `BleL2capPacket` commands (`1 = REQUEST_ADVERTISEMENT`, `2 = FINISH`, `3 = DATA_CONNECTION`, responses `21`, `22`, `23`).
- **Flow Control (`PACKET_ACK`):** `build_ack_frame(acked)` sends `[u32 len][00 00 00][08 03 22 <sublen> 0a 03 fc 9f 5e 10 <varint acked>]` for every consumed service-hash payload so GmsCore's sender window does not stall.
- **Outbound Dialing (`ble_client.rs`):**
  - `CONNECT_TIMEOUT = 6s`, `HANDSHAKE_TIMEOUT = 10s`, `GHOST_WAIT = 6s`.
  - Validates immediate `connect()` by writing `CMD_REQUEST_DATA_CONNECTION` with up to 12 `ENOTCONN` retries (`300ms` apart) before awaiting `CMD_RESPONSE_DATA_CONNECTION_READY`.

---

## 5. Frame Wire Format, UKEY2 Crypto & `TransferState`

All frames after transport setup (over TCP or bridged L2CAP/Weave) are prefixed with a 4-byte big-endian length (`SANE_FRAME_LENGTH = 5 MiB`).

### UKEY2 Authentication & Session Keys (`ukey.proto`, `utils.rs`, `inbound.rs`, `outbound.rs`)
1. **Commitment & Key Exchange (`P256Sha512`):**
   - Client sends `Ukey2ClientInit` (`SHA-512` commitment over `Ukey2ClientFinished` + NIST P-256 `GenericPublicKey`, `next_protocol = "AES_256_CBC-HMAC_SHA256"`).
   - Server sends `Ukey2ServerInit` (32-byte random + P-256 public key).
   - Client sends `Ukey2ClientFinished`.
   - Coordinates are validated/normalized onto the P-256 curve via `p256_coordinate` / `p256_public_key`.
2. **ECDH + HKDF Key Derivation:**
   - `derived_secret = SHA-256(ECDH(priv, peer_pub))`, `info = client_init_bytes || server_init_bytes`.
   - **4-digit auth PIN:** `HKDF-SHA256(salt="UKEY2 v1 auth", ikm=derived_secret, info)` → `to_four_digit_string()` (`% 9973` base-31 Java-signed byte hash).
   - **Master secret:** `HKDF-SHA256(salt="UKEY2 v1 next", ikm=derived_secret, info)`.
   - Split via fixed salts into `d2d_client` & `d2d_server`, then expanded with `"ENC:2"` (`32B AES-256-CBC` key) and `"SIG:1"` (`32B HMAC-SHA256` key) for each direction.
3. **Encrypted Envelope:** `SecureMessage { header_and_body: HeaderAndBody { header (AES256-CBC + random 16B IV + GcmMetadata), body: cbc_encrypt(DeviceToDeviceMessage { sequence_number, message: OfflineFrame }) }, signature: HMAC-SHA256 }`. Note: sequence numbers increment strictly (`server_seq` / `client_seq`) across both pre-BWU and post-BWU channels.

### Chunk Sizes & State Machine (`core_lib/src/hdl/mod.rs`)
- **Chunk Sizes (`outbound.rs`):** `BLE_PAYLOAD_CHUNK = 3 * 1024` bytes (`3 KiB`), `WIFI_PAYLOAD_CHUNK = 512 * 1024` bytes (`512 KiB`), or `64 * 1024` (`64 KiB`) when `peer_os == Windows`.
- **`TransferState` Progression:**
  - **Inbound:** `Initial` → `ReceivedConnectionRequest` → `SentUkeyServerInit` → `ReceivedUkeyClientFinish` → `SentConnectionResponse` → `SentPairedKeyEncryption` → `ReceivedPairedKeyResult` → `WaitingForUserConsent` → `ReceivingFiles` → `Finished` (or `Rejected` / `Cancelled` / `Disconnected`).
  - **Outbound:** `Initial` → `SentUkeyClientInit` → `SentUkeyClientFinish` → `SentPairedKeyEncryption` → `SentPairedKeyResult` → `SentIntroduction` → `WaitingForUserConsent` → `SendingFiles` → `Finished` (or `Rejected` / `Cancelled` / `Disconnected`).
