use tokio::net::{TcpListener, TcpStream};
use tokio::sync::broadcast::Sender;
use tokio::sync::mpsc::Receiver;
use tokio_util::sync::CancellationToken;

use crate::channel::{self, ChannelMessage, MessageClient, TransferKind};
use crate::errors::AppError;
use crate::hdl::{InboundRequest, OutboundPayload, OutboundRequest, TransferState};
use crate::utils::RemoteDeviceInfo;

const INNER_NAME: &str = "TcpServer";

/// Payloads at or below this ride BLE without a Wi-Fi upgrade (matches the
/// send path's own pure-BLE size guard in `outbound.rs`).
#[cfg(all(feature = "experimental", target_os = "linux"))]
const SMALL_SEND_BYTES: u64 = 1024 * 1024;

#[derive(Debug, Clone, serde::Serialize, serde::Deserialize)]
pub struct SendInfo {
    pub id: String,
    pub name: String,
    pub addr: String,
    pub ob: OutboundPayload,
    /// When set, send over BLE instead of Wi-Fi/TCP: the recipient is a phone
    /// discovered over BLE. The send path re-scans for it by `name` (its LE
    /// address and PSM rotate) and dials the fresh target. `addr`/`id` may be a
    /// placeholder in this case. Ignored on non-Linux / non-experimental builds.
    #[serde(default)]
    pub ble: bool,
}

#[derive(Clone)]
struct OutboundRunner {
    endpoint_id: [u8; 4],
    sender: Sender<ChannelMessage>,
    #[cfg(all(feature = "experimental", target_os = "linux"))]
    bwu_router: Option<crate::hdl::BwuRouter>,
}

pub struct TcpServer {
    endpoint_id: [u8; 4],
    tcp_listener: TcpListener,
    sender: Sender<ChannelMessage>,
    connect_receiver: Receiver<SendInfo>,
    #[cfg(all(feature = "experimental", target_os = "linux"))]
    bwu_router: Option<crate::hdl::BwuRouter>,
}

impl TcpServer {
    pub fn new(
        endpoint_id: [u8; 4],
        tcp_listener: TcpListener,
        sender: Sender<ChannelMessage>,
        connect_receiver: Receiver<SendInfo>,
    ) -> Result<Self, anyhow::Error> {
        Ok(Self {
            endpoint_id,
            tcp_listener,
            sender,
            connect_receiver,
            #[cfg(all(feature = "experimental", target_os = "linux"))]
            bwu_router: None,
        })
    }

    #[cfg(all(feature = "experimental", target_os = "linux"))]
    pub fn set_bwu_router(&mut self, router: crate::hdl::BwuRouter) {
        self.bwu_router = Some(router);
    }

    pub async fn run(&mut self, ctk: CancellationToken) -> Result<(), anyhow::Error> {
        info!("{INNER_NAME}: service starting");

        loop {
            let cctk = ctk.clone();

            tokio::select! {
                _ = ctk.cancelled() => {
                    info!("{INNER_NAME}: tracker cancelled, breaking");
                    break;
                }
                Some(i) = self.connect_receiver.recv() => {
                    info!("{INNER_NAME}: connect_receiver: got {:?}", i);
                    // Spawn outbound transfers so TcpServer::run keeps servicing
                    // `tcp_listener.accept()` for hosted BWU upgrades (BwuRouter).
                    let runner = OutboundRunner {
                        endpoint_id: self.endpoint_id,
                        sender: self.sender.clone(),
                        #[cfg(all(feature = "experimental", target_os = "linux"))]
                        bwu_router: self.bwu_router.clone(),
                    };
                    tokio::spawn(async move {
                        let report_id = i.id.clone();
                        if let Err(e) = runner.connect(cctk, i).await {
                            error!("{INNER_NAME}: error sending: {}", e);
                            // Surface the failure -- a click that only dies in the
                            // log looks like a dead button in the UI.
                            let _ = runner.sender.send(ChannelMessage {
                                id: report_id,
                                msg: channel::Message::Client(MessageClient {
                                    kind: TransferKind::Outbound,
                                    state: Some(TransferState::Disconnected),
                                    metadata: Default::default(),
                                }),
                            });
                        }
                    });
                }
                r = self.tcp_listener.accept() => {
                    match r {
                        Ok((socket, remote_addr)) => {
                            let _ = socket.set_nodelay(true);
                            trace!("{INNER_NAME}: new client: {remote_addr}");
                            let esender = self.sender.clone();
                            let csender = self.sender.clone();
                            #[cfg(all(feature = "experimental", target_os = "linux"))]
                            let bwu_router = self.bwu_router.clone();

                            tokio::spawn(async move {
                                // Detect a Wi-Fi bandwidth-upgrade CLIENT_INTRODUCTION so it can be
                                // routed to its in-flight BLE session on the shared port (e.g. 45333).
                                #[cfg(all(feature = "experimental", target_os = "linux"))]
                                {
                                    if let Some(eid) = peek_bwu_intro(&socket).await {
                                        if let Some(router) = &bwu_router {
                                            match router.route(&eid, socket) {
                                                Ok(()) => {
                                                    info!("{INNER_NAME}: routed BWU CLIENT_INTRODUCTION from {remote_addr} (endpoint_id={eid})");
                                                    return;
                                                }
                                                Err(_socket) => {
                                                    warn!("{INNER_NAME}: BWU CLIENT_INTRODUCTION from {remote_addr} (endpoint_id={eid}) had no active waiter");
                                                    return;
                                                }
                                            }
                                        }
                                        info!("{INNER_NAME}: BWU CLIENT_INTRODUCTION from {remote_addr} (endpoint_id={eid}) — no router configured");
                                        return;
                                    }
                                }
                                let mut ir = InboundRequest::new(socket, remote_addr.to_string(), csender);

                                loop {
                                    match ir.handle().await {
                                        Ok(_) => {},
                                        Err(e) => match e.downcast_ref() {
                                            Some(AppError::NotAnError) => break,
                                            None => {
                                                if ir.state.state == TransferState::Initial {
                                                    break;
                                                }

                                                if ir.state.state != TransferState::Finished {
                                                    let _ = esender.send(ChannelMessage {
                                                        id: remote_addr.to_string(),
                                                        msg: channel::Message::Client(MessageClient {
                                                            kind: TransferKind::Inbound,
                                                            state: Some(TransferState::Disconnected),
                                                            metadata: Default::default()
                                                        }),
                                                    });
                                                }
                                                if ir.state.state == TransferState::Finished {
                                                    // The peer closing after a completed transfer is normal.
                                                    debug!("{INNER_NAME}: connection closed after transfer: {e}");
                                                } else {
                                                    error!("{INNER_NAME}: error while handling client: {e} ({:?})", ir.state.state);
                                                }
                                                break;
                                            }
                                        },
                                    }
                                }
                            });
                        },
                        Err(err) => {
                            error!("{INNER_NAME}: error accepting: {}", err);
                            break;
                        }
                    }
                }
            }
        }

        Ok(())
    }
}

impl OutboundRunner {
    async fn connect(&self, ctk: CancellationToken, si: SendInfo) -> Result<(), anyhow::Error> {
        #[cfg(all(feature = "experimental", target_os = "linux"))]
        if si.ble {
            return self.connect_ble(ctk, si).await;
        }

        debug!("{INNER_NAME}: Connecting to: {}", si.addr);
        // A stale mDNS endpoint (device left the network) otherwise spins for
        // the OS's full connect timeout (~40s) with the UI stuck on it.
        let socket = tokio::time::timeout(
            std::time::Duration::from_secs(5),
            TcpStream::connect(si.addr.clone()),
        )
        .await
        .map_err(|_| {
            anyhow::anyhow!(
                "connect to {} timed out — the device may have left the network",
                si.addr
            )
        })??;
        let _ = socket.set_nodelay(true);

        // Wrap in the migratable stream so a bandwidth upgrade can swap the
        // transport even on a direct TCP send (Windows receivers demand the
        // payload over an upgraded channel).
        #[cfg(all(feature = "experimental", target_os = "linux"))]
        let socket = crate::hdl::MigratableStream::Tcp(socket);

        let mut or = OutboundRequest::new(
            self.endpoint_id,
            socket,
            si.id,
            self.sender.clone(),
            si.ob,
            RemoteDeviceInfo {
                device_type: crate::DeviceType::Unknown,
                name: si.name,
            },
        );
        #[cfg(all(feature = "experimental", target_os = "linux"))]
        if let Some(router) = &self.bwu_router {
            or.set_bwu_router(router.clone());
        }

        // Send connection request
        or.send_connection_request().await?;
        // Send UKEY init
        or.send_ukey2_client_init().await?;

        self.drive_outbound(ctk, or, si.addr).await;
        Ok(())
    }

    /// Send over BLE to a phone discovered on its receive screen. Re-scans for
    /// it by name (its LE address and PSM rotate), dials the fresh target, then
    /// drives the same outbound handshake over the L2CAP-backed stream.
    #[cfg(all(feature = "experimental", target_os = "linux"))]
    async fn connect_ble(&self, ctk: CancellationToken, si: SendInfo) -> Result<(), anyhow::Error> {
        use crate::hdl::{dial, dial_with_attempts, scan_once_skipping};
        use std::time::Duration;

        debug!("{INNER_NAME}: BLE send to {:?}", si.name);
        let session = bluer::Session::new().await?;
        let adapter = session.default_adapter().await?;
        adapter.set_powered(true).await?;

        // Airtime for the scan/connect; also stops our own receiver scanner.
        let _suppressor = crate::hdl::BleScanSuppressor::new();

        // Parse optional pre-discovered "MAC PSM #<psm>" / "MAC#<psm>" / "MAC" target
        // to skip a redundant second scan (including GATT-only receivers with psm=None).
        let direct_target = parse_ble_direct_target(&si.addr);

        let wait_discovery_stopped = |adapter: &bluer::Adapter| {
            let adapter = adapter.clone();
            async move {
                // Wait briefly for any just-cancelled discovery session to finish stopping
                // on BlueZ before opening an L2CAP CoC or GATT connection.
                for _ in 0..50 {
                    if !adapter.is_discovering().await.unwrap_or(false) {
                        break;
                    }
                    tokio::time::sleep(Duration::from_millis(30)).await;
                }
            }
        };

        wait_discovery_stopped(&adapter).await;

        // The phone rotates its LE address (and PSM) every few minutes, and a
        // scan can still surface the pre-rotation address from BlueZ's cache.
        // If we were just handed a fresh discovery address(+PSM), try it directly
        // first (avoiding a 20s scan stall if reachable); fall back to fresh scans
        // skipping already-failed MACs if direct dial fails.
        let mut tried: Vec<bluer::Address> = Vec::new();
        let mut connected = None;
        let mut last_err: Option<anyhow::Error> = None;

        if let Some((addr, psm)) = direct_target {
            let addr_type = match adapter.device(addr) {
                Ok(dev) => dev
                    .address_type()
                    .await
                    .unwrap_or(bluer::AddressType::LeRandom),
                Err(_) => bluer::AddressType::LeRandom,
            };
            let target = crate::hdl::BleTarget {
                addr,
                addr_type,
                psm,
                endpoint_id: [0u8; 4],
                rdi: RemoteDeviceInfo {
                    name: si.name.clone(),
                    device_type: crate::DeviceType::Unknown,
                },
            };
            debug!(
                "{INNER_NAME}: dialing pre-discovered BLE target {addr} ({addr_type}) psm {psm:?}"
            );
            match dial_with_attempts(&adapter, &target, 2).await {
                Ok(stream) => {
                    connected = Some((stream, target.rdi));
                }
                Err(e) => {
                    warn!("{INNER_NAME}: direct dial {addr} failed ({e}); falling back to scan");
                    tried.push(addr);
                    last_err = Some(e);
                }
            }
        }

        if connected.is_none() {
            for round in 1..=3u8 {
                if round > 1 || !tried.is_empty() {
                    // Give BlueZ time to wind the previous discovery/dial down --
                    // starting a new scan immediately fails with "operation
                    // already in progress".
                    tokio::time::sleep(Duration::from_millis(350)).await;
                }
                let targets = match scan_once_skipping(
                    &adapter,
                    Duration::from_secs(8),
                    Some(&si.name),
                    &tried,
                )
                .await
                {
                    Ok(t) => t,
                    Err(e) => {
                        warn!("{INNER_NAME}: scan round {round} failed ({e}); retrying");
                        last_err = Some(e);
                        continue;
                    }
                };
                wait_discovery_stopped(&adapter).await;
                let (fresh, retry): (Vec<_>, Vec<_>) =
                    targets.into_iter().partition(|t| !tried.contains(&t.addr));
                let Some(target) = fresh
                    .into_iter()
                    .next()
                    .or_else(|| retry.into_iter().next())
                else {
                    last_err = Some(anyhow::anyhow!(
                        "{} is no longer advertising over BLE",
                        si.name
                    ));
                    continue;
                };
                match dial(&adapter, &target).await {
                    Ok(stream) => {
                        connected = Some((stream, target.rdi));
                        break;
                    }
                    Err(e) => {
                        warn!(
                            "{INNER_NAME}: dial {} failed on round {round} ({e}); re-scanning",
                            target.addr
                        );
                        tried.push(target.addr);
                        last_err = Some(e);
                    }
                }
            }
        }
        let Some((stream, rdi)) = connected else {
            return Err(last_err.unwrap_or_else(|| anyhow::anyhow!("BLE connect failed")));
        };

        // A payload that fits comfortably over BLE never needs a Wi-Fi
        // upgrade: a few bytes of pasted text shouldn't cost a multi-second
        // Wi-Fi Direct join that also drops this machine off its own network.
        let total_bytes: u64 = match &si.ob {
            OutboundPayload::Files(files) => files
                .iter()
                .filter_map(|f| std::fs::metadata(f).ok().map(|m| m.len()))
                .sum(),
            OutboundPayload::Text(t) | OutboundPayload::Url(t) => t.len() as u64,
        };

        // The UI knows this transfer by `si.id` (the `ble://<name>` endpoint
        // id) -- a Disconnected report under any other id renders as a
        // detached "Unknown" card.
        let report_id = si.id.clone();
        let mut or = OutboundRequest::new(
            self.endpoint_id,
            stream,
            si.id,
            self.sender.clone(),
            si.ob,
            rdi,
        );
        if let Some(router) = &self.bwu_router {
            or.set_bwu_router(router.clone());
        }
        if total_bytes <= SMALL_SEND_BYTES {
            // BLE_L2CAP (10) only: the phone (advertiser) has no Wi-Fi medium
            // in common with us, so it never offers an upgrade.
            info!("{INNER_NAME}: {total_bytes}-byte payload; BLE only, no Wi-Fi upgrade");
            or.set_mediums(vec![10]);
        } else {
            // Advertise WIFI_LAN (5) + WIFI_DIRECT (8) + WIFI_HOTSPOT (3) +
            // BLE_L2CAP (10). The phone (advertiser) picks the best and offers it:
            // same LAN → WIFI_LAN (we connect to its ip:port); no shared LAN →
            // WIFI_DIRECT (it hosts its own group, we join it). Either way the
            // payload leaves BLE for Wi-Fi speed.
            or.set_mediums(vec![5, 8, 3, 10]);
        }

        or.send_connection_request().await?;
        or.send_ukey2_client_init().await?;

        self.drive_outbound(ctk, or, report_id).await;
        Ok(())
    }

    /// Drives an outbound transfer to completion, reporting a Disconnected state
    /// on an unexpected error. Generic over the transport (`TcpStream` for
    /// Wi-Fi, the BLE-backed stream for L2CAP).
    async fn drive_outbound<S>(
        &self,
        ctk: CancellationToken,
        mut or: OutboundRequest<S>,
        report_id: String,
    ) where
        S: tokio::io::AsyncRead + tokio::io::AsyncWrite + Unpin + crate::hdl::WifiUpgradable,
    {
        loop {
            tokio::select! {
                _ = ctk.cancelled() => {
                    info!("{INNER_NAME}: tracker cancelled, breaking");
                    break;
                },
                r = or.handle() => {
                    if let Err(e) = r {
                        match e.downcast_ref() {
                            Some(AppError::NotAnError) => break,
                            None => {
                                if or.state.state == TransferState::Initial {
                                    break;
                                }

                                if or.state.state != TransferState::Finished && or.state.state != TransferState::Cancelled {
                                    let _ = self.sender.clone().send(ChannelMessage {
                                        id: report_id.clone(),
                                        msg: channel::Message::Client(MessageClient {
                                            kind: TransferKind::Outbound,
                                            state: Some(TransferState::Disconnected),
                                            metadata: Default::default()
                                        }),
                                    });
                                }
                                if or.state.state == TransferState::Finished {
                                    // The peer closing after a completed transfer is normal.
                                    debug!("{INNER_NAME}: connection closed after transfer: {e}");
                                } else {
                                    error!("{INNER_NAME}: error while handling client: {e} ({:?})", or.state.state);
                                }
                                break;
                            }
                        }
                    }
                }
            }
        }
    }
}

#[cfg(all(feature = "experimental", target_os = "linux"))]
async fn peek_bwu_intro(socket: &TcpStream) -> Option<String> {
    let mut pbuf = [0u8; 1024];
    let deadline = tokio::time::Instant::now() + std::time::Duration::from_secs(2);
    loop {
        let remaining = deadline.saturating_duration_since(tokio::time::Instant::now());
        if remaining.is_zero() {
            return None;
        }
        let n = match tokio::time::timeout(remaining, socket.peek(&mut pbuf)).await {
            Ok(Ok(0)) | Ok(Err(_)) | Err(_) => return None,
            Ok(Ok(n)) => n,
        };
        if n >= 4 {
            let frame_len = u32::from_be_bytes([pbuf[0], pbuf[1], pbuf[2], pbuf[3]]) as usize;
            if frame_len == 0 || 4 + frame_len > pbuf.len() {
                // Not a tiny BWU CLIENT_INTRODUCTION frame; let InboundRequest handle it.
                return None;
            }
            if n >= 4 + frame_len {
                return crate::hdl::peek_client_introduction(&pbuf[..n]);
            }
        }
        tokio::time::sleep(std::time::Duration::from_millis(5)).await;
    }
}

#[cfg(all(feature = "experimental", target_os = "linux"))]
fn parse_ble_direct_target(spec: &str) -> Option<(bluer::Address, Option<u16>)> {
    let spec = spec.trim();
    if spec.is_empty() {
        return None;
    }
    if let Some((addr_str, psm_str)) = spec
        .split_once(" PSM #")
        .or_else(|| spec.split_once('#'))
    {
        let addr: bluer::Address = addr_str.trim().parse().ok()?;
        let psm: u16 = psm_str.trim().parse().ok()?;
        if psm == 0 {
            return None;
        }
        Some((addr, Some(psm)))
    } else {
        let addr: bluer::Address = spec.parse().ok()?;
        Some((addr, None))
    }
}

#[cfg(all(test, feature = "experimental", target_os = "linux"))]
mod tests {
    use super::parse_ble_direct_target;

    #[test]
    fn parses_ble_direct_target_formats() {
        let (addr, psm) = parse_ble_direct_target("23:D1:81:CF:8D:C7 PSM #128").unwrap();
        assert_eq!(addr.to_string(), "23:D1:81:CF:8D:C7");
        assert_eq!(psm, Some(128));

        let (addr2, psm2) = parse_ble_direct_target("23:D1:81:CF:8D:C7#129").unwrap();
        assert_eq!(addr2.to_string(), "23:D1:81:CF:8D:C7");
        assert_eq!(psm2, Some(129));

        let (addr3, psm3) = parse_ble_direct_target("23:D1:81:CF:8D:C7").unwrap();
        assert_eq!(addr3.to_string(), "23:D1:81:CF:8D:C7");
        assert_eq!(psm3, None);

        assert!(parse_ble_direct_target("").is_none());
        assert!(parse_ble_direct_target("23:D1:81:CF:8D:C7 PSM #0").is_none());
        assert!(parse_ble_direct_target("10.72.87.31:12345").is_none());
    }
}
