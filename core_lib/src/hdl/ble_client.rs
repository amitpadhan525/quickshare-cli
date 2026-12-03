//! BLE *initiator* for sending (PC -> phone), the mirror image of the receiver
//! stack in `blea`/`gatt`/`l2cap`.
//!
//! A phone on its Quick Share receive screen advertises itself as a Nearby
//! Connections endpoint on service 0xFEF3 (see `blea::receiver_service_data`
//! for the byte layout we emit; the phone's is the same shape). This module
//!
//!   1. scans for that advertisement and decodes the endpoint id, device
//!      name/type and the L2CAP PSM (`scan_once` / `decode_receiver_advert`),
//!   2. opens an LE CoC to that PSM and drives the *client* half of the GmsCore
//!      u32-framed dialect -- send `RequestDataConnection`, await
//!      `DataConnectionReady`, send our socket INTRODUCTION (`dial`),
//!   3. bridges that socket to an in-memory duplex so the transport-agnostic
//!      `OutboundRequest` can run its ConnectionRequest + Ukey2 + payload
//!      handshake over it, exactly as it does over TCP.
//!
//! Stage-0 ground truth (Pixel 9 Pro): the CoC connects in ~350-475ms, the
//! client must speak first (reading first is reset by the phone), and the
//! `03`->`17` handshake is symmetric with what the phone sent us as a client.

use std::collections::HashMap;
use std::time::Duration;

use bluer::l2cap::{Security, SecurityLevel, Socket, SocketAddr, Stream};
use bluer::{
    Adapter, AdapterEvent, Address, AddressType, DiscoveryFilter, DiscoveryTransport, Uuid, UuidExt,
};
use futures::StreamExt;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::time::Instant;

use tokio::sync::broadcast::Sender;
use tokio_util::sync::CancellationToken;

use crate::hdl::{
    CMD_REQUEST_DATA_CONNECTION, CMD_RESPONSE_DATA_CONNECTION_READY, EndpointInfo,
    MigratableStream, SOCKET_CTRL_DISCONNECTION, SOCKET_CTRL_INTRODUCTION, SVC_HASH,
    build_ack_frame, build_disconnection_frame, build_intro_frame, read_frame, send_frame,
};
use crate::utils::{DeviceType, RemoteDeviceInfo};

const INNER_NAME: &str = "BleClient";

const QS_SERVICE_UUID: u16 = 0xFEF3;
const QS_ADV_SLOT0_UUID: &str = "00000000-0000-3000-8000-000000000000";
const QS_WEAVE_TO_PERIPHERAL: &str = "00000100-0004-1000-8000-001a11000101";
const QS_WEAVE_FROM_PERIPHERAL: &str = "00000100-0004-1000-8000-001a11000102";

const WEAVE_CONTROL: u8 = 0b1000_0000;
const WEAVE_CMD_MASK: u8 = 0b0000_1111;
const WEAVE_FIRST_BIT: u8 = 0b0000_1000;
const WEAVE_LAST_BIT: u8 = 0b0000_0100;
const WEAVE_CMD_CONN_REQUEST: u8 = 0;
const WEAVE_CMD_CONN_CONFIRM: u8 = 1;
const WEAVE_CMD_ERROR: u8 = 2;

const CMD_REQUEST_ADVERTISEMENT: u8 = 1;
const CMD_REQUEST_ADVERTISEMENT_FINISH: u8 = 2;
const CMD_RESPONSE_ADVERTISEMENT: u8 = 21;
/// Android caps its L2CAP transmit at 1024 bytes; extra receive room is free.
const RECV_MTU: u16 = 4096;
/// Hard cap on the CoC connect itself (Stage 0 measured ~0.5s; a phone that
/// wandered out of range should fail fast, not hang the send).
const CONNECT_TIMEOUT: Duration = Duration::from_secs(5);
/// How much longer a scan keeps hoping for a live advert once a cached
/// candidate is already in hand -- the cache entry is usually still valid,
/// so waiting out the whole window before trying it just burns seconds.
const GHOST_WAIT: Duration = Duration::from_secs(2);
/// How long to wait for the phone's `DataConnectionReady` after we ask.
const HANDSHAKE_TIMEOUT: Duration = Duration::from_secs(10);

/// A phone discovered over BLE that we can send to.
#[derive(Debug, Clone)]
pub struct BleTarget {
    pub addr: Address,
    pub addr_type: AddressType,
    pub psm: Option<u16>,
    /// The 4-byte Nearby endpoint id from the advertisement.
    pub endpoint_id: [u8; 4],
    /// Device name + type parsed from the advertisement's endpoint_info.
    pub rdi: RemoteDeviceInfo,
}

/// Decoded 15/17-byte Nearby Connections BLE v2 header (`0x41` / `0x51`).
#[derive(Debug, Clone)]
pub struct ReceiverHeader {
    pub psm: Option<u16>,
    pub hash: [u8; 4],
}

/// The interesting fields of a decoded 0xFEF3 receiver advertisement.
#[derive(Debug, Clone)]
pub struct ReceiverAdvert {
    pub endpoint_id: [u8; 4],
    pub device_type: DeviceType,
    pub name: Option<String>,
    pub psm: Option<u16>,
    /// endpoint_info visibility bit clear == visible to "Everyone".
    pub visible: bool,
}

/// Inverse of `blea::receiver_service_data` (and its fast/background form).
///
/// Two layouts appear on the air:
/// * **full** `[0x48][svc hash 3][u32 len][data][token 2][mask][psm 2]?` -- the
///   "Everyone" receive screen; carries the name and (bit 0 of the mask) a PSM.
/// * **fast** `[0x4a][u8 len][data][token 2]` -- the idle/contacts-only
///   background beacon; no name, no PSM.
///
/// `data` is `[0x23][svc hash 3]?[endpoint_id 4][einfo len][einfo][mac 6][extra 2]?`
/// (the service hash and MAC are present only in the full form).
pub fn decode_receiver_advert(sd: &[u8]) -> Option<ReceiverAdvert> {
    if sd.is_empty() || sd[0] >> 5 != 2 {
        return None;
    }
    // Bit 1 of the mediums header selects the fast (background) form.
    let fast = sd[0] & 0x02 != 0;
    let (data, trailer): (&[u8], &[u8]) = if fast {
        let len = *sd.get(1)? as usize;
        (sd.get(2..2 + len)?, sd.get(2 + len..)?)
    } else {
        if sd.len() < 8 || sd[1..4] != SVC_HASH {
            return None;
        }
        let len = u32::from_be_bytes([sd[4], sd[5], sd[6], sd[7]]) as usize;
        (sd.get(8..8 + len)?, sd.get(8 + len..)?)
    };

    let eid_at = if fast { 1 } else { 4 };
    if !fast && (data.len() < 4 || data[1..4] != SVC_HASH) {
        return None;
    }
    let endpoint_id: [u8; 4] = data.get(eid_at..eid_at + 4)?.try_into().ok()?;

    let elen = *data.get(eid_at + 4)? as usize;
    let einfo = data.get(eid_at + 5..eid_at + 5 + elen)?;
    // einfo: [ver 3b|visibility 1b|device_type 3b|reserved][identity 16][name len][name]
    let (device_type, visible) = match einfo.first() {
        Some(b) => (DeviceType::from_raw_value((b >> 1) & 0x7), b & 0x10 == 0),
        None => (DeviceType::Unknown, true),
    };
    let name = einfo.get(17).and_then(|nlen| {
        einfo
            .get(18..18 + *nlen as usize)
            .map(|n| String::from_utf8_lossy(n).into_owned())
    });

    // PSM lives in the mediums trailer: [token 2][mask][fields...], mask bit 0.
    let psm = if !fast && trailer.len() >= 5 && trailer[2] & 0x01 != 0 {
        Some(u16::from_be_bytes([trailer[3], trailer[4]])).filter(|p| *p != 0)
    } else {
        None
    };

    Some(ReceiverAdvert {
        endpoint_id,
        device_type,
        name,
        psm,
        visible,
    })
}

/// Decodes a 15/17-byte Nearby Connections BLE v2 header (`0x41` / `0x51`)
/// whose Bloom filter matches `"NearbySharing"`.
pub fn decode_receiver_header(sd: &[u8]) -> Option<ReceiverHeader> {
    if !(sd.len() == 15 || sd.len() == 17) {
        return None;
    }
    if sd[0] >> 5 != 2 || (sd[0] & 0x0f) == 0 {
        return None;
    }
    let bloom: &[u8; 10] = sd[1..11].try_into().ok()?;
    if !crate::hdl::bloom_contains_nearby_sharing(bloom) {
        return None;
    }
    let hash: [u8; 4] = sd[11..15].try_into().ok()?;
    let psm = if sd.len() >= 17 {
        Some(u16::from_be_bytes([sd[15], sd[16]])).filter(|p| *p != 0)
    } else {
        None
    };
    Some(ReceiverHeader { psm, hash })
}

impl ReceiverAdvert {
    fn into_target(self, addr: Address, addr_type: AddressType) -> Option<BleTarget> {
        Some(BleTarget {
            addr,
            addr_type,
            psm: self.psm,
            endpoint_id: self.endpoint_id,
            rdi: RemoteDeviceInfo {
                name: self.name.unwrap_or_else(|| addr.to_string()),
                device_type: self.device_type,
            },
        })
    }
}

async fn resolve_header_l2cap(
    adapter: &Adapter,
    addr: Address,
    addr_type: AddressType,
    psm: u16,
) -> Option<ReceiverAdvert> {
    let local = adapter.address().await.ok()?;
    let socket = Socket::<Stream>::new_stream().ok()?;
    socket
        .set_security(Security {
            level: SecurityLevel::Low,
            key_size: 0,
        })
        .ok()?;
    socket.set_recv_mtu(RECV_MTU).ok()?;
    socket
        .bind(SocketAddr::new(local, AddressType::LePublic, 0))
        .ok()?;
    let mut stream = tokio::time::timeout(
        Duration::from_millis(1800),
        socket.connect(SocketAddr::new(addr, addr_type, psm)),
    )
    .await
    .ok()?
    .ok()?;
    let mut req = vec![CMD_REQUEST_ADVERTISEMENT, 0x00, 0x03];
    req.extend_from_slice(&SVC_HASH);
    let mut sent = false;
    for _ in 0..8 {
        match send_frame(&mut stream, &req).await {
            Ok(()) => {
                sent = true;
                break;
            }
            Err(e)
                if e.downcast_ref::<std::io::Error>()
                    .and_then(|io| io.raw_os_error())
                    == Some(107) =>
            {
                tokio::time::sleep(Duration::from_millis(200)).await;
            }
            Err(_) => return None,
        }
    }
    if !sent {
        return None;
    }
    let mut leftover = Vec::new();
    let resp = tokio::time::timeout(
        Duration::from_millis(1800),
        read_frame(&mut stream, &mut leftover),
    )
    .await
    .ok()?
    .ok()??;
    let _ = send_frame(&mut stream, &[CMD_REQUEST_ADVERTISEMENT_FINISH]).await;
    if resp.first().copied() != Some(CMD_RESPONSE_ADVERTISEMENT) || resp.len() < 4 {
        return None;
    }
    let len = u16::from_be_bytes([resp[1], resp[2]]) as usize;
    let payload = resp.get(3..3 + len)?;
    let mut adv = decode_receiver_advert(payload)?;
    if adv.psm.is_none() {
        adv.psm = Some(psm);
    }
    Some(adv)
}

async fn resolve_header_gatt(adapter: &Adapter, addr: Address) -> Option<ReceiverAdvert> {
    let dev = adapter.device(addr).ok()?;
    if tokio::time::timeout(Duration::from_millis(1800), dev.connect())
        .await
        .ok()?
        .is_err()
    {
        return None;
    }
    let res = async {
        let svc_uuid = Uuid::from_u16(QS_SERVICE_UUID);
        let slot0_uuid: Uuid = QS_ADV_SLOT0_UUID.parse().ok()?;
        let services = tokio::time::timeout(Duration::from_millis(1800), dev.services())
            .await
            .ok()?
            .ok()?;
        for svc in services {
            if svc.uuid().await.ok() != Some(svc_uuid) {
                continue;
            }
            for ch in svc.characteristics().await.ok()? {
                if ch.uuid().await.ok() == Some(slot0_uuid) {
                    let bytes = tokio::time::timeout(Duration::from_millis(2000), ch.read())
                        .await
                        .ok()?
                        .ok()?;
                    return decode_receiver_advert(&bytes);
                }
            }
        }
        None
    }
    .await;
    let _ = dev.disconnect().await;
    res
}

async fn read_qs_service_data(
    adapter: &Adapter,
    addr: Address,
    uuid: &Uuid,
) -> Option<(AddressType, bool, Vec<u8>)> {
    let dev = adapter.device(addr).ok()?;
    let sd = dev.service_data().await.ok().flatten()?;
    let bytes = sd.get(uuid)?.clone();
    let addr_type = dev.address_type().await.unwrap_or(AddressType::LeRandom);
    let live = dev.rssi().await.ok().flatten().is_some();
    Some((addr_type, live, bytes))
}

fn emit_ble_endpoint(
    sender: &Sender<EndpointInfo>,
    emitted: &mut HashMap<Address, BleTarget>,
    target: BleTarget,
) {
    let addr = target.addr;
    let is_new = !emitted.contains_key(&addr);
    let name = target.rdi.name.clone();
    let rtype = target.rdi.device_type.clone();
    let psm = target.psm;
    emitted.insert(addr, target);
    if is_new {
        let _ = sender.send(EndpointInfo {
            id: format!("ble://{name}"),
            name: Some(name),
            rtype: Some(rtype),
            present: Some(true),
            ble_addr: Some(addr.to_string()),
            ble_psm: psm,
            ..Default::default()
        });
    }
}

async fn resolve_header_advert(
    adapter: &Adapter,
    addr: Address,
    addr_type: AddressType,
    hdr: &ReceiverHeader,
) -> Option<ReceiverAdvert> {
    if let Some(psm) = hdr.psm {
        if let Some(adv) = resolve_header_l2cap(adapter, addr, addr_type, psm).await {
            return Some(adv);
        }
    }
    resolve_header_gatt(adapter, addr).await
}

/// Scans (up to `timeout`) for visible receivers advertising a PSM.
///
/// Returns as soon as it has a usable target: the one whose device name equals
/// `want_name` if given (essential when several phones are in receive mode at
/// once — the phone's LE address rotates, so name is the stable selector), else
/// the first receiver seen. Each address is logged once so the duplicate-data
/// stream doesn't flood the log. The caller owns the adapter, so discovery is
/// stopped (the event stream dropped) before it connects.
pub async fn scan_once(
    adapter: &Adapter,
    timeout: Duration,
    want_name: Option<&str>,
) -> Result<Vec<BleTarget>, anyhow::Error> {
    scan_once_skipping(adapter, timeout, want_name, &[]).await
}

/// Like [`scan_once`], but avoids re-picking addresses in `skip_addrs` from
/// BlueZ's stale device cache so retry rounds can discover rotated LE MACs.
pub async fn scan_once_skipping(
    adapter: &Adapter,
    timeout: Duration,
    want_name: Option<&str>,
    skip_addrs: &[Address],
) -> Result<Vec<BleTarget>, anyhow::Error> {
    // Best-effort: BlueZ rejects a filter change while a previous discovery is
    // still winding down (rapid re-scans). The prior filter is already LE, so
    // proceeding is fine.
    if let Err(e) = adapter
        .set_discovery_filter(DiscoveryFilter {
            transport: DiscoveryTransport::Le,
            duplicate_data: true,
            ..Default::default()
        })
        .await
    {
        debug!("{INNER_NAME}: set_discovery_filter: {e} (proceeding)");
    }
    let mut events = adapter.discover_devices_with_changes().await?;
    let uuid = Uuid::from_u16(QS_SERVICE_UUID);
    let deadline = Instant::now() + timeout;
    // Pulled in when a cached candidate shows up: keep scanning for a live
    // advert only [`GHOST_WAIT`] longer, then settle for the cache entry.
    let mut wake = deadline;
    let mut targets: HashMap<Address, BleTarget> = HashMap::new();
    let mut logged: std::collections::HashSet<Address> = std::collections::HashSet::new();
    // A DeviceAdded served straight from BlueZ's cache can carry a
    // pre-rotation address/PSM the phone no longer answers on. A device with
    // a live RSSI is currently on the air; cache ghosts are kept only as a
    // deadline fallback when nothing live shows up.
    let mut ghost: Option<BleTarget> = None;
    let mut pending_headers: HashMap<Address, (AddressType, ReceiverHeader, bool)> = HashMap::new();
    let seen_addrs: Vec<Address> = adapter.device_addresses().await.unwrap_or_default();
    let mut seed_idx = 0usize;

    loop {
        let from_seed = seed_idx < seen_addrs.len();
        let addr = if from_seed {
            let a = seen_addrs[seed_idx];
            seed_idx += 1;
            if skip_addrs.contains(&a) {
                continue;
            }
            a
        } else {
            let ev = tokio::select! {
                _ = tokio::time::sleep_until(wake) => break,
                ev = events.next() => match ev { Some(e) => e, None => break },
            };
            match ev {
                AdapterEvent::DeviceAdded(a) => a,
                _ => continue,
            }
        };
        let Some((addr_type, live, bytes)) = read_qs_service_data(adapter, addr, &uuid).await else {
            continue;
        };
        let advert = if let Some(adv) = decode_receiver_advert(&bytes) {
            adv
        } else if let Some(hdr) = decode_receiver_header(&bytes) {
            if live && !skip_addrs.contains(&addr) {
                pending_headers.insert(addr, (addr_type, hdr, true));
                // Stop scanning soon so we can resolve the header with discovery off.
                wake = wake.min(Instant::now() + Duration::from_millis(400));
            } else {
                pending_headers.entry(addr).or_insert((addr_type, hdr, false));
                wake = wake.min(Instant::now() + GHOST_WAIT);
            }
            continue;
        } else {
            continue;
        };
        if !advert.visible {
            continue;
        }
        if let Some(t) = advert.into_target(addr, addr_type) {
            // Skip phones other than the one we're after (name is stable across
            // the LE address rotation; the address is not). Case-insensitive
            // substring so a distinctive fragment selects among several phones.
            if want_name.is_some_and(|w| !t.rdi.name.to_lowercase().contains(&w.to_lowercase())) {
                continue;
            }
            let effective_live = live && !skip_addrs.contains(&addr);
            if logged.insert(addr) {
                info!(
                    "{INNER_NAME}: receiver {} ({}) psm {:?} name {:?}{}",
                    addr,
                    addr_type,
                    t.psm,
                    t.rdi.name,
                    if effective_live { "" } else { " (cached)" }
                );
            }
            if !effective_live {
                if ghost.is_none() {
                    wake = wake.min(Instant::now() + GHOST_WAIT);
                }
                ghost.get_or_insert(t);
                continue;
            }
            targets.insert(addr, t);
            // Enough to connect; stop scanning so the CoC connect isn't racing
            // an active discovery (that returns a dead, ENOTCONN socket).
            break;
        }
    }

    // Stop discovery before probing any 15/17B header devices over L2CAP/GATT.
    // First re-check BlueZ's known devices in case an existing cached entry updated
    // its ServiceData via PropertiesChanged without emitting DeviceAdded.
    for addr in adapter.device_addresses().await.unwrap_or_default() {
        if skip_addrs.contains(&addr) {
            continue;
        }
        let Some((addr_type, live, bytes)) = read_qs_service_data(adapter, addr, &uuid).await else {
            continue;
        };
        if let Some(adv) = decode_receiver_advert(&bytes) {
            if adv.visible {
                if let Some(t) = adv.into_target(addr, addr_type) {
                    if !want_name
                        .is_some_and(|w| !t.rdi.name.to_lowercase().contains(&w.to_lowercase()))
                    {
                        if live {
                            targets.insert(addr, t);
                        } else {
                            ghost.get_or_insert(t);
                        }
                    }
                }
            }
        } else if let Some(hdr) = decode_receiver_header(&bytes) {
            if live {
                pending_headers.insert(addr, (addr_type, hdr, true));
            } else {
                pending_headers.entry(addr).or_insert((addr_type, hdr, false));
            }
        }
    }
    drop(events);

    if targets.is_empty() && !pending_headers.is_empty() {
        let mut ordered: Vec<_> = pending_headers.into_iter().collect();
        ordered.sort_by_key(|(_, (_, hdr, live))| (!*live, hdr.psm.is_none()));
        for (addr, (addr_type, hdr, live)) in ordered {
            let Some(advert) = resolve_header_advert(adapter, addr, addr_type, &hdr).await else {
                continue;
            };
            if !advert.visible {
                continue;
            }
            if let Some(t) = advert.into_target(addr, addr_type) {
                if want_name.is_some_and(|w| !t.rdi.name.to_lowercase().contains(&w.to_lowercase()))
                {
                    continue;
                }
                if logged.insert(addr) {
                    info!(
                        "{INNER_NAME}: receiver {} ({}) psm {:?} name {:?}{}",
                        addr,
                        addr_type,
                        t.psm,
                        t.rdi.name,
                        if live { "" } else { " (cached)" }
                    );
                }
                if live {
                    targets.insert(addr, t);
                    break;
                } else {
                    ghost.get_or_insert(t);
                }
            }
        }
    }

    if targets.is_empty() {
        if let Some(g) = ghost {
            targets.insert(g.addr, g);
        }
    }
    Ok(targets.into_values().collect())
}

#[allow(clippy::too_many_arguments)]
async fn inspect_scan_addr(
    adapter: &Adapter,
    addr: Address,
    uuid: &Uuid,
    sender: &Sender<EndpointInfo>,
    header_cache: &HashMap<(Address, [u8; 4]), ReceiverAdvert>,
    emitted: &mut HashMap<Address, BleTarget>,
    deferred_cached: &mut HashMap<Address, BleTarget>,
    pending_headers: &mut HashMap<Address, (AddressType, ReceiverHeader, bool)>,
    deadline: &mut Instant,
    log_new: bool,
) {
    if emitted.contains_key(&addr) {
        return;
    }
    let Some((addr_type, live, bytes)) = read_qs_service_data(adapter, addr, uuid).await else {
        return;
    };

    let advert = if let Some(adv) = decode_receiver_advert(&bytes) {
        adv
    } else if let Some(hdr) = decode_receiver_header(&bytes) {
        if let Some(cached) = header_cache.get(&(addr, hdr.hash)) {
            cached.clone()
        } else {
            if log_new {
                debug!(
                    "{INNER_NAME}: scan saw 0xFEF3 header addr={addr} psm={:?} live={live}",
                    hdr.psm
                );
            }
            if live {
                pending_headers.insert(addr, (addr_type, hdr, true));
                // Give nearby neighbors a brief moment before stopping discovery to probe.
                *deadline = (*deadline).min(Instant::now() + Duration::from_millis(500));
            } else {
                pending_headers.entry(addr).or_insert((addr_type, hdr, false));
            }
            return;
        }
    } else {
        return;
    };

    if !advert.visible {
        if log_new {
            debug!(
                "{INNER_NAME}: skipping non-visible receiver addr={addr} name={:?}",
                advert.name
            );
        }
        return;
    }
    if let Some(t) = advert.into_target(addr, addr_type) {
        if live {
            debug!(
                "{INNER_NAME}: discovered live receiver {} psm={:?} name={:?}",
                addr, t.psm, t.rdi.name
            );
            emit_ble_endpoint(sender, emitted, t);
        } else {
            deferred_cached.insert(addr, t);
        }
    }
}

/// Streams visible receivers seen during `window` (and exits immediately if
/// `ctk` is cancelled so dialing never races an active BlueZ discovery).
async fn scan_window(
    adapter: &Adapter,
    window: Duration,
    sender: &Sender<EndpointInfo>,
    header_cache: &mut HashMap<(Address, [u8; 4]), ReceiverAdvert>,
    ctk: &CancellationToken,
) -> Result<(), anyhow::Error> {
    if let Err(e) = adapter
        .set_discovery_filter(DiscoveryFilter {
            transport: DiscoveryTransport::Le,
            duplicate_data: true,
            ..Default::default()
        })
        .await
    {
        debug!("{INNER_NAME}: set_discovery_filter: {e} (proceeding)");
    }
    let mut events = adapter.discover_devices_with_changes().await?;
    let uuid = Uuid::from_u16(QS_SERVICE_UUID);
    let mut deadline = Instant::now() + window;
    let mut emitted: HashMap<Address, BleTarget> = HashMap::new();
    let mut deferred_cached: HashMap<Address, BleTarget> = HashMap::new();
    let mut pending_headers: HashMap<Address, (AddressType, ReceiverHeader, bool)> = HashMap::new();

    // Seed with cached BlueZ devices in case their ServiceData updated via
    // PropertiesChanged without a new DeviceAdded event.
    let seen_addrs: Vec<Address> = adapter.device_addresses().await.unwrap_or_default();
    let mut seed_idx = 0usize;
    let mut repoll = tokio::time::interval_at(
        Instant::now() + Duration::from_millis(600),
        Duration::from_millis(600),
    );
    repoll.set_missed_tick_behavior(tokio::time::MissedTickBehavior::Skip);

    loop {
        if seed_idx < seen_addrs.len() {
            let addr = seen_addrs[seed_idx];
            seed_idx += 1;
            inspect_scan_addr(
                adapter,
                addr,
                &uuid,
                sender,
                header_cache,
                &mut emitted,
                &mut deferred_cached,
                &mut pending_headers,
                &mut deadline,
                true,
            )
            .await;
            continue;
        }
        tokio::select! {
            _ = ctk.cancelled() => return Ok(()),
            _ = tokio::time::sleep_until(deadline) => break,
            _ = repoll.tick() => {
                for addr in adapter.device_addresses().await.unwrap_or_default() {
                    inspect_scan_addr(
                        adapter,
                        addr,
                        &uuid,
                        sender,
                        header_cache,
                        &mut emitted,
                        &mut deferred_cached,
                        &mut pending_headers,
                        &mut deadline,
                        false,
                    )
                    .await;
                }
            }
            ev = events.next() => match ev {
                Some(AdapterEvent::DeviceAdded(addr)) => {
                    inspect_scan_addr(
                        adapter,
                        addr,
                        &uuid,
                        sender,
                        header_cache,
                        &mut emitted,
                        &mut deferred_cached,
                        &mut pending_headers,
                        &mut deadline,
                        true,
                    )
                    .await;
                }
                Some(_) => continue,
                None => break,
            }
        }
    }

    // Re-poll BlueZ's known device list once at window end to catch any device
    // whose ServiceData/RSSI updated via PropertiesChanged without DeviceAdded.
    for addr in adapter.device_addresses().await.unwrap_or_default() {
        inspect_scan_addr(
            adapter,
            addr,
            &uuid,
            sender,
            header_cache,
            &mut emitted,
            &mut deferred_cached,
            &mut pending_headers,
            &mut deadline,
            false,
        )
        .await;
    }

    // Stop discovery before probing any 15/17B header devices over L2CAP/GATT.
    drop(events);
    if ctk.is_cancelled() {
        return Ok(());
    }

    // Probe live + L2CAP-PSM devices first so slow GATT-only neighbors cannot
    // starve fast L2CAP receivers within a scan cycle.
    let mut ordered_headers: Vec<_> = pending_headers.into_iter().collect();
    ordered_headers.sort_by_key(|(_, (_, hdr, live))| (!*live, hdr.psm.is_none()));
    for (addr, (addr_type, hdr, live)) in ordered_headers {
        if ctk.is_cancelled() {
            return Ok(());
        }
        if !live && !emitted.is_empty() {
            continue;
        }
        let resolved = tokio::select! {
            _ = ctk.cancelled() => return Ok(()),
            res = resolve_header_advert(adapter, addr, addr_type, &hdr) => res,
        };
        if let Some(adv) = resolved {
            debug!(
                "{INNER_NAME}: resolved header addr={addr} name={:?} psm={:?} visible={}",
                adv.name, adv.psm, adv.visible
            );
            header_cache.insert((addr, hdr.hash), adv.clone());
            if adv.visible {
                if let Some(t) = adv.into_target(addr, addr_type) {
                    emit_ble_endpoint(sender, &mut emitted, t);
                }
            }
        } else {
            debug!(
                "{INNER_NAME}: header probe returned no advert addr={addr} psm={:?} live={live}",
                hdr.psm
            );
        }
    }

    // Re-check any cached entries at window end: if BlueZ updated their RSSI
    // during this scan window they're live on the air; otherwise only emit
    // cached entries as a last resort when nothing live was seen.
    for (addr, t) in deferred_cached {
        if emitted.contains_key(&addr) {
            continue;
        }
        let gained_rssi = match adapter.device(addr) {
            Ok(d) => d.rssi().await.ok().flatten().is_some(),
            Err(_) => false,
        };
        if gained_rssi || emitted.is_empty() {
            emit_ble_endpoint(sender, &mut emitted, t);
        }
    }
    Ok(())
}

const DISCOVERY_WINDOW: Duration = Duration::from_secs(2);
const DISCOVERY_PAUSE: Duration = Duration::from_millis(200);

/// Long-running discovery of phones on their Quick Share receive screen, for
/// the *send* side. Duty-cycles a short scan (so the 0xFE2C "nudge" advert the
/// send flow also runs still gets airtime) and emits an [`EndpointInfo`] for
/// each visible receiver, keyed by `ble://<name>` so it stays stable across the
/// phone's rotating LE address. Emits only "present" entries; the recipient
/// list is cleared when the dialog reopens, so no removal flicker from a scan
/// window that happens to miss a phone.
pub async fn ble_discovery(sender: Sender<EndpointInfo>, ctk: CancellationToken) {
    let adapter = match async {
        let session = bluer::Session::new().await?;
        session.default_adapter().await
    }
    .await
    {
        Ok(a) => a,
        Err(e) => {
            warn!("{INNER_NAME}: discovery couldn't open the adapter: {e}");
            return;
        }
    };
    let _ = adapter.set_powered(true).await;
    info!("{INNER_NAME}: BLE recipient discovery starting");
    let mut header_cache: HashMap<(Address, [u8; 4]), ReceiverAdvert> = HashMap::new();

    loop {
        if ctk.is_cancelled() {
            break;
        }
        if let Err(e) = scan_window(&adapter, DISCOVERY_WINDOW, &sender, &mut header_cache, &ctk).await {
            debug!("{INNER_NAME}: discovery scan failed: {e}");
        }
        tokio::select! {
            _ = ctk.cancelled() => break,
            _ = tokio::time::sleep(DISCOVERY_PAUSE) => {}
        }
    }
    info!("{INNER_NAME}: BLE recipient discovery stopped");
}

/// Opens the LE CoC and runs the client half of the data-connection handshake,
/// returning a [`MigratableStream`] the outbound handshake can drive. A
/// background task bridges that stream to the raw socket (service-hash framing
/// + per-frame acknowledgements), mirroring the receiver's `serve_weave_messages`.
///
/// The caller MUST have stopped any discovery first: connecting while a scan is
/// live comes back as an instantly-"connected" but dead socket (ENOTCONN on
/// first I/O).
pub async fn dial(
    adapter: &Adapter,
    target: &BleTarget,
) -> Result<MigratableStream, anyhow::Error> {
    dial_with_attempts(adapter, target, 5).await
}

pub async fn dial_with_attempts(
    adapter: &Adapter,
    target: &BleTarget,
    max_attempts: u8,
) -> Result<MigratableStream, anyhow::Error> {
    let l2cap_pref = std::env::var("PACKET_BLE_L2CAP")
        .ok()
        .map(|v| v.trim().to_ascii_lowercase());
    let force_gatt = matches!(
        l2cap_pref.as_deref(),
        Some("0" | "off" | "false" | "no" | "gatt")
    );
    let force_l2cap = matches!(l2cap_pref.as_deref(), Some("force" | "l2cap"));

    if !force_l2cap {
        match dial_gatt_weave(adapter, target).await {
            Ok(stream) => return Ok(stream),
            Err(e) => {
                if force_gatt || target.psm.is_none() {
                    return Err(e);
                }
                debug!(
                    "{INNER_NAME}: GATT Weave dial to {} failed ({e}); falling back to L2CAP PSM {:?}",
                    target.addr, target.psm
                );
                tokio::time::sleep(Duration::from_millis(100)).await;
            }
        }
    }

    let Some(psm) = target.psm else {
        return dial_gatt_weave(adapter, target).await;
    };
    let local = adapter.address().await?;

    // Drop any active ACL link BlueZ still holds to the phone from discovery: while one
    // is up, the raw L2CAP `connect()` can return instant success on an unestablished CoC.
    if let Ok(dev) = adapter.device(target.addr) {
        if dev.is_connected().await.unwrap_or(false) {
            let _ = dev.disconnect().await;
            tokio::time::sleep(Duration::from_millis(500)).await;
        }
    }

    // `bluer`'s connect returns Ok without validating when the `connect()`
    // syscall succeeds *immediately* (SO_ERROR is only checked on the
    // EINPROGRESS path). Right after discovery, BlueZ often still holds a link
    // to the phone, so connect returns instantly but the CoC isn't really up --
    // the first write then fails ENOTCONN. So validate by sending the opening
    // RequestDataConnection frame, and retry the whole connect if it fails.
    let mut stream = None;
    for attempt in 1..=max_attempts.max(1) {
        let socket = Socket::<Stream>::new_stream()?;
        // The phone accepts an insecure (unbonded) channel; asking for more fails.
        socket.set_security(Security {
            level: SecurityLevel::Low,
            key_size: 0,
        })?;
        socket.set_recv_mtu(RECV_MTU)?;
        socket.bind(SocketAddr::new(local, AddressType::LePublic, 0))?;

        let t0 = Instant::now();
        let mut s = match tokio::time::timeout(
            CONNECT_TIMEOUT,
            socket.connect(SocketAddr::new(target.addr, target.addr_type, psm)),
        )
        .await
        {
            Ok(Ok(s)) => s,
            Ok(Err(e)) => {
                debug!("{INNER_NAME}: connect attempt {attempt} failed: {e}");
                tokio::time::sleep(Duration::from_millis(700)).await;
                continue;
            }
            Err(_) => {
                debug!(
                    "{INNER_NAME}: connect attempt {attempt} to {} timed out",
                    target.addr
                );
                continue;
            }
        };
        debug!(
            "{INNER_NAME}: connect returned in {:?} (attempt {attempt}); validating",
            t0.elapsed()
        );
        // Validate by sending the opening frame. When `connect()` returned
        // instantly (0), the CoC is still establishing and the first write can
        // race it (ENOTCONN); the socket usually becomes writable within a
        // moment, so retry the write on the SAME socket before giving up on it.
        let mut sent = false;
        for w in 1..=12 {
            match send_frame(&mut s, &[CMD_REQUEST_DATA_CONNECTION]).await {
                Ok(()) => {
                    sent = true;
                    break;
                }
                Err(e) => {
                    let enotconn = e
                        .downcast_ref::<std::io::Error>()
                        .and_then(|io| io.raw_os_error())
                        == Some(107);
                    if !enotconn {
                        debug!("{INNER_NAME}: opening frame errored (not ENOTCONN): {e}");
                        break;
                    }
                    trace!("{INNER_NAME}: channel not up yet (write {w}); waiting");
                    tokio::time::sleep(Duration::from_millis(300)).await;
                }
            }
        }
        if sent {
            info!(
                "{INNER_NAME}: connected to {} (psm {}) in {:?} (attempt {attempt})",
                target.addr,
                psm,
                t0.elapsed()
            );
            stream = Some(s);
            break;
        }
        debug!("{INNER_NAME}: attempt {attempt} never became writable; reconnecting");
        drop(s);
        tokio::time::sleep(Duration::from_millis(500)).await;
    }
    let mut stream = stream.ok_or_else(|| {
        anyhow::anyhow!("couldn't establish a live L2CAP channel to {}", target.addr)
    })?;

    // The opening RequestDataConnection is already sent; await DataConnectionReady.
    // (Stage 0: reading before speaking gets us reset.)
    let mut leftover: Vec<u8> = Vec::new();
    let ready_deadline = Instant::now() + HANDSHAKE_TIMEOUT;
    loop {
        let msg = tokio::select! {
            _ = tokio::time::sleep_until(ready_deadline) => {
                anyhow::bail!("no DataConnectionReady from {} within {:?}", target.addr, HANDSHAKE_TIMEOUT);
            }
            frame = read_frame(&mut stream, &mut leftover) => match frame? {
                Some(m) => m,
                None => anyhow::bail!("{} closed during the data-connection handshake", target.addr),
            },
        };
        if msg == [CMD_RESPONSE_DATA_CONNECTION_READY] {
            break;
        }
        debug!(
            "{INNER_NAME}: pre-ready frame {}",
            hex::encode(&msg[..msg.len().min(16)])
        );
    }

    // Introduce our socket (both sides do this before data flows).
    stream.write_all(&build_intro_frame()).await?;

    let (outbound_side, local_dup) = tokio::io::duplex(64 * 1024);
    tokio::spawn(bridge(stream, local_dup, leftover));
    Ok(MigratableStream::Ble(outbound_side))
}

/// Bridges the L2CAP socket to the duplex the outbound handshake reads/writes:
/// outbound -> `[u32 len][OfflineFrame]` wrapped as `[u32][svc hash][entry]`;
/// phone -> service-hash entries unwrapped back to the duplex (and acked), the
/// client-role twin of `l2cap::serve_weave_messages`.
async fn bridge(mut stream: Stream, local: tokio::io::DuplexStream, mut leftover: Vec<u8>) {
    let (mut local_rd, mut local_wr) = tokio::io::split(local);
    let mut out_buf: Vec<u8> = Vec::new();
    let mut rbuf = [0u8; 2048];

    loop {
        tokio::select! {
            frame = read_frame(&mut stream, &mut leftover) => {
                let msg = match frame {
                    Ok(Some(m)) => m,
                    Ok(None) => break,
                    Err(e) => { debug!("{INNER_NAME}: read error: {e}"); break; }
                };
                if msg.len() < 3 {
                    continue;
                }
                if msg[..3] == [0, 0, 0] {
                    let ctrl = if msg.len() >= 5 && msg[3] == 0x08 { msg[4] } else { 0 };
                    match ctrl {
                        SOCKET_CTRL_INTRODUCTION => debug!("{INNER_NAME}: INTRODUCTION"),
                        SOCKET_CTRL_DISCONNECTION => {
                            debug!("{INNER_NAME}: phone sent DISCONNECTION");
                            break;
                        }
                        _ => debug!("{INNER_NAME}: control {}", hex::encode(&msg)),
                    }
                } else if msg[..3] == SVC_HASH {
                    // Payload is the [u32 len][OfflineFrame] the outbound handler reads.
                    if local_wr.write_all(&msg[3..]).await.is_err() {
                        break;
                    }
                    // Acknowledge the full service-prefixed BLE packet (`[svc_hash][u32][frame]`),
                    // matching GmsCore's own PACKET_ACK `received_size` so its sender window
                    // advances immediately instead of hitting a 2s flow-control stall per frame.
                    if stream.write_all(&build_ack_frame(msg.len())).await.is_err() {
                        break;
                    }
                } else {
                    debug!("{INNER_NAME}: frame for foreign service {}", hex::encode(&msg[..3]));
                }
            }
            r = local_rd.read(&mut rbuf) => {
                match r {
                    Ok(0) => {
                        let _ = stream.write_all(&build_disconnection_frame()).await;
                        let _ = stream.flush().await;
                        let _ = stream.shutdown().await;
                        break;
                    }
                    Ok(n) => {
                        out_buf.extend_from_slice(&rbuf[..n]);
                        // Re-frame each complete [u32 len][entry] the outbound side wrote.
                        loop {
                            if out_buf.len() < 4 { break; }
                            let len = u32::from_be_bytes(out_buf[..4].try_into().unwrap()) as usize;
                            if out_buf.len() < 4 + len { break; }
                            let entry: Vec<u8> = out_buf.drain(0..4 + len).collect();
                            let mut frame = Vec::with_capacity(4 + 3 + entry.len());
                            frame.extend_from_slice(&((3 + entry.len()) as u32).to_be_bytes());
                            frame.extend_from_slice(&SVC_HASH);
                            frame.extend_from_slice(&entry);
                            if let Err(e) = stream.write_all(&frame).await {
                                warn!(
                                    "{INNER_NAME}: L2CAP write of {}-byte frame failed: {e}",
                                    frame.len()
                                );
                                return;
                            }
                        }
                    }
                    Err(_) => break,
                }
            }
        }
    }
    info!("{INNER_NAME}: BLE send session ended");
}

async fn write_weave_message(
    to_char: &bluer::gatt::remote::Characteristic,
    max_payload: usize,
    send_counter: &mut u8,
    message: &[u8],
) -> Result<(), anyhow::Error> {
    let total = message.len();
    let mut off = 0usize;
    while off < total {
        let end = (off + max_payload).min(total);
        let first = off == 0;
        let last = end == total;
        let mut wp = Vec::with_capacity(1 + (end - off));
        let mut h = (*send_counter & 0x07) << 4;
        if first {
            h |= WEAVE_FIRST_BIT;
        }
        if last {
            h |= WEAVE_LAST_BIT;
        }
        wp.push(h);
        wp.extend_from_slice(&message[off..end]);
        *send_counter = send_counter.wrapping_add(1);
        to_char.write(&wp).await?;
        off = end;
    }
    Ok(())
}

/// Connects to a receiver without an L2CAP PSM using the 0xFEF3 GATT Weave
/// service (`0101` ToPeripheral write / `0102` FromPeripheral notify).
async fn dial_gatt_weave(
    adapter: &Adapter,
    target: &BleTarget,
) -> Result<MigratableStream, anyhow::Error> {
    let dev = adapter.device(target.addr)?;
    let res = dial_gatt_weave_inner(&dev, target).await;
    if res.is_err() {
        let _ = dev.disconnect().await;
    }
    res
}

async fn dial_gatt_weave_inner(
    dev: &bluer::Device,
    target: &BleTarget,
) -> Result<MigratableStream, anyhow::Error> {
    if !dev.is_connected().await.unwrap_or(false) {
        tokio::time::timeout(CONNECT_TIMEOUT, dev.connect())
            .await
            .map_err(|_| anyhow::anyhow!("GATT connect to {} timed out", target.addr))??;
    }
    let svc_uuid = Uuid::from_u16(QS_SERVICE_UUID);
    let to_uuid: Uuid = QS_WEAVE_TO_PERIPHERAL.parse()?;
    let from_uuid: Uuid = QS_WEAVE_FROM_PERIPHERAL.parse()?;

    let resolve_deadline = Instant::now() + HANDSHAKE_TIMEOUT;
    while !dev.is_services_resolved().await.unwrap_or(false) {
        if Instant::now() >= resolve_deadline {
            anyhow::bail!("GATT service discovery on {} timed out", target.addr);
        }
        tokio::time::sleep(Duration::from_millis(30)).await;
    }

    let services = tokio::time::timeout(HANDSHAKE_TIMEOUT, dev.services())
        .await
        .map_err(|_| anyhow::anyhow!("GATT service discovery on {} timed out", target.addr))??;

    let mut to_char = None;
    let mut from_char = None;
    for svc in services {
        if svc.uuid().await.ok() != Some(svc_uuid) {
            continue;
        }
        for ch in svc.characteristics().await? {
            let cu = ch.uuid().await.ok();
            if cu == Some(to_uuid) {
                to_char = Some(ch);
            } else if cu == Some(from_uuid) {
                from_char = Some(ch);
            }
        }
    }
    let to_char = to_char.ok_or_else(|| {
        anyhow::anyhow!("{} does not expose Quick Share GATT Weave write characteristic", target.addr)
    })?;
    let from_char = from_char.ok_or_else(|| {
        anyhow::anyhow!("{} does not expose Quick Share GATT Weave notify characteristic", target.addr)
    })?;

    let mut notify = Box::pin(
        tokio::time::timeout(HANDSHAKE_TIMEOUT, from_char.notify())
            .await
            .map_err(|_| anyhow::anyhow!("GATT notify subscribe on {} timed out", target.addr))??,
    );

    // Weave Connection Request: [0x80][min_ver=1][max_ver=1][max_pkt=512].
    let conn_req = [WEAVE_CONTROL | WEAVE_CMD_CONN_REQUEST, 0x00, 0x01, 0x00, 0x01, 0x02, 0x00];
    to_char.write(&conn_req).await?;

    let deadline = Instant::now() + HANDSHAKE_TIMEOUT;
    let selected = loop {
        let pkt = tokio::select! {
            _ = tokio::time::sleep_until(deadline) => {
                anyhow::bail!("no Weave CONN_CONFIRM from {} within {:?}", target.addr, HANDSHAKE_TIMEOUT);
            }
            p = notify.next() => match p {
                Some(v) => v,
                None => anyhow::bail!("{} closed GATT Weave during handshake", target.addr),
            },
        };
        if !pkt.is_empty() && (pkt[0] & WEAVE_CONTROL != 0) {
            let cmd = pkt[0] & WEAVE_CMD_MASK;
            if cmd == WEAVE_CMD_CONN_CONFIRM && pkt.len() >= 5 {
                break u16::from_be_bytes([pkt[3], pkt[4]]).min(509).max(20);
            }
            if cmd == WEAVE_CMD_ERROR {
                anyhow::bail!("{} sent Weave ERROR during handshake", target.addr);
            }
        }
    };
    let max_payload = (selected as usize).saturating_sub(1).max(19);
    info!(
        "{INNER_NAME}: GATT Weave connected to {} (selected={selected})",
        target.addr
    );

    let mut send_counter: u8 = 1; // conn-request was 0
    // Socket-layer INTRODUCTION (no 4-byte outer L2CAP length prefix in Weave).
    let intro_msg = &build_intro_frame()[4..];
    write_weave_message(&to_char, max_payload, &mut send_counter, intro_msg).await?;

    let dev = dev.clone();

    let (outbound_side, local_dup) = tokio::io::duplex(64 * 1024);
    tokio::spawn(async move {
        let (mut local_rd, mut local_wr) = tokio::io::split(local_dup);
        let mut reasm: Vec<u8> = Vec::new();
        let mut out_buf: Vec<u8> = Vec::new();
        let mut rbuf = [0u8; 2048];
        loop {
            tokio::select! {
                maybe_pkt = notify.next() => {
                    let Some(pkt) = maybe_pkt else { break; };
                    if pkt.is_empty() { continue; }
                    let hdr = pkt[0];
                    if hdr & WEAVE_CONTROL != 0 {
                        if hdr & WEAVE_CMD_MASK == WEAVE_CMD_ERROR {
                            debug!("{INNER_NAME}: weave peer sent ERROR");
                            break;
                        }
                        continue;
                    }
                    reasm.extend_from_slice(&pkt[1..]);
                    if hdr & WEAVE_LAST_BIT == 0 {
                        continue;
                    }
                    let msg = std::mem::take(&mut reasm);
                    if msg.len() < 3 { continue; }
                    if msg[..3] == [0, 0, 0] {
                        let ctrl = if msg.len() >= 5 && msg[3] == 0x08 { msg[4] } else { 0 };
                        if ctrl == SOCKET_CTRL_DISCONNECTION {
                            debug!("{INNER_NAME}: weave phone sent DISCONNECTION");
                            break;
                        }
                    } else if msg[..3] == SVC_HASH {
                        if local_wr.write_all(&msg[3..]).await.is_err() {
                            break;
                        }
                        let ack = &build_ack_frame(msg.len())[4..];
                        if let Err(e) = write_weave_message(&to_char, max_payload, &mut send_counter, ack).await {
                            debug!("{INNER_NAME}: GATT Weave ACK write failed: {e}");
                            break;
                        }
                    }
                }
                r = local_rd.read(&mut rbuf) => {
                    match r {
                        Ok(0) => {
                            let disc = &build_disconnection_frame()[4..];
                            let _ = write_weave_message(&to_char, max_payload, &mut send_counter, disc).await;
                            break;
                        }
                        Ok(n) => {
                            out_buf.extend_from_slice(&rbuf[..n]);
                            loop {
                                if out_buf.len() < 4 { break; }
                                let len = u32::from_be_bytes(out_buf[..4].try_into().unwrap()) as usize;
                                if out_buf.len() < 4 + len { break; }
                                let entry: Vec<u8> = out_buf.drain(0..4 + len).collect();
                                let mut message = Vec::with_capacity(3 + entry.len());
                                message.extend_from_slice(&SVC_HASH);
                                message.extend_from_slice(&entry);
                                if let Err(e) = write_weave_message(&to_char, max_payload, &mut send_counter, &message).await {
                                    warn!("{INNER_NAME}: GATT Weave write failed: {e}");
                                    let _ = dev.disconnect().await;
                                    return;
                                }
                            }
                        }
                        Err(_) => break,
                    }
                }
            }
        }
        let _ = dev.disconnect().await;
        info!("{INNER_NAME}: GATT Weave send session ended");
    });

    Ok(MigratableStream::Ble(outbound_side))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn decodes_full_advert_without_psm_into_gatt_target() {
        // Real 0x48 advert layout without L2CAP PSM (trailer mask 0x02).
        let sd = hex::decode(
            "48fc9f5e0000003223fc9f5e4d5654392122ebf60a73e4b6bb8fe560ac7fed42d28a0c42697377616a69742053323302010140de24fa4e360000557a023fa017"
        ).unwrap();
        let adv = decode_receiver_advert(&sd).expect("should decode full advert");
        assert!(adv.visible);
        assert_eq!(adv.name.as_deref(), Some("Biswajit S23"));
        assert_eq!(adv.psm, None);
        let tgt = adv
            .into_target(Address::new([0x1A, 0xA6, 0x6E, 0x73, 0xDE, 0x40]), AddressType::LeRandom)
            .expect("should keep target even without L2CAP PSM");
        assert_eq!(tgt.psm, None);
        assert_eq!(tgt.rdi.name, "Biswajit S23");
    }

    #[test]
    fn decodes_v2_header_with_nearby_sharing_bloom() {
        let mut hdr = vec![0x41u8];
        // NearbySharing Bloom filter bits (from blea::tests::bloom_filter_matches_reference).
        hdr.extend_from_slice(&[0x20, 0x00, 0x00, 0x10, 0x02, 0x00, 0x00, 0x03, 0x00, 0x00]);
        hdr.extend_from_slice(&[0x11, 0x22, 0x33, 0x44]);
        let h15 = decode_receiver_header(&hdr).expect("15-byte header should decode");
        assert_eq!(h15.psm, None);
        assert_eq!(h15.hash, [0x11, 0x22, 0x33, 0x44]);

        hdr.extend_from_slice(&0x0080u16.to_be_bytes());
        let h17 = decode_receiver_header(&hdr).expect("17-byte header should decode");
        assert_eq!(h17.psm, Some(128));
    }
}
