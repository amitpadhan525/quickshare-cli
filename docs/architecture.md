# Architecture & How `quickshare-cli` Works

`quickshare-cli` separates interactive presentation and configuration (`cli`) from the Nearby Connections / Nearby Sharing engine (`core_lib`, crate name `rqs_lib`). Both execute asynchronously on a multi-threaded **Tokio** runtime, while blocking terminal UI loops in [`cli/src/tui.rs`](../cli/src/tui.rs) run inside `tokio::task::spawn_blocking`.

---

## 1. Crate & Supervisor Architecture

```text
+-----------------------------------------------------------------------------+
|  cli (`quickshare` binary)                                                  |
|  - `main.rs`: clap CLI + `run_interactive` / `run_receive` / `run_send`     |
|  - `tui.rs`: crossterm alternate-screen file manager, picker, settings      |
|  - `config.rs`: JSON config persistence (`~/.config/quickshare/config.json`)|
+--------------------------------------+--------------------------------------+
                                       | `RQS` API, `mpsc<SendInfo>`,
                                       | `broadcast<ChannelMessage>`
                                       v
+-----------------------------------------------------------------------------+
|  core_lib (`rqs_lib` engine)                                                |
|  - `lib.rs`: `RQS` supervisor (`TaskTracker`, `CancellationToken`)          |
|  - `manager.rs`: `TcpServer` + `BwuRouter` peek + `connect`/`connect_ble`   |
|  - `channel.rs`: `ChannelMessage` event & consent bus                       |
|                                                                             |
|  Discovery & Advertising Handlers (`hdl/`)                                  |
|  - LAN Wi-Fi : `MDnsServer` + `MDnsDiscovery` (`_FC9F5ED42C8A._tcp.local.`) |
|  - BLE Recv  : `ReceiverAdvertiser` (`0xFEF3`), `ReceiverGattServer`,       |
|                `L2capServer`, `BleListener` (`0xFE2C` wakeup)               |
|  - BLE Send  : `BleAdvertiser` (`0xFE2C`), `ble_discovery`, `dial`          |
|                                                                             |
|  Session, Crypto & Bandwidth Upgrade (`hdl/`)                               |
|  - `InboundRequest` / `OutboundRequest`: UKEY2 + AES-256-CBC + Sharing FSM  |
|  - `MigratableStream` + `BwuRouter`: BLE -> TCP socket swap on port 45333   |
|  - `hotspot.rs`: `start_hotspot()` (`HotspotGuard`) / `join_wifi()`         |
+-----------------------------------------------------------------------------+
```

### Supervisor Lifecycle (`core_lib/src/lib.rs`)
1. **`RQS::run()`** generates a random 4-byte ASCII alphanumeric `endpoint_id`, binds `TcpListener` on `0.0.0.0:<port>` (preferred `45333` from config or `HOTSPOT_TCP_PORT`), creates a shared `BwuRouter`, and spawns:
   - **`TcpServer`** (`manager.rs`): accepts TCP connections (normal inbound shares and routed BWU upgrades) and processes outbound `SendInfo` requests from an `mpsc::Receiver<SendInfo>`.
   - **`BleListener`** (`ble.rs`, when `experimental` is enabled and `PACKET_BLE_LISTENER != off|0`): scans for `0xFE2C` Quick Share FastInit wakeups to prompt mDNS resends.
   - **Receiver stack** (unless `PACKET_RECEIVER=off|0`):
     - `MDnsServer` (`mdns.rs`): announces `_FC9F5ED42C8A._tcp.local.` while visibility != `Invisible`.
     - `L2capServer` (`l2cap.rs`): binds an insecure LE CoC socket on a dynamic kernel PSM (unless `PACKET_BLE_L2CAP=off`).
     - `ReceiverGattServer` (`gatt.rs`): registers BlueZ GATT service `0xFEF3` (Slot-0 + Weave characteristics).
     - `ReceiverAdvertiser` (`blea.rs`): advertises `0xFEF3` in `header`, `dual`, or `full` mode, gated by the live `watch::Receiver<Visibility>` channel and hotspot pause flags.
2. **`RQS::discovery(sender)`** uses an independent `discovery_ctk` `CancellationToken` to run `BleAdvertiser` (`0xFE2C`), `ble_discovery` (`0xFEF3` scanner unless `PACKET_BLE_SEND=off`), and `MDnsDiscovery` (unless `PACKET_PREFER_BLE=on|1`). Calling `RQS::stop_discovery()` cancels discovery cleanly before dialing so BlueZ does not race an active LE scan against an L2CAP `connect()`.
3. **`RQS::stop()`** cancels both `discovery_ctk` and the main `ctoken`, closes the `TaskTracker`, and awaits task shutdown (bounded in `cli` by a 4–6 second timeout).
4. **CLI Environment Isolation (`cli/src/main.rs`):** Every mode (`run_receive`, `run_discover`, `run_send`, `interactive_send_flow`) explicitly sets or removes all `PACKET_*` overrides so switching between Send and Receive inside the interactive TUI never leaves `PACKET_RECEIVER=off` leaked in process env.

---

## 2. End-to-End Receive Flow (Phone → Laptop)

```mermaid
sequenceDiagram
    participant Phone as Phone (Sender)
    participant BLE as BLE Stack (0xFEF3 / L2CAP / GATT)
    participant TCP as TcpServer (0.0.0.0:45333)
    participant Inb as InboundRequest
    participant UI as CLI / TUI

    Note over BLE,TCP: ReceiverAdvertiser (dual/header/full) + MDnsServer active
    alt Same Wi-Fi LAN (mDNS)
        Phone->>TCP: TCP connect to 45333
        TCP->>Inb: InboundRequest::new(Tcp)
    else Off-LAN / Phone dropped Wi-Fi (BLE)
        Phone->>BLE: Scan 0xFEF3 (extended full or legacy header + Slot-0 GATT)
        Phone->>BLE: L2CAP CoC connect to PSM (or GATT Weave fallback)
        BLE->>Inb: InboundRequest::new(Ble) + BwuRouter
    end
    Phone->>Inb: ConnectionRequest + Ukey2ClientInit
    Inb->>Phone: Ukey2ServerInit + ConnectionResponse(Accept)
    Phone->>Inb: Ukey2ClientFinish + PairedKeyEncryption
    Inb->>Phone: PairedKeyResult + PIN derived
    Phone->>Inb: IntroductionFrame (files / text / url / wifi)
    Inb-->>UI: TransferState::WaitingForUserConsent (PIN + metadata)
    UI-->>Inb: TransferAction::ConsentAccept
    Inb->>Phone: Response(Accept) -> TransferState::ReceivingFiles
    alt Initial link was BLE & payload benefits from Wi-Fi
        Inb->>Phone: BandwidthUpgradeNegotiation (WIFI_LAN or nmcli Hotspot 10.42.0.1:45333)
        Phone->>TCP: TCP connect to 45333 (plaintext CLIENT_INTRODUCTION)
        TCP->>Inb: BwuRouter::route() hands TcpStream to InboundRequest
        Inb->>Phone: CLIENT_INTRODUCTION_ACK + LAST_WRITE / SAFE_TO_CLOSE drain
        Note over Inb: MigratableStream swaps BLE -> TCP using same AES/HMAC keys
    end
    Phone->>Inb: PayloadTransferFrame chunks (auto-fixes .tmp/.bin ext via MIME)
    Inb-->>UI: TransferState::Finished (saved paths / text / URL / Wi-Fi)
```

### Key Receive Design Choices
- **Shared Identity Deduplication (`ENDPOINT_IDENTITY`):** A single random 16-byte identity is generated once per process (`core_lib/src/utils.rs`) and placed in both the mDNS `n` TXT record and BLE `0xFEF3` payload (`einfo`) so phones merge Wi-Fi and BLE discoveries into one device tile.
- **Consent-Gated Hotspot BWU (`core_lib/src/hdl/inbound.rs`):** Bringing up a local hotspot disconnects the laptop's `wlo1` from its existing Wi-Fi AP, so `InboundRequest::do_bwu()` explicitly defers `do_bwu_hotspot()` until the user accepts (`TransferState::ReceivingFiles`).
- **Pre-Upgrade LAN Retry Logic (`bwu_failure_fallback`):** Because phones often leave Wi-Fi temporarily while scanning on their share sheet, early `WIFI_LAN` timeouts are retried before disrupting Wi-Fi with a hotspot; once accepted, at most one quick 1s `WIFI_LAN` retry runs before falling back to `do_bwu_hotspot` (or `do_bwu_via_peer_host` via `UPGRADE_PATH_REQUEST` if `dnsmasq` is missing and the sender advertises host capability).
- **Generic Filename Extension Recovery (`dest_file_name`):** Files arriving with missing or generic names (`.tmp`, `.bin`, `.dat`, e.g. Android share-sheet cache files) have their extension repaired from the declared `mime_type` via `mime_guess`.

---

## 3. End-to-End Send Flow (Laptop → Phone)

```mermaid
flowchart LR
    Pick["1. Pick files, text, or URL (CLI or TUI)"] --> Disc["2. RQS::discovery (0xFE2C adv + mDNS + 0xFEF3 scan)"]
    Disc --> Stop["3. Stop discovery + wait BlueZ scan down"]
    Stop --> Size{"4. Target & Payload Size"}
    Size -->|"Wi-Fi mDNS"| TcpDial["TcpStream::connect (5s timeout)"]
    Size -->|"BLE <= 1 MiB"| BleOnly["connect_ble: mediums=[10], OsType=Linux"]
    Size -->|"BLE > 1 MiB"| BleBwu["connect_ble: mediums=[5,8,3,10], OsType=Windows"]
    BleOnly --> Stream["UKEY2 + Introduction + Consent + 3 KiB BLE chunks"]
    BleBwu --> Consent["After Consent: try_wifi_upgrade_client()"]
    Consent -->|"WIFI_LAN"| LanTcp["Connect phone IP:port -> 512 KiB/64 KiB TCP"]
    Consent -->|"WIFI_DIRECT / HOTSPOT"| JoinWifi["nmcli join phone AP -> TCP upgrade"]
    Consent -->|"UPGRADE_PATH_REQUEST"| HostAp["start_hotspot() 10.42.0.1:45333 + BwuRouter"]
    Consent -->|"Upgrade unavailable & <= 4 MiB"| BleFallback["Fallback over 3 KiB BLE L2CAP"]
```

### Key Send Mechanics
- **Stale BLE Address Handling (`connect_ble` in `core_lib/src/manager.rs`):** Because Android rotates its LE MAC address and L2CAP PSM periodically, `connect_ble` first probes the freshly discovered `(ble_addr, ble_psm)` with `dial_with_attempts(..., 2)`; if stale/refused, it runs up to 3 fresh `scan_once(..., 20s, Some(&name))` rounds matching the stable device name.
- **Role-Aware Bandwidth Upgrade (`outbound.rs`):**
  - **Discovery vs. Advertiser Role:** In Nearby Connections, the receiver (*advertiser*) normally initiates `UPGRADE_PATH_AVAILABLE` (`WIFI_LAN`, `WIFI_DIRECT`, `WIFI_HOTSPOT`), or issues `UPGRADE_PATH_REQUEST` asking a Windows-capable sender to host.
  - **`effective_send_meta()`:** When `dnsmasq` is installed (`has_dnsmasq() == true`) and payload `> 1 MiB`, `OutboundRequest` advertises `WifiDirectGroupOwner` + `WifiHotspotHost` roles (`OsType::Windows` shim) so Android can either host itself or ask the laptop to host via `UPGRADE_PATH_REQUEST`. When `dnsmasq` is missing (or `--send-meta linux`), it advertises `Linux` client-only roles so the phone hosts instead.
  - When answering `UPGRADE_PATH_REQUEST` via `start_hotspot()`, `outbound.rs` advertises `UpMedium::WifiHotspot` (`wifi_hotspot_credentials`) whenever the peer allows `WifiHotspot`, matching `inbound.rs`.
- **Completion Confirmation (`wait_until_sent` + `wait_for_peer_close`):** After writing the final file chunk and `flags=1` EOF frame, Linux uses `ioctl(fd, TIOCOUTQ)` (`tcp_unsent_bytes`) to wait until the kernel TCP send queue actually drains to the peer, then waits up to 15s for Android to close / send `DISCONNECTION` before reporting `TransferState::Finished` (with Windows-specific quiet linger semantics).

---

## 4. Radio Airtime Arbitration & `BwuRouter` Multiplexing

### Single-Radio Bluetooth Arbitration (`ble.rs`, `blea.rs`, `gatt.rs`, `l2cap.rs`)
On typical laptop Wi-Fi/BT combo cards, one antenna shares classic BT, BLE scanning, BLE advertising, and active L2CAP/GATT connections:
- `BleScanSuppressor` uses a shared global atomic counter (`SCAN_SUPPRESSORS`). Any active GATT Weave session, L2CAP session, `BleAdvertiser` (`0xFE2C`), or `connect_ble` dial increments it so `BleListener` skips/aborts `StartScan` within 500ms.
- `BleListener` waits **4 seconds** after Receive startup before opening its first `SCAN_WINDOW = 3s` (followed by `SCAN_PAUSE = 7s`), giving `ReceiverAdvertiser` uncontested airtime for initial `0xFEF3` beacons, and also pauses whenever `phone_connected()` detects any connected Bluetooth LE device.
- `ReceiverAdvertiser` suspends via `ReceiverAdvertPause` (`receiver_advert_paused()`) during active Wi-Fi hotspot transfers when needed so single-radio Wi-Fi/BT coexistence doesn't starve the hotspot, and uses `ADV_CYCLE` + `cycle_advert_when_peer_gone` (`15s` max wait + `1.5s` `CYCLE_GRACE`) to re-register connectable `0xFEF3` instances consumed by a peer connection.

### Virtual & Down Interface Filtering (`core_lib/src/utils.rs`)
To prevent advertising Docker or VPN subnets in `WIFI_LAN` offers or `MediumMetadata`:
- `is_virtual_iface()` excludes `lo`, `docker*`, `br-*`, `veth*`, `virbr*`, `tun*`, `tap*`, `wg*`, `tailscale*`, `zt*`, `vmnet*`, `vboxnet*`, and `podman*`.
- `iface_has_carrier()` checks `/sys/class/net/<iface>/carrier == "1"` (or `operstate == "up"`), ensuring `local_ipv4()` and `same_subnet()` only consider live physical LAN/Wi-Fi links (preferring RFC1918 private addresses).

### Port `45333` BWU Multiplexing (`core_lib/src/hdl/migratable.rs` + `manager.rs`)
When `ufw` is active and only permits `45333/tcp`, opening secondary ephemeral TCP ports for bandwidth upgrades would get dropped by the host firewall. Instead:
1. Both `InboundRequest` and `OutboundRequest` register a waiter on `BwuRouter` (`register(Some(endpoint_id))` or wildcard `register(None)`).
2. `TcpServer` keeps accepting on `0.0.0.0:45333`. For each new socket, `peek_bwu_intro()` peeks incoming bytes (without consuming them) for up to `2s`.
3. If the first frame decodes as `BandwidthUpgradeNegotiation` / `ClientIntroduction`, `BwuRouter::route(&endpoint_id, socket)` hands the live `TcpStream` to the waiting BLE session; otherwise the socket is passed untouched to `InboundRequest::new()` as a normal Wi-Fi share.
