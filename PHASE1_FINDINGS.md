# Phase 1 — Findings Report

## 1. Repo overview

| Item | Detail |
|------|--------|
| Language | Rust, edition 2024, Cargo workspace |
| Crates | `core_lib` (`rqs_lib`), `cli` (`quickshare`) |
| Entry point | `cli/src/main.rs` (bin `quickshare`) |
| Build | `cargo build --release --bin quickshare` |
| Packaging | `packaging/{arch,deb,rpm,aur,appimage,apt}` build scripts (no `make install`) |
| Config dir | `~/.config/quickshare/config.json` |
| Log file | `~/.local/state/quickshare/quickshare.log` (append, 4 MB rotation) |
| License | Apache-2.0 (LICENSE present) |

## 2. System dependencies (documented in README/tools-and-stack.md)

| Dependency | Purpose | Status on this machine |
|------------|---------|----------------------|
| bluez + dbus | BLE discovery + GATT/L2CAP | installed |
| NetworkManager | Wi-Fi management (`nmcli`) | 1.58.1-3, active |
| iw | Interface/frequency/channel queries | installed |
| hostapd | AP on `ap0` | installed |
| dnsmasq | DHCP on `ap0` (port=0) | installed |
| ufw | Firewall for `ap0` + port 45333 | installed, active |
| polkit/pkexec | Privilege escalation for helper scripts | installed |
| python3 | Not used by Rust app (was in check.sh reference) | installed |

## 3. Where the hotspot is created/stopped

All in `core_lib/src/hdl/hotspot.rs`:

| Function | Line | What it does |
|----------|------|-------------|
| `start_hotspot()` | ~325 | Brings up hotspot. **Current code: tries concurrent AP+STA first** (via `qs-hotspot` helper + pkexec), falls back to exclusive NM mode. |
| `try_exclusive_hotspot()` | ~513 | `nmcli device wifi hotspot ...` — takes over Wi-Fi exclusively, drops client connection. Restored via `prior` on teardown. |
| `join_wifi()` | ~110 | `nmcli device wifi connect` — joins peer AP; restores prior Wi-Fi on drop. |
| `HotspotGuard::Drop` | ~67 | Tears down: concurrent → drops `ConcurrentHotspotGuard` (pkexec stop); exclusive → `nmcli connection delete` + reconnect prior. |
| `JoinGuard::Drop` | ~93 | `nmcli connection delete packet-qs-join`. |
| `supports_concurrent_sta_ap()` | ~630 | Parses `iw list` valid interface combinations for `managed + AP`. |
| `current_wifi_frequency()` | ~613 | Reads `iw dev <ifname> info` for current MHz. |

## 4. Transfer bind/connect, discovery, address learning

| Aspect | Implementation | Location |
|--------|---------------|----------|
| Bind | `TcpListener` on `0.0.0.0:<port>` (default ephemeral, preferred 45333) | `core_lib/src/lib.rs:run()` |
| Accept | `TcpServer::run()` accepts connections, spawns per-connection tasks | `core_lib/src/manager.rs` |
| Outbound connect | `TcpStream::connect(si.addr)` with 5s timeout | `core_lib/src/manager.rs:connect()` |
| Protocol | protobuf `OfflineFrame` over UKEY2/AES-CBC-HMAC encrypted TCP | `core_lib/src/hdl/inbound.rs`, `outbound.rs` |
| Discovery | mDNS + BLE (0xFEF3 advertiser, L2CAP/GATT) | `core_lib/src/hdl/mdns.rs`, `ble.rs`, `blea.rs` |
| BWU port multiplexing | `BwuRouter` on shared port (45333), routes CLIENT_INTRODUCTION by endpoint_id | `core_lib/src/hdl/migratable.rs` |
| Receiver learns sender's address | `ConnectionRequest.medium_metadata.ip_address` | `core_lib/src/hdl/inbound.rs:process_connection_request` |
| Sender connects to receiver | `TcpStream::connect((ip, port))` from `wifi_lan_socket` | `core_lib/src/hdl/outbound.rs:try_wifi_upgrade_client` |

## 5. `check.sh` summary

`/home/amit/test/test/test/check.sh` (tested and PASSED on Arch, NM 1.58, RTL8822CE, ufw):

1. **System**: requires root; checks `ip`, `iw`, `hostapd`, `dnsmasq`, `python3`.
2. **Wi-Fi hardware**: finds connected STA interface (nmcli, fallback `iw dev`); reads PHY/driver/MAC/chipset; parses `iw list` interface combinations for `managed + AP`; reads regulatory country (`iw reg get`, skips if `00`).
3. **Upstream Wi-Fi**: reads SSID, band, channel, freq, width, center1, signal; rejects 6 GHz; warns DFS (ch 52–144) and 2.4 GHz; pings gateway via STA; gets LAN IP.
4. **Firewall + addressing**: detects ufw/firewalld/nft; picks free `192.168.x.0/24` subnet by scanning `ip addr`/`ip route`; random SSID/password per session.
5. **Hotspot bring-up**: creates virtual `ap0` (`iw interface add __ap`), derived MAC, `ip addr add <ip>/24`, `ip link set up`; NM `unmanaged-devices=interface-name:ap0` rule (STA stays managed).
6. **hostapd**: same channel as upstream; HT40/VHT80 if width>=40, else plain 20 MHz; retry on failure.
7. **dnsmasq**: `port=0`, DHCP-only on `ap0` (`dhcp-range`, `dhcp-leasefile`).
8. **Verification**: `ap0` on same channel; STA still connected; internet reachable via STA.
9. **Live transfer test**: Python HTTP server on port 8000; continuous internet-loss monitor; QR code; TEST A (hotspot) + TEST B (same LAN); speed logging.
10. **Cleanup**: EXIT/INT/TERM traps kill hostapd/dnsmasq, delete `ap0`, close firewall rules.

## 6. What currently disconnects Wi-Fi and why

**Exclusive mode** (`try_exclusive_hotspot`, `nmcli device wifi hotspot`): takes over the single Wi-Fi radio, dropping the existing client connection to the router. Internet pauses until teardown restores the prior connection via `prior`.

**The fix (implemented)**: Concurrent AP+STA mode — a dedicated virtual `ap0` interface on the **same channel** as the upstream STA, `hostapd`+`dnsmasq` on `ap0`, STA left under NetworkManager. Internet stays up. Falls back to exclusive only when:
- Driver lacks `managed + AP` interface combination
- Upstream channel is DFS (52–144 on 5 GHz)
- `hostapd`/`dnsmasq` cannot start
- STA loses connection or internet after AP comes up

## 7. Current environment (this machine)

| Item | Value |
|------|-------|
| OS | Arch Linux, kernel 7.3.6-arch1-2 |
| Wi-Fi interface | `wlo1` (detected dynamically, not hardcoded) |
| Driver | `rtw88_8822ce` (Realtek RTL8822CE) |
| PHY | `phy0` |
| Connected to | `SPIDER`, ch 36 (5 GHz), width 80 MHz, center1 5190 MHz |
| Interface combinations | `* #{ managed } <= 1, #{ AP } <= 1, total <= 2, #channels <= 1` → **concurrent STA+AP supported** |
| Regulatory domain | `IN` (not `00`) |
| DFS channel | No (ch 36 is not DFS) |
| Gateway | `10.233.244.106`, reachable via `wlo1` |
| Firewall | `ufw` active |
| `mac80211_hwsim` | NOT available (cannot modprobe, no sudo password) |
| `iperf3` | NOT installed |
| `CAP_NET_ADMIN` | Not available (cannot create veth/namespaces) |
| `pkexec` | Available, no password prompt in this session |

## 8. Test matrix — what IS and IS NOT testable on this machine

| Matrix item | Testable? | Reason |
|-------------|-----------|--------|
| 1. SEND/RECEIVE hash verification | PARTIAL | Can test app logic; needs 2nd device for real transfer |
| 2. SAME NETWORK (namespaces/bridge/veth) | NO | No `CAP_NET_ADMIN`, cannot create veth/namespaces |
| 3. Client isolation (block P2P) | NO | Same as above |
| 4. OFF-LAN hotspot with mac80211_hwsim | NO | `mac80211_hwsim` not available, no sudo |
| 5. INTERNET STAYS UP | PARTIAL | `doctor --live` verified; real transfer not tested (no 2nd device) |
| 6. FALLBACKS | PARTIAL | Can reason about code paths; can't force DFS/driver failure without hwsim |
| 7. ROBUSTNESS (Ctrl+C, kill, 20x start/stop) | PARTIAL | Can test start/stop via `doctor --live` |
| 8. SECURITY | PARTIAL | Code review + unit tests; no real phone to test |
| 9. SPEED | NO | No `iperf3`, no 2nd device |

**Verified working on this machine:**
- `cargo build --release --bin quickshare` — clean, no warnings
- `cargo test` — all 25 tests pass (5 cli + 20 core_lib)
- `./quickshare doctor` — all checks pass, verdict: concurrent mode works
- `./quickshare doctor --live` — full concurrent hotspot verified: `ap0` on ch 36 same as `wlo1`, `wlo1` stays connected, internet reachable, clean teardown

**NOT verified (requires real hardware / root / hwsim):**
- Actual phone-to-laptop file transfer over hotspot
- Same-LAN transfer with client isolation
- mac80211_hwsim radio-layer testing
- Throughput measurements (no iperf3)
- Fallback forcing (DFS, driver lacks managed+AP, hostapd failure)

## 9. Changes already implemented (Phase 2 partial)

| File | Change |
|------|--------|
| `scripts/qs-hotspot.sh` | NEW — pkexec helper for concurrent AP+STA hotspot |
| `scripts/qs-doctor.sh` | NEW — doctor diagnostic with `--live` mode |
| `core_lib/src/hdl/hotspot_concurrent.rs` | NEW — Rust wrapper for concurrent hotspot |
| `core_lib/src/hdl/hotspot.rs` | Concurrent first, exclusive fallback; `HotspotMode` enum |
| `core_lib/src/hdl/inbound.rs` | LAN first via TCP connect (2s timeout), no subnet comparison |
| `core_lib/src/hdl/outbound.rs` | 2-second TCP timeout, no subnet comparison |
| `cli/src/main.rs` | `doctor` [`--live`] subcommand |
| `packaging/{arch,deb,rpm,aur,appimage}` | Install `qs-hotspot` + `qs-doctor`; added deps (iw, hostapd, dnsmasq, polkit, python3) |
| `README.md` | Doctor usage, dependencies, concurrent/exclusive mode docs |
