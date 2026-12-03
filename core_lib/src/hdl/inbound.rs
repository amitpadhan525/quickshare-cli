use std::fs::File;
use std::os::unix::fs::FileExt;
use std::path::PathBuf;
use std::time::Duration;

use anyhow::{Context, anyhow};
use bytes::Bytes;
use hmac::{Hmac, KeyInit, Mac};
use libaes::{AES_256_KEY_LEN, Cipher};
use p256::ecdh::diffie_hellman;
use p256::elliptic_curve::sec1::ToSec1Point;
use prost::Message;
use rand::RngExt;
use sha2::{Digest, Sha256, Sha512};
use tokio::io::{AsyncRead, AsyncWrite, AsyncWriteExt};
use tokio::net::TcpStream;
use tokio::sync::broadcast::{Receiver, Sender};

use super::{InnerState, TransferState};
use crate::channel::{self, ChannelMessage, MessageClient, TransferAction, TransferKind};
use crate::hdl::TextPayloadInfo;
use crate::hdl::info::{InternalFileInfo, TransferMetadata, TransferPayload, TransferPayloadKind};
use crate::location_nearby_connections::payload_transfer_frame::{
    PacketType, PayloadChunk, PayloadHeader, payload_header,
};
use crate::location_nearby_connections::{KeepAliveFrame, OfflineFrame, PayloadTransferFrame};
use crate::securegcm::ukey2_alert::AlertType;
use crate::securegcm::{
    DeviceToDeviceMessage, GcmMetadata, Type, Ukey2Alert, Ukey2ClientFinished, Ukey2ClientInit,
    Ukey2HandshakeCipher, Ukey2Message, Ukey2ServerInit, ukey2_message,
};
use crate::securemessage::{
    EcP256PublicKey, EncScheme, GenericPublicKey, Header, HeaderAndBody, PublicKeyType,
    SecureMessage, SigScheme,
};
use crate::sharing_nearby::wifi_credentials_metadata::SecurityType;
use crate::sharing_nearby::{paired_key_result_frame, text_metadata};
use crate::utils::{
    DeviceType, RemoteDeviceInfo, encode_point, gen_ecdsa_keypair, gen_random, get_download_dir,
    hkdf_extract_expand, p256_public_key, stream_read_exact, to_four_digit_string,
};
use crate::{location_nearby_connections, sharing_nearby};

type HmacSha256 = Hmac<Sha256>;

const SANE_FRAME_LENGTH: i32 = 5 * 1024 * 1024;
const SANITY_DURATION: Duration = Duration::from_micros(10);

#[cfg(test)]
mod dest_name_tests {
    use super::dest_file_name;

    #[test]
    fn fixes_generic_extension_from_mime() {
        // The observed case: a PDF sent as a .tmp cache file.
        assert_eq!(
            dest_file_name("cache123.tmp", "application/pdf"),
            "cache123.pdf"
        );
        // No extension + a known MIME type → gains the right one.
        assert!(dest_file_name("noext", "application/pdf").ends_with(".pdf"));
        // A good, specific extension is left alone.
        assert_eq!(dest_file_name("photo.jpg", "image/jpeg"), "photo.jpg");
        assert_eq!(dest_file_name("real.pdf", "application/pdf"), "real.pdf");
        // Unknown/default MIME type → keep the sender's name untouched.
        assert_eq!(
            dest_file_name("data.tmp", "application/octet-stream"),
            "data.tmp"
        );
    }
}

/// Pick the on-disk name for a received file: keep the sender's name, but if its
/// extension is missing or generic (e.g. a `.tmp` cache file), fix it from the
/// declared MIME type so e.g. a PDF sent as `cache123.tmp` lands as `cache123.pdf`.
fn dest_file_name(name: &str, mime_type: &str) -> String {
    let path = std::path::Path::new(name);
    let ext = path
        .extension()
        .and_then(|e| e.to_str())
        .map(|e| e.to_ascii_lowercase());
    let generic = matches!(
        ext.as_deref(),
        None | Some("tmp") | Some("bin") | Some("dat")
    );
    if !generic || mime_type.is_empty() || mime_type == "application/octet-stream" {
        return name.to_string();
    }
    match mime_guess::get_mime_extensions_str(mime_type).and_then(|exts| exts.first()) {
        Some(good) => path.with_extension(good).to_string_lossy().into_owned(),
        None => name.to_string(),
    }
}

/// If `buf` begins with a complete `[len][OfflineFrame]` that is a bandwidth-upgrade
/// CLIENT_INTRODUCTION, returns the peer's endpoint_id. Used by the TCP server to
/// route an upgraded connection to its in-flight BLE session instead of treating it
/// as a fresh transfer. Returns None if not (yet) a client introduction.
pub fn peek_client_introduction(buf: &[u8]) -> Option<String> {
    use location_nearby_connections::bandwidth_upgrade_negotiation_frame::EventType;
    if buf.len() < 4 {
        return None;
    }
    let len = u32::from_be_bytes([buf[0], buf[1], buf[2], buf[3]]) as usize;
    if len == 0 || buf.len() < 4 + len {
        return None;
    }
    let frame = OfflineFrame::decode(&buf[4..4 + len]).ok()?;
    let v1 = frame.v1?;
    if v1.r#type() != location_nearby_connections::v1_frame::FrameType::BandwidthUpgradeNegotiation
    {
        return None;
    }
    let bwu = v1.bandwidth_upgrade_negotiation?;
    if bwu.event_type() != EventType::ClientIntroduction {
        return None;
    }
    Some(bwu.client_introduction?.endpoint_id().to_string())
}

/// Read one length-prefixed `[4-byte len][frame]` message from a stream (plaintext).
#[cfg(all(feature = "experimental", target_os = "linux"))]
pub(crate) async fn read_frame_from<R: AsyncRead + Unpin>(
    stream: &mut R,
) -> Result<Vec<u8>, anyhow::Error> {
    let mut len_buf = [0u8; 4];
    stream_read_exact(stream, &mut len_buf).await?;
    let len = u32::from_be_bytes(len_buf) as usize;
    if len == 0 || len > SANE_FRAME_LENGTH as usize {
        return Err(anyhow!("bad frame length {len}"));
    }
    let mut data = vec![0u8; len];
    stream_read_exact(stream, &mut data).await?;
    Ok(data)
}

/// Write a length-prefixed `[4-byte len][frame]` message to a stream (plaintext).
#[cfg(all(feature = "experimental", target_os = "linux"))]
async fn send_frame_on<W: AsyncWrite + Unpin>(
    stream: &mut W,
    data: &[u8],
) -> Result<(), anyhow::Error> {
    let mut buf = Vec::with_capacity(4 + data.len());
    buf.extend_from_slice(&(data.len() as u32).to_be_bytes());
    buf.extend_from_slice(data);
    stream.write_all(&buf).await?;
    stream.flush().await?;
    Ok(())
}

#[derive(Debug)]
pub struct InboundRequest<S = TcpStream> {
    socket: S,
    pub state: InnerState,
    sender: Sender<ChannelMessage>,
    receiver: Receiver<ChannelMessage>,
    /// Set (BLE sessions) to enable offering a Wi-Fi bandwidth upgrade once the
    /// encrypted connection is established.
    bwu_tcp_port: Option<u16>,
    /// Set by the state machine when it's time to run the bandwidth-upgrade
    /// handoff; consumed by the BLE session loop (which owns a MigratableStream).
    bwu_pending: bool,
    /// Wi-Fi upgrade retries used so far (the phone's Wi-Fi often returns a
    /// few seconds into a BLE-only transfer).
    bwu_attempts: u8,
    /// WIFI_LAN offers made after the user accepted; caps the post-consent
    /// delay before falling back to the hotspot.
    post_accept_lan_tries: u8,
    /// When to re-offer the Wi-Fi upgrade, if scheduled.
    bwu_retry_at: Option<tokio::time::Instant>,
    /// The sender's advertised LAN address (from its ConnectionRequest's
    /// medium_metadata); decides the bandwidth-upgrade path.
    remote_ip: Option<[u8; 4]>,
    /// The sender's 4-byte Nearby endpoint id (from ConnectionRequest), used
    /// to route multiplexed BWU connections on the shared port (e.g. 45333).
    remote_endpoint_id: Option<String>,
    /// Whether the sender advertised host capability (`support_wifi_hotspot_host`
    /// or `support_wifi_direct_group_owner`) and specifically Wi-Fi Direct GO.
    remote_can_host: (bool, bool),
    /// Host our own hotspot for the next upgrade attempt (no shared LAN with
    /// the sender, or the LAN offer already failed once).
    bwu_try_hotspot: bool,
    /// Keeps a hotspot we host for the upgrade alive for the length of the
    /// transfer; torn down (and Wi-Fi restored) on drop.
    #[cfg(all(feature = "experimental", target_os = "linux"))]
    hotspot_guard: Option<crate::hdl::HotspotGuard>,
    /// Keeps our membership of a peer-hosted Wi-Fi Direct / hotspot network
    /// alive for the length of the transfer; restores prior Wi-Fi on drop.
    #[cfg(all(feature = "experimental", target_os = "linux"))]
    join_guard: Option<crate::hdl::JoinGuard>,
    /// Shared BWU connection router for port-multiplexed upgrades (port 45333).
    #[cfg(all(feature = "experimental", target_os = "linux"))]
    bwu_router: Option<crate::hdl::BwuRouter>,
    /// True once an upgrade channel negotiated disabling UKEY2 encryption.
    plaintext_channel: bool,
    /// Avoid repeating the missing-dnsmasq warning on retries.
    warned_no_dnsmasq: bool,
    /// Rate-limits progress broadcasts during high-speed transfers.
    last_progress_emit: Option<tokio::time::Instant>,
}

impl<S: AsyncRead + AsyncWrite + Unpin> InboundRequest<S> {
    pub fn new(socket: S, id: String, sender: Sender<ChannelMessage>) -> Self {
        let receiver = sender.subscribe();

        Self {
            socket,
            state: InnerState {
                id,
                server_seq: 0,
                client_seq: 0,
                state: TransferState::Initial,
                encryption_done: true,
                ..Default::default()
            },
            sender,
            receiver,
            bwu_tcp_port: None,
            bwu_pending: false,
            bwu_attempts: 0,
            post_accept_lan_tries: 0,
            bwu_retry_at: None,
            remote_ip: None,
            remote_endpoint_id: None,
            remote_can_host: (false, false),
            bwu_try_hotspot: false,
            #[cfg(all(feature = "experimental", target_os = "linux"))]
            hotspot_guard: None,
            #[cfg(all(feature = "experimental", target_os = "linux"))]
            join_guard: None,
            #[cfg(all(feature = "experimental", target_os = "linux"))]
            bwu_router: None,
            plaintext_channel: false,
            warned_no_dnsmasq: false,
            last_progress_emit: None,
        }
    }

    /// Enable Wi-Fi bandwidth upgrade for this (BLE) session.
    pub fn set_bwu_tcp_port(&mut self, port: u16) {
        self.bwu_tcp_port = Some(port);
    }

    /// Attach the shared BWU router so upgrades multiplex onto `TcpServer`'s port.
    #[cfg(all(feature = "experimental", target_os = "linux"))]
    pub fn set_bwu_router(&mut self, router: crate::hdl::BwuRouter) {
        self.bwu_router = Some(router);
    }

    /// Consume the "run the bandwidth upgrade now" flag.
    pub fn take_bwu_pending(&mut self) -> bool {
        std::mem::take(&mut self.bwu_pending)
    }

    /// Schedule a Wi-Fi upgrade re-offer with backoff. A transfer that fell
    /// back to BLE stays painfully slow otherwise; the phone's Wi-Fi usually
    /// comes back a few seconds after it leaves the share-sheet scan.
    fn schedule_bwu_retry(&mut self) {
        const DELAYS: [u64; 3] = [6, 15, 30];
        if self.bwu_tcp_port.is_none() {
            return;
        }
        let Some(delay) = DELAYS.get(self.bwu_attempts as usize) else {
            return;
        };
        self.bwu_attempts += 1;
        self.bwu_retry_at = Some(tokio::time::Instant::now() + Duration::from_secs(*delay));
        info!("BWU: will re-offer the Wi-Fi upgrade in {delay}s");
    }

    /// A WIFI_LAN offer failed (or timed out). The phone's share screen drops
    /// its Wi-Fi during discovery and rejoins a few seconds after the
    /// connection lands — an early failure usually just means "not back on
    /// the network yet". The hotspot can't start before the user accepts
    /// anyway (consent gate), so LAN re-offers during the consent window are
    /// free; after acceptance one quick LAN attempt is allowed before the
    /// disruptive hotspot, keeping the genuinely-LAN-less case only a couple
    /// of seconds slower than escalating immediately.
    fn bwu_failure_fallback(&mut self) {
        // Guard the one-time initial path pick in do_bwu.
        self.bwu_attempts = self.bwu_attempts.saturating_add(1);
        let accepted = self.state.state == TransferState::ReceivingFiles;
        let lan_plausible = crate::utils::local_ipv4().is_some();
        if lan_plausible && !accepted {
            self.bwu_try_hotspot = false;
            self.bwu_retry_at = Some(tokio::time::Instant::now() + Duration::from_secs(4));
            info!("BWU: will re-offer WIFI_LAN in 4s (hotspot is gated on consent anyway)");
        } else if lan_plausible && self.post_accept_lan_tries == 0 {
            self.post_accept_lan_tries += 1;
            self.bwu_try_hotspot = false;
            self.bwu_retry_at = Some(tokio::time::Instant::now() + Duration::from_secs(1));
            info!("BWU: one quick WIFI_LAN check in 1s, then hotspot");
        } else {
            self.bwu_try_hotspot = true;
            self.bwu_retry_at = Some(tokio::time::Instant::now() + Duration::from_secs(1));
            info!("BWU: falling back to the hotspot path in 1s");
        }
    }

    /// True once a scheduled upgrade re-offer is due (consumes the schedule).
    pub fn bwu_retry_due(&mut self) -> bool {
        match self.bwu_retry_at {
            Some(at) if tokio::time::Instant::now() >= at => {
                self.bwu_retry_at = None;
                true
            }
            _ => false,
        }
    }

    /// Build a BANDWIDTH_UPGRADE_NEGOTIATION OfflineFrame for the given event.
    fn bwu_frame(
        event_type: location_nearby_connections::bandwidth_upgrade_negotiation_frame::EventType,
        upgrade_path_info: Option<
            location_nearby_connections::bandwidth_upgrade_negotiation_frame::UpgradePathInfo,
        >,
        client_introduction: Option<
            location_nearby_connections::bandwidth_upgrade_negotiation_frame::ClientIntroduction,
        >,
    ) -> OfflineFrame {
        use location_nearby_connections::BandwidthUpgradeNegotiationFrame;
        OfflineFrame {
            version: Some(location_nearby_connections::offline_frame::Version::V1.into()),
            v1: Some(location_nearby_connections::V1Frame {
                r#type: Some(
                    location_nearby_connections::v1_frame::FrameType::BandwidthUpgradeNegotiation
                        .into(),
                ),
                bandwidth_upgrade_negotiation: Some(BandwidthUpgradeNegotiationFrame {
                    event_type: Some(event_type.into()),
                    upgrade_path_info,
                    client_introduction,
                    client_introduction_ack: None,
                }),
                ..Default::default()
            }),
        }
    }

    /// Offer a Wi-Fi-LAN bandwidth upgrade: send an encrypted UPGRADE_PATH_AVAILABLE
    /// over the current (BLE) channel advertising our TCP ip:port.
    async fn send_upgrade_path_available(&mut self, port: u16) -> Result<(), anyhow::Error> {
        use location_nearby_connections::bandwidth_upgrade_negotiation_frame::{
            EventType, UpgradePathInfo,
            upgrade_path_info::{Medium, WifiLanSocket},
        };

        let ip = crate::utils::local_ipv4()
            .ok_or_else(|| anyhow!("no local IPv4 address for bandwidth upgrade"))?;
        info!(
            "BWU: offering WIFI_LAN upgrade at {}.{}.{}.{}:{port}",
            ip[0], ip[1], ip[2], ip[3]
        );

        let frame = Self::bwu_frame(
            EventType::UpgradePathAvailable,
            Some(UpgradePathInfo {
                medium: Some(Medium::WifiLan.into()),
                wifi_lan_socket: Some(WifiLanSocket {
                    ip_address: Some(ip.to_vec()),
                    wifi_port: Some(port as i32),
                }),
                supports_client_introduction_ack: Some(true),
                ..Default::default()
            }),
            None,
        );
        self.encrypt_and_send(&frame).await
    }

    /// Build a plaintext CLIENT_INTRODUCTION_ACK (sent over the new TCP channel).
    fn bwu_ack_frame() -> OfflineFrame {
        use location_nearby_connections::BandwidthUpgradeNegotiationFrame;
        use location_nearby_connections::bandwidth_upgrade_negotiation_frame::{
            ClientIntroductionAck, EventType,
        };
        OfflineFrame {
            version: Some(location_nearby_connections::offline_frame::Version::V1.into()),
            v1: Some(location_nearby_connections::V1Frame {
                r#type: Some(
                    location_nearby_connections::v1_frame::FrameType::BandwidthUpgradeNegotiation
                        .into(),
                ),
                bandwidth_upgrade_negotiation: Some(BandwidthUpgradeNegotiationFrame {
                    event_type: Some(EventType::ClientIntroductionAck.into()),
                    client_introduction_ack: Some(ClientIntroductionAck {}),
                    ..Default::default()
                }),
                ..Default::default()
            }),
        }
    }

    async fn read_raw_frame<R: AsyncRead + Unpin>(
        stream: &mut R,
    ) -> Result<Vec<u8>, anyhow::Error> {
        let mut len_buf = [0u8; 4];
        stream_read_exact(stream, &mut len_buf).await?;
        let msg_len = u32::from_be_bytes(len_buf) as usize;
        if msg_len == 0 || msg_len > SANE_FRAME_LENGTH as usize {
            return Err(anyhow!("bad frame length {msg_len}"));
        }
        let mut data = vec![0u8; msg_len];
        stream_read_exact(stream, &mut data).await?;
        Ok(data)
    }

    async fn decrypt_offline_frame(&mut self, data: &[u8]) -> Result<OfflineFrame, anyhow::Error> {
        if self.plaintext_channel {
            return Ok(OfflineFrame::decode(data)?);
        }
        let smsg = SecureMessage::decode(data)?;
        let hmac_key = self
            .state
            .recv_hmac_key
            .as_ref()
            .ok_or_else(|| anyhow!("missing recv hmac key"))?;
        let mut hmac = HmacSha256::new_from_slice(hmac_key)?;
        hmac.update(&smsg.header_and_body);
        if hmac.verify_slice(&smsg.signature).is_err() {
            return Err(anyhow!("hmac!=signature"));
        }
        let header_and_body = HeaderAndBody::decode(&*smsg.header_and_body)?;
        let iv = header_and_body.header.iv();
        if iv.len() != 16 {
            return Err(anyhow!("invalid AES IV length: {}", iv.len()));
        }
        let key = self
            .state
            .decrypt_key
            .as_ref()
            .ok_or_else(|| anyhow!("missing decrypt key"))?;
        let mut cipher = Cipher::new_256(key[..AES_256_KEY_LEN].try_into()?);
        cipher.set_auto_padding(true);
        let decrypted = cipher.cbc_decrypt(iv, &header_and_body.body);
        let d2d_msg = DeviceToDeviceMessage::decode(&*decrypted)?;

        let seq = self.get_client_seq_inc().await;
        if d2d_msg.sequence_number() != seq {
            return Err(anyhow!(
                "seq invalid ({} vs {})",
                d2d_msg.sequence_number(),
                seq
            ));
        }
        Ok(OfflineFrame::decode(d2d_msg.message())?)
    }

    /// Read one encrypted frame from the current channel and return the decrypted
    /// OfflineFrame (advancing client_seq). Used to drain the BLE channel during a
    /// bandwidth upgrade without dispatching to the payload state machine.
    async fn read_encrypted_offline_frame(&mut self) -> Result<OfflineFrame, anyhow::Error> {
        let data = Self::read_raw_frame(&mut self.socket).await?;
        self.decrypt_offline_frame(&data).await
    }

    async fn handle_channel_msg(&mut self, channel_msg: ChannelMessage) -> Result<(), anyhow::Error> {
        if channel_msg.id != self.state.id {
            return Ok(());
        }

        if let channel::Message::Lib { action } = &channel_msg.msg {
            debug!("inbound: got: {:?}", channel_msg);
            match action {
                TransferAction::ConsentAccept => {
                    self.accept_transfer().await?;
                }
                TransferAction::ConsentDecline => {
                    self.update_state(
                        |e| {
                            e.state = TransferState::Rejected;
                        },
                        true,
                    )
                    .await;

                    self.reject_transfer(Some(
                        sharing_nearby::connection_response_frame::Status::Reject,
                    ))
                    .await?;
                    return Err(anyhow!(crate::errors::AppError::NotAnError));
                }
                TransferAction::TransferCancel => {
                    self.update_state(
                        |e| {
                            e.state = TransferState::Cancelled;
                        },
                        true,
                    )
                    .await;
                    self.disconnection().await?;
                    return Err(anyhow!(crate::errors::AppError::NotAnError));
                }
            }
        }
        Ok(())
    }

    pub async fn handle(&mut self) -> Result<(), anyhow::Error> {
        // Buffer for the 4-byte length
        let mut length_buf = [0u8; 4];
        let bwu_retry_at = self.bwu_retry_at;

        tokio::select! {
            i = self.receiver.recv() => {
                match i {
                    Ok(channel_msg) => self.handle_channel_msg(channel_msg).await?,
                    Err(tokio::sync::broadcast::error::RecvError::Lagged(_)) => {}
                    Err(e) => {
                        error!("inbound: channel error: {}", e);
                    }
                }
            },
            _ = async {
                match bwu_retry_at {
                    Some(at) => tokio::time::sleep_until(at).await,
                    None => std::future::pending::<()>().await,
                }
            } => {
                // Return cleanly so the session loop runs due BWU retries even if the peer is quiet.
                return Ok(());
            },
            h = stream_read_exact(&mut self.socket, &mut length_buf) => {
                h?;

                self._handle(length_buf).await?
            }
        }

        Ok(())
    }

    pub async fn _handle(&mut self, length_buf: [u8; 4]) -> Result<(), anyhow::Error> {
        let msg_length = u32::from_be_bytes(length_buf) as usize;
        // Ensure the message length is not unreasonably big to avoid allocation attacks
        if msg_length > SANE_FRAME_LENGTH as usize {
            error!("Message length too big");
            return Err(anyhow!("value"));
        }

        // Allocate buffer for the actual message and read it
        let mut frame_data = vec![0u8; msg_length];
        stream_read_exact(&mut self.socket, &mut frame_data).await?;

        let current_state = &self.state;
        // Now determine what will be the request type based on current state
        match current_state.state {
            TransferState::Initial => {
                debug!("Handling State::Initial frame");
                let frame = location_nearby_connections::OfflineFrame::decode(&*frame_data)?;
                let rdi = self.process_connection_request(&frame)?;
                info!("RemoteDeviceInfo: {:?}", rdi);

                // Advance current state
                self.update_state(
                    |e: &mut InnerState| {
                        e.state = TransferState::ReceivedConnectionRequest;
                        e.remote_device_info = Some(rdi);
                    },
                    false,
                )
                .await;
            }
            TransferState::ReceivedConnectionRequest => {
                debug!("Handling State::ReceivedConnectionRequest frame");
                let msg = Ukey2Message::decode(&*frame_data)?;
                self.process_ukey2_client_init(&msg).await?;

                self.update_state(
                    |e: &mut InnerState| {
                        e.state = TransferState::SentUkeyServerInit;
                        e.client_init_msg_data = Some(frame_data);
                    },
                    false,
                )
                .await;
            }
            TransferState::SentUkeyServerInit => {
                debug!("Handling State::SentUkeyServerInit frame");
                let msg = Ukey2Message::decode(&*frame_data)?;
                self.process_ukey2_client_finish(&msg, &frame_data).await?;

                self.update_state(
                    |e: &mut InnerState| {
                        e.state = TransferState::ReceivedUkeyClientFinish;
                    },
                    false,
                )
                .await;
            }
            TransferState::ReceivedUkeyClientFinish => {
                debug!("Handling State::ReceivedUkeyClientFinish frame");
                let frame = location_nearby_connections::OfflineFrame::decode(&*frame_data)?;
                self.process_connection_response(&frame).await?;

                self.update_state(
                    |e: &mut InnerState| {
                        e.state = TransferState::SentConnectionResponse;
                    },
                    false,
                )
                .await;
            }
            _ => {
                if self.plaintext_channel {
                    let offline = location_nearby_connections::OfflineFrame::decode(&*frame_data)?;
                    self.process_offline_frame(offline).await?;
                } else {
                    trace!("Handling SecureMessage frame");
                    let smsg = SecureMessage::decode(&*frame_data)?;
                    self.decrypt_and_process_secure_message(&smsg).await?;
                }
            }
        }

        Ok(())
    }

    fn process_connection_request(
        &mut self,
        frame: &location_nearby_connections::OfflineFrame,
    ) -> Result<RemoteDeviceInfo, anyhow::Error> {
        let v1_frame = frame
            .v1
            .as_ref()
            .ok_or_else(|| anyhow!("Missing required fields"))?;

        if v1_frame.r#type() != location_nearby_connections::v1_frame::FrameType::ConnectionRequest
        {
            return Err(anyhow!(format!(
                "Unexpected frame type: {:?}",
                v1_frame.r#type()
            )));
        }

        let connection_request = v1_frame
            .connection_request
            .as_ref()
            .ok_or_else(|| anyhow!("Missing required fields"))?;

        // The sender's advertised LAN address picks the upgrade path later:
        // same subnet → offer our LAN socket; different/absent → host a hotspot.
        self.remote_ip = connection_request
            .medium_metadata
            .as_ref()
            .and_then(|m| m.ip_address.as_ref())
            .and_then(|b| <[u8; 4]>::try_from(b.as_slice()).ok());
        self.remote_endpoint_id = connection_request.endpoint_id.clone();
        self.remote_can_host = connection_request
            .medium_metadata
            .as_ref()
            .and_then(|m| m.medium_role.as_ref())
            .map(|r| {
                let direct = r.support_wifi_direct_group_owner();
                let hotspot = r.support_wifi_hotspot_host();
                (direct || hotspot, direct)
            })
            .unwrap_or((false, false));

        let endpoint_info = connection_request
            .endpoint_info
            .as_ref()
            .ok_or_else(|| anyhow!("Missing endpoint info"))?;

        // Check if endpoint info length is greater than 17
        if endpoint_info.len() <= 17 {
            return Err(anyhow!("Endpoint info too short"));
        }

        let device_name_length = endpoint_info[17] as usize;
        // Validate length including device name
        if endpoint_info.len() < device_name_length + 18 {
            return Err(anyhow!(
                "Endpoint info too short to contain the device name"
            ));
        }

        // Extract and validate device name based on length
        let device_name = std::str::from_utf8(&endpoint_info[18..(18 + device_name_length)])
            .map_err(|_| anyhow!("Device name is not valid UTF-8"))?;

        // Parsing the device type
        let raw_device_type = (endpoint_info[0] & 7) >> 1_usize;

        Ok(RemoteDeviceInfo {
            name: device_name.to_string(),
            device_type: DeviceType::from_raw_value(raw_device_type),
        })
    }

    async fn process_ukey2_client_init(&mut self, msg: &Ukey2Message) -> Result<(), anyhow::Error> {
        if msg.message_type() != ukey2_message::Type::ClientInit {
            self.send_ukey2_alert(AlertType::BadMessageType).await?;
            return Err(anyhow!(
                "UKey2: message_type({:?}) != ClientInit",
                msg.message_type
            ));
        }

        let client_init = match Ukey2ClientInit::decode(msg.message_data()) {
            Ok(uk2ci) => uk2ci,
            Err(e) => {
                self.send_ukey2_alert(AlertType::BadMessageData).await?;
                return Err(anyhow!("UKey2: Ukey2ClientInit::decode: {}", e));
            }
        };

        if client_init.version() != 1 {
            self.send_ukey2_alert(AlertType::BadVersion).await?;
            return Err(anyhow!("UKey2: client_init.version != 1"));
        }

        if client_init.random().len() != 32 {
            self.send_ukey2_alert(AlertType::BadRandom).await?;
            return Err(anyhow!("UKey2: client_init.random.len != 32"));
        }

        // Searching for preferred cipher commitment
        let mut found = false;
        for commitment in &client_init.cipher_commitments {
            trace!("CipherCommitment: {:?}", commitment.handshake_cipher());
            if Ukey2HandshakeCipher::P256Sha512 == commitment.handshake_cipher() {
                found = true;
                self.update_state(
                    |e| {
                        e.cipher_commitment = Some(commitment.clone());
                    },
                    false,
                )
                .await;
                break;
            }
        }

        if !found {
            self.send_ukey2_alert(AlertType::BadHandshakeCipher).await?;
            return Err(anyhow!("UKey2: badHandshakeCipher"));
        }

        if client_init.next_protocol() != "AES_256_CBC-HMAC_SHA256" {
            self.send_ukey2_alert(AlertType::BadNextProtocol).await?;
            return Err(anyhow!(
                "UKey2: badNextProtocol: {}",
                client_init.next_protocol()
            ));
        }

        let (secret_key, public_key) = gen_ecdsa_keypair();

        let encoded_point = public_key.to_sec1_point(false);
        let x = encoded_point.x().unwrap();
        let y = encoded_point.y().unwrap();

        let pkey = GenericPublicKey {
            r#type: PublicKeyType::EcP256.into(),
            ec_p256_public_key: Some(EcP256PublicKey {
                x: encode_point(Bytes::from(x.to_vec()))?,
                y: encode_point(Bytes::from(y.to_vec()))?,
            }),
            ..Default::default()
        };

        let server_init = Ukey2ServerInit {
            version: Some(1),
            random: Some(rand::rng().random::<[u8; 32]>().to_vec()),
            handshake_cipher: Some(Ukey2HandshakeCipher::P256Sha512.into()),
            public_key: Some(pkey.encode_to_vec()),
        };

        let server_init_msg = Ukey2Message {
            message_type: Some(ukey2_message::Type::ServerInit.into()),
            message_data: Some(server_init.encode_to_vec()),
        };

        let server_init_data = server_init_msg.encode_to_vec();
        self.update_state(
            |e| {
                e.private_key = Some(secret_key);
                e.public_key = Some(public_key);
                e.server_init_data = Some(server_init_data.clone());
            },
            false,
        )
        .await;

        self.send_frame(server_init_data).await?;

        Ok(())
    }

    async fn process_ukey2_client_finish(
        &mut self,
        msg: &Ukey2Message,
        frame_data: &Vec<u8>,
    ) -> Result<(), anyhow::Error> {
        if msg.message_type() != ukey2_message::Type::ClientFinish {
            self.send_ukey2_alert(AlertType::BadMessageType).await?;
            return Err(anyhow!(
                "UKey2: message_type({:?}) != ClientFinish",
                msg.message_type
            ));
        }

        let sha512 = Sha512::digest(frame_data);
        if self.state.cipher_commitment.as_ref().unwrap().commitment() != &sha512[..] {
            error!("cipher_commitment isn't equals to sha512(frame_data)");
            return Err(anyhow!("UKey2: cipher_commitment != sha512"));
        }

        let client_finish = match Ukey2ClientFinished::decode(msg.message_data()) {
            Ok(uk2cf) => uk2cf,
            Err(e) => {
                return Err(anyhow!("UKey2: Ukey2ClientFinished::decode: {}", e));
            }
        };

        if client_finish.public_key.is_none() {
            return Err(anyhow!("UKey2: client_finish.public_key None"));
        }

        let client_public_key = match GenericPublicKey::decode(client_finish.public_key()) {
            Ok(cpk) => cpk,
            Err(e) => {
                return Err(anyhow!("UKey2: GenericPublicKey::decode: {}", e));
            }
        };

        self.finalize_key_exchange(client_public_key).await?;

        Ok(())
    }

    async fn process_connection_response(
        &mut self,
        frame: &location_nearby_connections::OfflineFrame,
    ) -> Result<(), anyhow::Error> {
        let v1_frame = frame
            .v1
            .as_ref()
            .ok_or_else(|| anyhow!("Missing required fields"))?;

        if v1_frame.r#type() != location_nearby_connections::v1_frame::FrameType::ConnectionResponse
        {
            return Err(anyhow!(format!(
                "Unexpected frame type: {:?}",
                v1_frame.r#type()
            )));
        }

        let response = location_nearby_connections::OfflineFrame {
			version: Some(location_nearby_connections::offline_frame::Version::V1.into()),
			v1: Some(location_nearby_connections::V1Frame {
				r#type: Some(location_nearby_connections::v1_frame::FrameType::ConnectionResponse.into()),
				connection_response: Some(location_nearby_connections::ConnectionResponseFrame {
					response: Some(location_nearby_connections::connection_response_frame::ResponseStatus::Accept.into()),
					os_info: Some(location_nearby_connections::OsInfo {
						r#type: Some(location_nearby_connections::os_info::OsType::Linux.into())
					}),
					..Default::default()
				}),
				..Default::default()
			})
		};

        self.send_frame(response.encode_to_vec()).await?;

        let paired_encryption = sharing_nearby::Frame {
            version: Some(sharing_nearby::frame::Version::V1.into()),
            v1: Some(sharing_nearby::V1Frame {
                r#type: Some(sharing_nearby::v1_frame::FrameType::PairedKeyEncryption.into()),
                paired_key_encryption: Some(sharing_nearby::PairedKeyEncryptionFrame {
                    secret_id_hash: Some(gen_random(6)),
                    signed_data: Some(gen_random(72)),
                    ..Default::default()
                }),
                ..Default::default()
            }),
        };

        self.send_encrypted_frame(&paired_encryption).await?;

        Ok(())
    }

    async fn decrypt_and_process_secure_message(
        &mut self,
        smsg: &SecureMessage,
    ) -> Result<(), anyhow::Error> {
        let hmac_key = self
            .state
            .recv_hmac_key
            .as_ref()
            .ok_or_else(|| anyhow!("missing recv hmac key"))?;
        let mut hmac = HmacSha256::new_from_slice(hmac_key)?;
        hmac.update(&smsg.header_and_body);
        if hmac.verify_slice(&smsg.signature).is_err() {
            return Err(anyhow!("hmac!=signature"));
        }

        let header_and_body = HeaderAndBody::decode(&*smsg.header_and_body)?;

        let iv = header_and_body.header.iv();
        if iv.len() != 16 {
            return Err(anyhow!("invalid AES IV length: {}", iv.len()));
        }
        let msg_data = header_and_body.body;
        let key = self
            .state
            .decrypt_key
            .as_ref()
            .ok_or_else(|| anyhow!("missing decrypt key"))?;

        let mut cipher = Cipher::new_256(key[..AES_256_KEY_LEN].try_into()?);
        cipher.set_auto_padding(true);
        let decrypted = cipher.cbc_decrypt(iv, &msg_data);

        let d2d_msg = DeviceToDeviceMessage::decode(&*decrypted)?;

        let seq = self.get_client_seq_inc().await;
        if d2d_msg.sequence_number() != seq {
            return Err(anyhow!(
                "Error d2d_msg.sequence_number invalid ({} vs {})",
                d2d_msg.sequence_number(),
                seq
            ));
        }

        let offline = location_nearby_connections::OfflineFrame::decode(d2d_msg.message())?;
        self.process_offline_frame(offline).await
    }

    /// Dispatch a decrypted OfflineFrame (payload transfers, keep-alives, …).
    /// Factored out so the bandwidth-upgrade drain can process non-BWU frames the
    /// phone keeps sending over BLE while the upgrade completes.
    async fn process_offline_frame(&mut self, offline: OfflineFrame) -> Result<(), anyhow::Error> {
        let v1_frame = offline
            .v1
            .as_ref()
            .ok_or_else(|| anyhow!("Missing required fields"))?;
        trace!(
            "inbound frame: type={:?} (raw={:?})",
            v1_frame.r#type(),
            v1_frame.r#type
        );
        match v1_frame.r#type() {
            location_nearby_connections::v1_frame::FrameType::PayloadTransfer => {
                trace!("Received FrameType::PayloadTransfer");
                let payload_transfer = v1_frame
                    .payload_transfer
                    .as_ref()
                    .ok_or_else(|| anyhow!("Missing required fields"))?;

                let header = payload_transfer
                    .payload_header
                    .as_ref()
                    .ok_or_else(|| anyhow!("Missing required fields"))?;
                let chunk = payload_transfer
                    .payload_chunk
                    .as_ref()
                    .ok_or_else(|| anyhow!("Missing required fields"))?;

                // Interop forensics: a working peer's exact chunk shape is the
                // template for our own sender (Windows is stricter than
                // Android about these fields).
                trace!(
                    "payload frame: id={} type={:?} total_size={:?} name={:?} sensitive={:?} parent={:?} | chunk offset={:?} index={:?} flags={:?} body_len={}",
                    header.id(),
                    header.r#type(),
                    header.total_size,
                    header.file_name,
                    header.is_sensitive,
                    header.parent_folder,
                    chunk.offset,
                    chunk.index,
                    chunk.flags,
                    chunk.body.as_ref().map(|b| b.len()).unwrap_or(0)
                );

                // Track chunk counts per payload for the AUTO_RESUME answer
                // after a mid-transfer channel switch.
                *self
                    .state
                    .payload_chunk_counts
                    .entry(header.id())
                    .or_insert(0) += 1;

                match header.r#type() {
                    payload_header::PayloadType::Bytes => {
                        info!("Processing PayloadType::Bytes");
                        let payload_id = header.id();

                        if header.total_size() < 0
                            || header.total_size() > SANE_FRAME_LENGTH.into()
                        {
                            self.state.payload_buffers.remove(&payload_id);
                            return Err(anyhow!(
                                "Invalid or oversized Bytes payload size: {}",
                                header.total_size()
                            ));
                        }

                        self.state
                            .payload_buffers
                            .entry(payload_id)
                            .or_insert_with(|| Vec::with_capacity(header.total_size() as usize));

                        // Get the current length of the buffer, if it exists, without holding a mutable borrow.
                        let buffer_len = self.state.payload_buffers.get(&payload_id).unwrap().len();
                        if chunk.offset() != buffer_len as i64 {
                            self.state.payload_buffers.remove(&payload_id);
                            return Err(anyhow!(
                                "Unexpected chunk offset: {}, expected: {}",
                                chunk.offset(),
                                buffer_len
                            ));
                        }

                        let buffer = self.state.payload_buffers.get_mut(&payload_id).unwrap();
                        if let Some(body) = &chunk.body {
                            buffer.extend(body);
                        }

                        if (chunk.flags() & 1) == 1 {
                            debug!("Chunk flags & 1 == 1 ?? End of data ??");

                            if self.state.text_payload.is_some()
                                && self.state.text_payload.as_ref().unwrap().get_i64_value()
                                    == payload_id
                            {
                                info!("Transfer finished");

                                match self.state.text_payload.clone().unwrap() {
                                    TextPayloadInfo::Url(_) => {
                                        let payload = std::str::from_utf8(&buffer)?.to_owned();
                                        self.update_state(
                                            |e| {
                                                if let Some(tmd) = e.transfer_metadata.as_mut() {
                                                    tmd.payload =
                                                        Some(TransferPayload::Url(payload));
                                                }
                                            },
                                            false,
                                        )
                                        .await;
                                    }
                                    TextPayloadInfo::Text(_) => {
                                        let payload = std::str::from_utf8(&buffer)?.to_owned();
                                        self.update_state(
                                            |e| {
                                                if let Some(tmd) = e.transfer_metadata.as_mut() {
                                                    tmd.payload =
                                                        Some(TransferPayload::Text(payload));
                                                }
                                            },
                                            false,
                                        )
                                        .await;
                                    }
                                    // FIXME: ChannelMessage's structure needs to be redone as well
                                    // It needs to have TextPayloadInfo instead of TextPayloadType
                                    TextPayloadInfo::Wifi((_, ssid, security_type)) => {
                                        // ~~Payload seems to be within two DLE (0x10) characters
                                        // At least for WpaPsk, not sure about Wep~~
                                        //
                                        // Nope, that's wrong, my Wi-Fi password just happened to have 16 characters
                                        // which tripped up the previous logic.
                                        //
                                        // So, the password seems to start with 0x0A followed by a byte indicating
                                        // the password or payload length. And, the payload ends with 0x10 0x??
                                        // The last byte is sometimes 00 and other times 01
                                        fn parse_password_payload(
                                            buffer: &mut Vec<u8>,
                                        ) -> anyhow::Result<String>
                                        {
                                            if buffer.len() < 4 {
                                                anyhow::bail!("Buffer too short ({buffer:?})");
                                            }

                                            if buffer[(buffer.len() - 1) - 1] != 0x10 {
                                                anyhow::bail!(
                                                    "Buffer ({buffer:?}) doesn't ends with 0x10 0x?? as expected"
                                                );
                                            }

                                            let len = *buffer
                                                .get(1)
                                                .expect("Validated for minimum length of 4")
                                                as usize;

                                            let payload_buffer = buffer.get(2..2 + len).with_context(||anyhow!( "Buffer too short ({buffer:?}) can't retrieve payload of length {len}"))?;

                                            Ok(String::from_utf8(payload_buffer.to_owned())?)
                                        }

                                        let payload = match security_type {
                                            kind @ SecurityType::UnknownSecurityType => {
                                                kind.as_str_name().into()
                                            }
                                            SecurityType::Open => "".into(),
                                            SecurityType::WpaPsk | SecurityType::Wep => {
                                                parse_password_payload(buffer)
                                                    .inspect_err(|err| error!("{err:#}"))
                                                    .unwrap_or_default()
                                            }
                                        };

                                        self.update_state(
                                            |e| {
                                                if let Some(tmd) = e.transfer_metadata.as_mut() {
                                                    tmd.payload = Some(TransferPayload::Wifi {
                                                        ssid,
                                                        password: payload,
                                                        security_type: security_type,
                                                    });
                                                }
                                            },
                                            false,
                                        )
                                        .await;
                                    }
                                }

                                self.update_state(
                                    |e| {
                                        e.state = TransferState::Finished;
                                    },
                                    true,
                                )
                                .await;
                                self.disconnection().await?;
                                return Err(anyhow!(crate::errors::AppError::NotAnError));
                            } else {
                                let inner_frame = sharing_nearby::Frame::decode(buffer.as_slice())?;
                                self.process_transfer_setup(&inner_frame).await?;
                            }
                        }
                    }
                    payload_header::PayloadType::File => {
                        trace!("Processing PayloadType::File");
                        let payload_id = header.id();

                        let file_internal = self
                            .state
                            .transferred_files
                            .get_mut(&payload_id)
                            .ok_or_else(|| {
                                anyhow!("File payload ID ({}) is not known", payload_id)
                            })?;

                        let current_offset = file_internal.bytes_transferred;
                        if chunk.offset() != current_offset {
                            return Err(anyhow!(
                                "Invalid offset into file {}, expected {}",
                                chunk.offset(),
                                current_offset
                            ));
                        }

                        let chunk_size = chunk.body().len();
                        if current_offset + chunk_size as i64 > file_internal.total_size {
                            return Err(anyhow!(
                                "Transferred file size exceeds previously specified value: {} vs {}",
                                current_offset + chunk_size as i64,
                                file_internal.total_size
                            ));
                        }

                        if !chunk.body().is_empty() {
                            let Some(file) = file_internal.file.as_ref() else {
                                return Err(anyhow!(
                                    "Received file chunk for payload {} before transfer was accepted",
                                    payload_id
                                ));
                            };
                            file.write_all_at(chunk.body(), current_offset as u64)?;
                            file_internal.bytes_transferred += chunk_size as i64;
                            let file_done =
                                file_internal.bytes_transferred >= file_internal.total_size;
                            let now = tokio::time::Instant::now();
                            let inform = file_done
                                || self.last_progress_emit.is_none_or(|t| {
                                    now.duration_since(t) >= Duration::from_millis(50)
                                });
                            if inform {
                                self.last_progress_emit = Some(now);
                            }

                            self.update_state(
                                |e| {
                                    if let Some(tmd) = e.transfer_metadata.as_mut() {
                                        tmd.ack_bytes += chunk_size as u64;
                                    }
                                },
                                inform,
                            )
                            .await;
                        } else if (chunk.flags() & 1) == 1 {
                            self.state.transferred_files.remove(&payload_id);
                            if self.state.transferred_files.is_empty() {
                                info!("Transfer finished");
                                self.update_state(
                                    |e| {
                                        e.state = TransferState::Finished;
                                    },
                                    true,
                                )
                                .await;
                                self.disconnection().await?;
                                return Err(anyhow!(crate::errors::AppError::NotAnError));
                            }
                        }
                    }
                    payload_header::PayloadType::Stream => {
                        error!("Unhandled PayloadType::Stream: {:?}", header.r#type())
                    }
                    payload_header::PayloadType::UnknownPayloadType => {
                        error!(
                            "Invalid PayloadType::UnknownPayloadType: {:?}",
                            header.r#type()
                        )
                    }
                }
            }
            location_nearby_connections::v1_frame::FrameType::KeepAlive => {
                trace!("Sending keepalive");
                self.send_keepalive(true).await?;
            }
            location_nearby_connections::v1_frame::FrameType::BandwidthUpgradeNegotiation => {
                // A BWU frame outside do_bwu: the phone finishing (or retrying)
                // the channel switch late. Answer LAST_WRITE so it can close
                // its prior channel instead of timing the session out.
                use location_nearby_connections::bandwidth_upgrade_negotiation_frame::EventType;
                let event = v1_frame
                    .bandwidth_upgrade_negotiation
                    .as_ref()
                    .map(|b| b.event_type());
                debug!("Late BWU frame: {event:?}");
                if event == Some(EventType::LastWriteToPriorChannel) {
                    let frame = Self::bwu_frame(EventType::SafeToClosePriorChannel, None, None);
                    let _ = self.encrypt_and_send(&frame).await;
                }
            }
            location_nearby_connections::v1_frame::FrameType::AutoResume => {
                // The sender resumes a payload after a mid-transfer channel
                // switch: acknowledge with how many chunks we already hold.
                use location_nearby_connections::auto_resume_frame::EventType as ResumeEvent;
                let Some(ar) = v1_frame.auto_resume.as_ref() else {
                    warn!("AUTO_RESUME frame without body");
                    return Ok(());
                };
                info!(
                    "AUTO_RESUME from sender: event={:?} payload_id={:?} next_chunk={:?} version={:?}",
                    ar.event_type(),
                    ar.pending_payload_id,
                    ar.next_payload_chunk_index,
                    ar.version
                );
                if ar.event_type() == ResumeEvent::PayloadResumeTransferStart {
                    let received = ar
                        .pending_payload_id
                        .and_then(|id| self.state.payload_chunk_counts.get(&id).copied())
                        .unwrap_or(0);
                    let ack = OfflineFrame {
                        version: Some(
                            location_nearby_connections::offline_frame::Version::V1.into(),
                        ),
                        v1: Some(location_nearby_connections::V1Frame {
                            r#type: Some(
                                location_nearby_connections::v1_frame::FrameType::AutoResume.into(),
                            ),
                            auto_resume: Some(location_nearby_connections::AutoResumeFrame {
                                event_type: Some(ResumeEvent::PayloadResumeTransferAck.into()),
                                pending_payload_id: ar.pending_payload_id,
                                next_payload_chunk_index: Some(received),
                                version: ar.version,
                            }),
                            ..Default::default()
                        }),
                    };
                    info!(
                        "AUTO_RESUME: acking payload {:?} at chunk {received}",
                        ar.pending_payload_id
                    );
                    self.encrypt_and_send(&ack).await?;
                }
            }
            _ => {
                error!("Unhandled offline frame encrypted: {:?}", offline);
            }
        }

        Ok(())
    }

    async fn process_transfer_setup(
        &mut self,
        frame: &sharing_nearby::Frame,
    ) -> Result<(), anyhow::Error> {
        let v1_frame = frame
            .v1
            .as_ref()
            .ok_or_else(|| anyhow!("Missing required fields"))?;

        debug!(
            "process_transfer_setup: state={:?} inner frame type={:?}",
            self.state.state,
            v1_frame.r#type()
        );

        if v1_frame.r#type() == sharing_nearby::v1_frame::FrameType::Cancel {
            info!("Transfer canceled");
            self.update_state(
                |e| {
                    e.state = TransferState::Cancelled;
                },
                true,
            )
            .await;
            self.disconnection().await?;
            return Err(anyhow!(crate::errors::AppError::NotAnError));
        }

        match self.state.state {
            TransferState::SentConnectionResponse => {
                debug!("Processing State::SentConnectionResponse");
                self.process_paired_key_encryption_frame(v1_frame).await?;
                self.update_state(
                    |e| {
                        e.state = TransferState::SentPairedKeyResult;
                    },
                    false,
                )
                .await;
            }
            TransferState::SentPairedKeyResult => {
                debug!("Processing State::SentPairedKeyResult");
                self.process_paired_key_result(v1_frame).await?;
                self.update_state(
                    |e| {
                        e.state = TransferState::ReceivedPairedKeyResult;
                    },
                    false,
                )
                .await;
            }
            TransferState::ReceivedPairedKeyResult => {
                debug!("Processing State::ReceivedPairedKeyResult");
                // Newer senders (Pixel) may interleave extra frames before the
                // introduction; wait for the actual introduction instead of erroring.
                if v1_frame.introduction.is_some() {
                    self.process_introduction(v1_frame).await?;
                } else {
                    debug!(
                        "Awaiting introduction; ignoring frame type={:?}",
                        v1_frame.r#type()
                    );
                }
            }
            _ => {
                info!(
                    "Unhandled connection state in process_transfer_setup: {:?}",
                    self.state.state
                );
            }
        }

        Ok(())
    }

    async fn process_paired_key_encryption_frame(
        &mut self,
        v1_frame: &sharing_nearby::V1Frame,
    ) -> Result<(), anyhow::Error> {
        if v1_frame.paired_key_encryption.is_none() {
            return Err(anyhow!("Missing required fields"));
        }

        let paired_result = sharing_nearby::Frame {
            version: Some(sharing_nearby::frame::Version::V1.into()),
            v1: Some(sharing_nearby::V1Frame {
                r#type: Some(sharing_nearby::v1_frame::FrameType::PairedKeyResult.into()),
                paired_key_result: Some(sharing_nearby::PairedKeyResultFrame {
                    status: Some(paired_key_result_frame::Status::Unable.into()),
                }),
                ..Default::default()
            }),
        };

        self.send_encrypted_frame(&paired_result).await?;

        Ok(())
    }

    async fn process_paired_key_result(
        &self,
        v1_frame: &sharing_nearby::V1Frame,
    ) -> Result<(), anyhow::Error> {
        if v1_frame.paired_key_result.is_none() {
            return Err(anyhow!("Missing required fields"));
        }

        Ok(())
    }

    async fn process_introduction(
        &mut self,
        v1_frame: &sharing_nearby::V1Frame,
    ) -> Result<(), anyhow::Error> {
        let introduction = v1_frame
            .introduction
            .as_ref()
            .ok_or_else(|| anyhow!("Missing required fields"))?;

        // No need to inform the channel here, we'll do it anyway with files info
        self.update_state(
            |e| {
                e.state = TransferState::WaitingForUserConsent;
            },
            false,
        )
        .await;

        if !introduction.file_metadata.is_empty() && introduction.text_metadata.is_empty() {
            trace!("process_introduction: handling file_metadata");
            let mut files_name = Vec::with_capacity(introduction.file_metadata.len());
            let mut saved_paths = Vec::with_capacity(introduction.file_metadata.len());
            let mut total_bytes: u64 = 0;

            for file in &introduction.file_metadata {
                let resolved_name = dest_file_name(file.name(), file.mime_type());
                info!("File name: {} (as {})", file.name(), resolved_name);

                let mut dest = get_download_dir();
                dest.push(&resolved_name);

                info!("Destination: {:?}", dest);
                if dest.exists() {
                    let mut counter = 1;
                    dest.pop();

                    loop {
                        // How name conflict resolution happens in most software,
                        // lorem.txt
                        // lorem (1).txt
                        // ...
                        let incremented_file_path = {
                            let file_path = PathBuf::from(&resolved_name);
                            let stem = file_path
                                .file_stem()
                                .and_then(|it| it.to_str())
                                .unwrap_or(&resolved_name);
                            let name = match file_path.extension().and_then(|it| it.to_str()) {
                                Some(ext) if !ext.is_empty() => {
                                    format!("{stem} ({counter}).{ext}")
                                }
                                _ => format!("{stem} ({counter})"),
                            };
                            PathBuf::from(name)
                        };

                        dest.push(incremented_file_path);
                        if !dest.exists() {
                            break;
                        }
                        dest.pop();
                        counter += 1;
                    }

                    info!("New destination: {:?}", dest);
                }

                saved_paths.push(dest.to_string_lossy().into_owned());
                let info = InternalFileInfo {
                    payload_id: file.payload_id(),
                    file_url: dest,
                    bytes_transferred: 0,
                    total_size: file.size(),
                    file: None,
                };
                total_bytes += info.total_size as u64;
                self.state.transferred_files.insert(file.payload_id(), info);
                files_name.push(resolved_name.clone());
            }

            let metadata = TransferMetadata {
                id: self.state.id.clone(),
                source: self.state.remote_device_info.clone(),
                payload_kind: TransferPayloadKind::Files,
                payload_preview: Default::default(),
                payload: Some(TransferPayload::Files(files_name)),
                destination: Some(get_download_dir().to_string_lossy().into_owned()),
                saved_paths: Some(saved_paths),
                pin_code: self.state.pin_code.clone(),
                total_bytes,
                ack_bytes: Default::default(),
            };

            info!("Asking for user consent: {:?}", metadata);
            self.update_state(
                |e| {
                    e.transfer_metadata = Some(metadata);
                },
                true,
            )
            .await;
        } else if introduction.text_metadata.len() == 1 {
            trace!("process_introduction: handling text_metadata");
            let meta = introduction.text_metadata.first().unwrap();

            match meta.r#type() {
                text_metadata::Type::Url => {
                    let metadata = TransferMetadata {
                        id: self.state.id.clone(),
                        source: self.state.remote_device_info.clone(),
                        destination: None,
                        saved_paths: None,
                        payload_kind: TransferPayloadKind::Url,
                        payload_preview: Some(meta.text_title.clone().unwrap_or_default()),
                        pin_code: self.state.pin_code.clone(),
                        payload: Default::default(),
                        total_bytes: Default::default(),
                        ack_bytes: Default::default(),
                    };

                    info!("Asking for user consent: {:?}", metadata);
                    self.update_state(
                        |e| {
                            e.text_payload = Some(TextPayloadInfo::Url(meta.payload_id()));
                            e.transfer_metadata = Some(metadata);
                        },
                        true,
                    )
                    .await;
                }
                text_metadata::Type::PhoneNumber
                | text_metadata::Type::Address
                | text_metadata::Type::Text => {
                    let metadata = TransferMetadata {
                        id: self.state.id.clone(),
                        source: self.state.remote_device_info.clone(),
                        destination: None,
                        saved_paths: None,
                        payload_kind: TransferPayloadKind::Text,
                        payload_preview: Some(meta.text_title.clone().unwrap_or_default()),
                        pin_code: self.state.pin_code.clone(),
                        payload: Default::default(),
                        total_bytes: Default::default(),
                        ack_bytes: Default::default(),
                    };

                    info!("Asking for user consent: {:?}", metadata);
                    self.update_state(
                        |e| {
                            e.text_payload = Some(TextPayloadInfo::Text(meta.payload_id()));
                            e.transfer_metadata = Some(metadata);
                        },
                        true,
                    )
                    .await;
                }
                text_metadata::Type::Unknown => {
                    // Reject transfer
                    self.reject_transfer(Some(
						sharing_nearby::connection_response_frame::Status::UnsupportedAttachmentType,
					))
					.await?;
                }
            }
        } else if introduction.wifi_credentials_metadata.len() == 1 {
            trace!("process_introduction: handling wifi_credentials_metadata");
            let meta = introduction.wifi_credentials_metadata.first().unwrap();

            let metadata = TransferMetadata {
                id: self.state.id.clone(),
                source: self.state.remote_device_info.clone(),
                destination: None,
                saved_paths: None,
                payload_kind: TransferPayloadKind::WiFi,
                payload_preview: Some(meta.ssid.clone().unwrap_or_default()),
                pin_code: self.state.pin_code.clone(),
                payload: Default::default(),
                total_bytes: Default::default(),
                ack_bytes: Default::default(),
            };

            self.update_state(
                |e| {
                    e.text_payload = Some(TextPayloadInfo::Wifi((
                        meta.payload_id(),
                        meta.ssid().to_owned(),
                        meta.security_type(),
                    )));
                    e.transfer_metadata = Some(metadata);
                },
                true,
            )
            .await;
        } else {
            // Reject transfer
            self.reject_transfer(Some(
                sharing_nearby::connection_response_frame::Status::UnsupportedAttachmentType,
            ))
            .await?;
        }

        Ok(())
    }

    async fn disconnection(&mut self) -> Result<(), anyhow::Error> {
        let frame = location_nearby_connections::OfflineFrame {
            version: Some(location_nearby_connections::offline_frame::Version::V1.into()),
            v1: Some(location_nearby_connections::V1Frame {
                r#type: Some(
                    location_nearby_connections::v1_frame::FrameType::Disconnection.into(),
                ),
                disconnection: Some(location_nearby_connections::DisconnectionFrame {
                    ..Default::default()
                }),
                ..Default::default()
            }),
        };

        if self.state.encryption_done {
            self.encrypt_and_send(&frame).await
        } else {
            self.send_frame(frame.encode_to_vec()).await
        }
    }

    async fn accept_transfer(&mut self) -> Result<(), anyhow::Error> {
        let ids: Vec<i64> = self.state.transferred_files.keys().cloned().collect();

        for id in ids {
            let mfi = self.state.transferred_files.get_mut(&id).unwrap();

            let file = File::create(&mfi.file_url)?;
            info!("Created file: {:?}", file);
            mfi.file = Some(file);
        }

        let frame = sharing_nearby::Frame {
            version: Some(sharing_nearby::frame::Version::V1.into()),
            v1: Some(sharing_nearby::V1Frame {
                r#type: Some(sharing_nearby::v1_frame::FrameType::Response.into()),
                connection_response: Some(sharing_nearby::ConnectionResponseFrame {
                    status: Some(sharing_nearby::connection_response_frame::Status::Accept.into()),
                }),
                ..Default::default()
            }),
        };

        self.send_encrypted_frame(&frame).await?;

        self.update_state(
            |e| {
                e.state = TransferState::ReceivingFiles;
            },
            true,
        )
        .await;

        // Upgrade to Wi-Fi after consent so PairedKey + Introduction stay intact
        // on BLE and only real file transfers above the small-file threshold
        // pay the TCP/Hotspot upgrade setup.
        let total_bytes: i64 = self
            .state
            .transferred_files
            .values()
            .map(|f| f.total_size)
            .sum();
        let force_bwu = std::env::var("PACKET_BWU_FORCE")
            .map(|v| v.eq_ignore_ascii_case("on") || v == "1")
            .unwrap_or(false);
        let ble_skip_limit = if self.state.id == "ble-l2cap" {
            256 * 1024
        } else {
            64 * 1024
        };
        if self.bwu_tcp_port.is_some()
            && !self.state.transferred_files.is_empty()
            && (force_bwu || total_bytes > ble_skip_limit)
        {
            self.bwu_pending = true;
        }

        Ok(())
    }

    async fn reject_transfer(
        &mut self,
        reason: Option<sharing_nearby::connection_response_frame::Status>,
    ) -> Result<(), anyhow::Error> {
        let sreason = if let Some(r) = reason {
            r
        } else {
            sharing_nearby::connection_response_frame::Status::Reject
        };

        let frame = sharing_nearby::Frame {
            version: Some(sharing_nearby::frame::Version::V1.into()),
            v1: Some(sharing_nearby::V1Frame {
                r#type: Some(sharing_nearby::v1_frame::FrameType::Response.into()),
                connection_response: Some(sharing_nearby::ConnectionResponseFrame {
                    status: Some(sreason.into()),
                }),
                ..Default::default()
            }),
        };

        self.send_encrypted_frame(&frame).await?;

        Ok(())
    }

    async fn finalize_key_exchange(
        &mut self,
        raw_peer_key: GenericPublicKey,
    ) -> Result<(), anyhow::Error> {
        let peer_p256_key = raw_peer_key
            .ec_p256_public_key
            .ok_or_else(|| anyhow!("Missing required fields"))?;

        let peer_key = p256_public_key(&peer_p256_key.x, &peer_p256_key.y)?;
        let priv_key = self
            .state
            .private_key
            .as_ref()
            .ok_or_else(|| anyhow!("missing UKEY2 private key"))?;

        let dhs = diffie_hellman(priv_key.to_nonzero_scalar(), peer_key.as_affine());
        let derived_secret = Sha256::digest(dhs.raw_secret_bytes());

        let mut ukey_info: Vec<u8> = vec![];
        ukey_info.extend_from_slice(
            self.state
                .client_init_msg_data
                .as_ref()
                .ok_or_else(|| anyhow!("missing UKEY2 client_init data"))?,
        );
        ukey_info.extend_from_slice(
            self.state
                .server_init_data
                .as_ref()
                .ok_or_else(|| anyhow!("missing UKEY2 server_init data"))?,
        );

        let auth_label = "UKEY2 v1 auth".as_bytes();
        let next_label = "UKEY2 v1 next".as_bytes();

        let auth_string = hkdf_extract_expand(auth_label, &derived_secret, &ukey_info, 32)?;
        let next_secret = hkdf_extract_expand(next_label, &derived_secret, &ukey_info, 32)?;

        let salt_hex = "82AA55A0D397F88346CA1CEE8D3909B95F13FA7DEB1D4AB38376B8256DA85510";
        let salt =
            hex::decode(salt_hex).map_err(|e| anyhow!("Failed to decode salt_hex: {}", e))?;

        let d2d_client = hkdf_extract_expand(&salt, &next_secret, "client".as_bytes(), 32)?;
        let d2d_server = hkdf_extract_expand(&salt, &next_secret, "server".as_bytes(), 32)?;

        let key_salt_hex = "BF9D2A53C63616D75DB0A7165B91C1EF73E537F2427405FA23610A4BE657642E";
        let key_salt = hex::decode(key_salt_hex)
            .map_err(|e| anyhow!("Failed to decode key_salt_hex: {}", e))?;

        let client_key = hkdf_extract_expand(&key_salt, &d2d_client, "ENC:2".as_bytes(), 32)?;
        let client_hmac_key = hkdf_extract_expand(&key_salt, &d2d_client, "SIG:1".as_bytes(), 32)?;
        let server_key = hkdf_extract_expand(&key_salt, &d2d_server, "ENC:2".as_bytes(), 32)?;
        let server_hmac_key = hkdf_extract_expand(&key_salt, &d2d_server, "SIG:1".as_bytes(), 32)?;

        self.update_state(
            |e| {
                e.decrypt_key = Some(client_key);
                e.recv_hmac_key = Some(client_hmac_key);
                e.encrypt_key = Some(server_key);
                e.send_hmac_key = Some(server_hmac_key);
                e.pin_code = Some(to_four_digit_string(&auth_string));
                e.encryption_done = true;
            },
            false,
        )
        .await;

        info!("Pin code: {:?}", self.state.pin_code);

        Ok(())
    }

    async fn send_ukey2_alert(&mut self, atype: AlertType) -> Result<(), anyhow::Error> {
        let alert = Ukey2Alert {
            r#type: Some(atype.into()),
            error_message: None,
        };

        let data = Ukey2Message {
            message_type: Some(atype.into()),
            message_data: Some(alert.encode_to_vec()),
        };

        self.send_frame(data.encode_to_vec()).await
    }

    async fn send_encrypted_frame(
        &mut self,
        frame: &sharing_nearby::Frame,
    ) -> Result<(), anyhow::Error> {
        let frame_data = frame.encode_to_vec();
        let body_size = frame_data.len();

        let payload_header = PayloadHeader {
            id: Some(rand::rng().random_range(1..=i64::MAX)),
            r#type: Some(payload_header::PayloadType::Bytes.into()),
            total_size: Some(body_size as i64),
            is_sensitive: Some(false),
            ..Default::default()
        };

        let transfer = PayloadTransferFrame {
            packet_type: Some(PacketType::Data.into()),
            payload_chunk: Some(PayloadChunk {
                offset: Some(0),
                flags: Some(0),
                body: Some(frame_data),
                ..Default::default()
            }),
            payload_header: Some(payload_header.clone()),
            ..Default::default()
        };

        let wrapper = location_nearby_connections::OfflineFrame {
            version: Some(location_nearby_connections::offline_frame::Version::V1.into()),
            v1: Some(location_nearby_connections::V1Frame {
                r#type: Some(
                    location_nearby_connections::v1_frame::FrameType::PayloadTransfer.into(),
                ),
                payload_transfer: Some(transfer),
                ..Default::default()
            }),
        };

        // Encrypt and send offline
        self.encrypt_and_send(&wrapper).await?;

        // Send lastChunk
        let transfer = PayloadTransferFrame {
            packet_type: Some(PacketType::Data.into()),
            payload_chunk: Some(PayloadChunk {
                offset: Some(body_size as i64),
                flags: Some(1), // lastChunk
                body: Some(vec![]),
                ..Default::default()
            }),
            payload_header: Some(payload_header),
            ..Default::default()
        };

        let wrapper = location_nearby_connections::OfflineFrame {
            version: Some(location_nearby_connections::offline_frame::Version::V1.into()),
            v1: Some(location_nearby_connections::V1Frame {
                r#type: Some(
                    location_nearby_connections::v1_frame::FrameType::PayloadTransfer.into(),
                ),
                payload_transfer: Some(transfer),
                ..Default::default()
            }),
        };

        // Encrypt and send offline
        self.encrypt_and_send(&wrapper).await?;

        Ok(())
    }

    async fn encrypt_and_send(&mut self, frame: &OfflineFrame) -> Result<(), anyhow::Error> {
        if self.plaintext_channel {
            return self.send_frame(frame.encode_to_vec()).await;
        }
        let d2d_msg = DeviceToDeviceMessage {
            sequence_number: Some(self.get_server_seq_inc().await),
            message: Some(frame.encode_to_vec()),
        };

        let key = self
            .state
            .encrypt_key
            .as_ref()
            .ok_or_else(|| anyhow!("missing encrypt key"))?;
        let msg_data = d2d_msg.encode_to_vec();
        let iv = gen_random(16);

        let mut cipher = Cipher::new_256(key[..AES_256_KEY_LEN].try_into()?);
        cipher.set_auto_padding(true);
        let encrypted = cipher.cbc_encrypt(&iv, &msg_data);

        let hb = HeaderAndBody {
            body: encrypted,
            header: Header {
                encryption_scheme: EncScheme::Aes256Cbc.into(),
                signature_scheme: SigScheme::HmacSha256.into(),
                iv: Some(iv),
                public_metadata: Some(
                    GcmMetadata {
                        r#type: Type::DeviceToDeviceMessage.into(),
                        version: Some(1),
                    }
                    .encode_to_vec(),
                ),
                ..Default::default()
            },
        };

        let send_hmac_key = self
            .state
            .send_hmac_key
            .as_ref()
            .ok_or_else(|| anyhow!("missing send hmac key"))?;
        let mut hmac = HmacSha256::new_from_slice(send_hmac_key)?;
        hmac.update(&hb.encode_to_vec());
        let result = hmac.finalize();

        let smsg = SecureMessage {
            header_and_body: hb.encode_to_vec(),
            signature: result.into_bytes().to_vec(),
        };

        self.send_frame(smsg.encode_to_vec()).await?;

        Ok(())
    }

    async fn send_keepalive(&mut self, ack: bool) -> Result<(), anyhow::Error> {
        let ack_frame = location_nearby_connections::OfflineFrame {
            version: Some(location_nearby_connections::offline_frame::Version::V1.into()),
            v1: Some(location_nearby_connections::V1Frame {
                r#type: Some(location_nearby_connections::v1_frame::FrameType::KeepAlive.into()),
                keep_alive: Some(KeepAliveFrame { ack: Some(ack) }),
                ..Default::default()
            }),
        };

        if self.state.encryption_done {
            self.encrypt_and_send(&ack_frame).await
        } else {
            self.send_frame(ack_frame.encode_to_vec()).await
        }
    }

    async fn send_frame(&mut self, data: Vec<u8>) -> Result<(), anyhow::Error> {
        let length = data.len();

        // Prepare length prefix in big-endian format
        let length_bytes = [
            (length >> 24) as u8,
            (length >> 16) as u8,
            (length >> 8) as u8,
            length as u8,
        ];

        let mut prefixed_length = Vec::with_capacity(length + 4);
        prefixed_length.extend_from_slice(&length_bytes);
        prefixed_length.extend_from_slice(&data);

        self.socket.write_all(&prefixed_length).await?;
        self.socket.flush().await?;

        Ok(())
    }

    async fn get_server_seq_inc(&mut self) -> i32 {
        self.update_state(
            |e| {
                e.server_seq += 1;
            },
            false,
        )
        .await;

        self.state.server_seq
    }

    async fn get_client_seq_inc(&mut self) -> i32 {
        self.update_state(
            |e| {
                e.client_seq += 1;
            },
            false,
        )
        .await;

        self.state.client_seq
    }

    async fn update_state<F>(&mut self, f: F, inform: bool)
    where
        F: FnOnce(&mut InnerState),
    {
        f(&mut self.state);

        if !inform {
            return;
        }

        trace!("Sending msg into the channel");
        let _ = self.sender.send(ChannelMessage {
            id: self.state.id.clone(),
            msg: channel::Message::Client(MessageClient {
                kind: TransferKind::Inbound,
                state: Some(self.state.state.clone()),
                metadata: self.state.transfer_metadata.clone(),
            }),
        });
        // Add a small sleep timer to allow the Tokio runtime to have
        // some spare time to process channel's message. Otherwise it
        // get spammed by new requests. Currently set to 10 micro secs.
        tokio::time::sleep(SANITY_DURATION).await;
    }
}

#[cfg(all(feature = "experimental", target_os = "linux"))]
impl InboundRequest<crate::hdl::MigratableStream> {
    /// Fully drain the prior (BLE) channel after the peer has connected on the
    /// new one. The peer keeps streaming payload over BLE until it sends
    /// LAST_WRITE_TO_PRIOR_CHANNEL, so the drain must be uncapped: process every
    /// in-flight frame, answer the peer's LAST_WRITE with SAFE_TO_CLOSE, and
    /// wait for its SAFE_TO_CLOSE to our own LAST_WRITE. Reading everything
    /// before the swap is what guarantees no payload bytes are lost — a
    /// fixed-count drain deadlocks a mid-payload switch (the count is consumed
    /// by chunks, the peer's LAST_WRITE is never read, and it waits forever).
    async fn drain_prior_channel(&mut self) -> Result<(), anyhow::Error> {
        use location_nearby_connections::bandwidth_upgrade_negotiation_frame::EventType;

        self.encrypt_and_send(&Self::bwu_frame(
            EventType::LastWriteToPriorChannel,
            None,
            None,
        ))
        .await?;
        let deadline = tokio::time::Instant::now() + Duration::from_secs(25);
        let mut peer_last_write = false;
        let mut peer_safe_to_close = false;
        while !(peer_last_write && peer_safe_to_close) {
            let offline = match tokio::time::timeout_at(
                deadline,
                self.read_encrypted_offline_frame(),
            )
            .await
            {
                Ok(Ok(f)) => f,
                Ok(Err(e)) => {
                    debug!("BWU drain: prior channel ended ({e})");
                    break;
                }
                Err(_) => {
                    warn!("BWU drain: deadline reached; proceeding with the swap");
                    break;
                }
            };
            match offline.v1.as_ref().map(|v| v.r#type()) {
                Some(
                    location_nearby_connections::v1_frame::FrameType::BandwidthUpgradeNegotiation,
                ) => {
                    let event = offline
                        .v1
                        .as_ref()
                        .and_then(|v| v.bandwidth_upgrade_negotiation.as_ref())
                        .map(|b| b.event_type());
                    match event {
                        Some(EventType::LastWriteToPriorChannel) => {
                            debug!("BWU drain: peer LAST_WRITE → sending SAFE_TO_CLOSE");
                            peer_last_write = true;
                            let _ = self
                                .encrypt_and_send(&Self::bwu_frame(
                                    EventType::SafeToClosePriorChannel,
                                    None,
                                    None,
                                ))
                                .await;
                        }
                        Some(EventType::SafeToClosePriorChannel) => {
                            debug!("BWU drain: peer SAFE_TO_CLOSE");
                            peer_safe_to_close = true;
                        }
                        other => debug!("BWU drain: event {other:?}"),
                    }
                }
                Some(location_nearby_connections::v1_frame::FrameType::KeepAlive) => {
                    // Never write to a channel we already LAST_WRITE'd.
                }
                _ => {
                    // In-flight payload (and any late handshake frames): process
                    // so nothing is lost across the switch.
                    if let Err(e) = self.process_offline_frame(offline).await {
                        debug!("BWU drain: error processing frame: {e}");
                    }
                }
            }
        }
        Ok(())
    }

    /// Prepare a TCP upgrade endpoint: if a `BwuRouter` is attached (sharing
    /// `TcpServer`'s port, e.g. 45333), register a waiter on it so incoming
    /// `CLIENT_INTRODUCTION` connections pass straight through `ufw`; otherwise
    /// fall back to binding a dedicated listener.
    fn open_bwu_endpoint(
        &self,
        bind_ip: Option<std::net::Ipv4Addr>,
    ) -> Result<(u16, Option<tokio::net::TcpListener>, Option<crate::hdl::BwuWaiter>), anyhow::Error>
    {
        if let Some(router) = &self.bwu_router {
            let port = router.tcp_port();
            if port != 0 && (bind_ip.is_none() || port == crate::hdl::HOTSPOT_TCP_PORT) {
                let waiter = router.register(self.remote_endpoint_id.as_deref());
                return Ok((port, None, Some(waiter)));
            }
        }
        let listener = if let Some(gw) = bind_ip {
            std::net::TcpListener::bind((gw, crate::hdl::HOTSPOT_TCP_PORT))
                .or_else(|_| std::net::TcpListener::bind((gw, 0)))?
        } else {
            std::net::TcpListener::bind("0.0.0.0:0")?
        };
        listener.set_nonblocking(true)?;
        let listener = tokio::net::TcpListener::from_std(listener)?;
        let port = listener.local_addr()?.port();
        Ok((port, Some(listener), None))
    }

    /// Waits for an incoming BWU TCP connection on either the shared
    /// `BwuWaiter` or a dedicated `TcpListener`, while keeping BLE frames and
    /// consent/cancel channel messages serviced. Returns `Ok(None)` on timeout
    /// or `UPGRADE_FAILURE`.
    async fn wait_for_bwu_tcp(
        &mut self,
        listener: Option<tokio::net::TcpListener>,
        mut waiter: Option<crate::hdl::BwuWaiter>,
        timeout: Duration,
        label: &str,
    ) -> Result<Option<TcpStream>, anyhow::Error> {
        use location_nearby_connections::bandwidth_upgrade_negotiation_frame::EventType;

        let deadline = tokio::time::Instant::now() + timeout;
        loop {
            tokio::select! {
                i = self.receiver.recv() => {
                    if let Ok(channel_msg) = i {
                        self.handle_channel_msg(channel_msg).await?;
                    }
                }
                accepted = async {
                    match &listener {
                        Some(l) => l.accept().await,
                        None => std::future::pending().await,
                    }
                } => match accepted {
                    Ok((s, peer)) => {
                        info!("BWU({label}): peer connected over TCP from {peer}");
                        return Ok(Some(s));
                    }
                    Err(e) => {
                        warn!("BWU({label}): TCP accept failed ({e}); staying on BLE");
                        return Ok(None);
                    }
                },
                routed = async {
                    match &mut waiter {
                        Some(w) => (&mut w.rx).await,
                        None => std::future::pending().await,
                    }
                } => match routed {
                    Ok(s) => {
                        info!("BWU({label}): peer connected via shared TCP port");
                        return Ok(Some(s));
                    }
                    Err(_) => {
                        warn!("BWU({label}): shared router waiter closed; staying on BLE");
                        return Ok(None);
                    }
                },
                frame = Self::read_raw_frame(&mut self.socket) => {
                    let offline = self.decrypt_offline_frame(&frame?).await?;
                    let is_upgrade_failure = offline
                        .v1
                        .as_ref()
                        .filter(|v| {
                            v.r#type()
                                == location_nearby_connections::v1_frame::FrameType::BandwidthUpgradeNegotiation
                        })
                        .and_then(|v| v.bandwidth_upgrade_negotiation.as_ref())
                        .map(|b| b.event_type() == EventType::UpgradeFailure)
                        .unwrap_or(false);
                    if is_upgrade_failure {
                        warn!("BWU({label}): peer reported UPGRADE_FAILURE; continuing over BLE");
                        return Ok(None);
                    }
                    if let Err(e) = self.process_offline_frame(offline).await {
                        debug!("BWU({label}) wait: error processing frame: {e}");
                    }
                }
                _ = tokio::time::sleep_until(deadline) => {
                    warn!("BWU({label}): no TCP upgrade within timeout; staying on BLE");
                    return Ok(None);
                }
            }
        }
    }

    /// Run the Wi-Fi bandwidth upgrade: offer a TCP path over the (encrypted) BLE
    /// channel, accept the phone, exchange the plaintext CLIENT_INTRODUCTION/ACK,
    /// drain the BLE channel, then swap the socket to TCP so the (large) payload
    /// streams over Wi-Fi with the same keys/sequence numbers. On failure the
    /// session stays on BLE — never worse than BLE-only.
    pub async fn do_bwu(&mut self) -> Result<(), anyhow::Error> {
        if matches!(self.socket, crate::hdl::MigratableStream::Tcp(_)) {
            return Ok(());
        }

        // Pick the upgrade path. Same LAN → offer our LAN ip:port (phone
        // connects to us over the network). Different or unknown network →
        // host a hotspot the phone joins. A failed attempt flips the choice
        // for the retry, so a wrong guess costs one round, never the transfer.
        if self.bwu_attempts == 0 {
            self.bwu_try_hotspot = match self.remote_ip {
                Some(ip) => !crate::utils::same_subnet(ip),
                None => crate::utils::local_ipv4().is_none(),
            };
        }
        if self.bwu_try_hotspot {
            // Hosting a hotspot tears this machine off its own Wi-Fi -- don't
            // do that before the user has even accepted the transfer.
            if self.state.state != TransferState::ReceivingFiles {
                debug!("BWU: hotspot path deferred until the transfer is accepted");
                self.bwu_retry_at = Some(tokio::time::Instant::now() + Duration::from_secs(2));
                return Ok(());
            }
            if !crate::hdl::has_dnsmasq() {
                if !self.warned_no_dnsmasq {
                    self.warned_no_dnsmasq = true;
                    warn!(
                        "BWU: local hotspot unavailable because 'dnsmasq' is not installed \
                         (install with: sudo pacman -S dnsmasq); trying peer-hosted upgrade or BLE"
                    );
                }
                if self.remote_can_host.0 {
                    return self.do_bwu_via_peer_host().await;
                }
                self.bwu_retry_at = None;
                return Ok(());
            }
            return self.do_bwu_hotspot().await;
        }

        let (port, listener, waiter) = self.open_bwu_endpoint(None)?;

        // Offer WIFI_LAN over the encrypted BLE channel.
        self.send_upgrade_path_available(port).await?;

        let lan_wait = if self.post_accept_lan_tries > 0 {
            Duration::from_secs(4)
        } else {
            Duration::from_secs(5)
        };
        let Some(mut tcp) = self
            .wait_for_bwu_tcp(listener, waiter, lan_wait, "lan")
            .await?
        else {
            if self.state.state == TransferState::ReceivingFiles {
                self.post_accept_lan_tries = self.post_accept_lan_tries.max(1);
            }
            self.bwu_failure_fallback();
            return Ok(());
        };

        // Plaintext CLIENT_INTRODUCTION → CLIENT_INTRODUCTION_ACK on the new socket.
        let intro = tokio::time::timeout(Duration::from_secs(5), read_frame_from(&mut tcp))
            .await
            .map_err(|_| anyhow!("BWU(lan): timed out waiting for CLIENT_INTRODUCTION"))??;
        if let Ok(f) = OfflineFrame::decode(&*intro) {
            debug!(
                "BWU: TCP intro frame type={:?}",
                f.v1.as_ref().map(|v| v.r#type())
            );
        }
        send_frame_on(&mut tcp, &Self::bwu_ack_frame().encode_to_vec()).await?;

        // Drain the BLE channel completely, then swap (see drain_prior_channel).
        self.drain_prior_channel().await?;

        // Swap to the TCP channel; dropping MigratableStream::Ble signals the
        // L2CAP weave bridge to send SOCKET_CTRL_DISCONNECTION and close cleanly.
        let _ = tcp.set_nodelay(true);
        self.socket = crate::hdl::MigratableStream::Tcp(tcp);
        info!("BWU: upgraded to Wi-Fi-LAN; payload continues over TCP");
        let _ = self.send_keepalive(false).await;
        Ok(())
    }

    /// Ask a host-capable sender to host a Wi-Fi Direct / Hotspot AP and join
    /// it as a client (used when this Linux host cannot run a local hotspot).
    async fn do_bwu_via_peer_host(&mut self) -> Result<(), anyhow::Error> {
        use location_nearby_connections::bandwidth_upgrade_negotiation_frame::upgrade_path_info::{
            Medium as UpMedium, UpgradePathRequest,
        };
        use location_nearby_connections::bandwidth_upgrade_negotiation_frame::{
            EventType, UpgradePathInfo,
        };

        let mediums = if self.remote_can_host.1 {
            vec![UpMedium::WifiDirect as i32, UpMedium::WifiHotspot as i32]
        } else {
            vec![UpMedium::WifiHotspot as i32]
        };
        let req = UpgradePathInfo {
            upgrade_path_request: Some(UpgradePathRequest {
                mediums,
                medium_meta_data: Some(location_nearby_connections::MediumMetadata {
                    supports_5_ghz: Some(true),
                    ap_frequency: Some(-1),
                    medium_role: Some(location_nearby_connections::MediumRole {
                        support_wifi_hotspot_client: Some(true),
                        support_wifi_direct_group_client: Some(true),
                        ..Default::default()
                    }),
                    ..Default::default()
                }),
            }),
            ..Default::default()
        };
        info!("BWU: requesting peer-hosted Wi-Fi upgrade via UPGRADE_PATH_REQUEST");
        self.encrypt_and_send(&Self::bwu_frame(
            EventType::UpgradePathRequest,
            Some(req),
            None,
        ))
        .await?;

        let deadline = tokio::time::Instant::now() + Duration::from_secs(20);
        let (ssid, password, gateway, port, disables_enc) = loop {
            tokio::select! {
                i = self.receiver.recv() => {
                    if let Ok(channel_msg) = i {
                        self.handle_channel_msg(channel_msg).await?;
                    }
                }
                frame = Self::read_raw_frame(&mut self.socket) => {
                    let offline = self.decrypt_offline_frame(&frame?).await?;
                    let bwu = offline.v1.as_ref()
                        .filter(|v| v.r#type() == location_nearby_connections::v1_frame::FrameType::BandwidthUpgradeNegotiation)
                        .and_then(|v| v.bandwidth_upgrade_negotiation.as_ref());
                    if let Some(bwu) = bwu {
                        match bwu.event_type() {
                            EventType::UpgradePathAvailable => {
                                let upi = bwu.upgrade_path_info.as_ref();
                                let disables = upi.and_then(|u| u.supports_disabling_encryption) == Some(true);
                                let creds = upi.and_then(|u| u.wifi_direct_credentials.as_ref()).map(|c| {
                                    (c.ssid().to_owned(), c.password().to_owned(), c.gateway().to_owned(), c.port())
                                }).or_else(|| {
                                    upi.and_then(|u| u.wifi_hotspot_credentials.as_ref()).map(|c| {
                                        (c.ssid().to_owned(), c.password().to_owned(), c.gateway().to_owned(), c.port())
                                    })
                                });
                                if let Some((s, p, g, pt)) = creds {
                                    break (s, p, g, pt as u16, disables);
                                }
                                warn!("BWU: peer UPGRADE_PATH_AVAILABLE had no hotspot/direct credentials");
                                return Ok(());
                            }
                            EventType::UpgradeFailure => {
                                warn!("BWU: peer declined UPGRADE_PATH_REQUEST; staying on BLE");
                                return Ok(());
                            }
                            _ => {}
                        }
                    } else if let Err(e) = self.process_offline_frame(offline).await {
                        debug!("BWU peer-host wait: error processing frame: {e}");
                    }
                }
                _ = tokio::time::sleep_until(deadline) => {
                    warn!("BWU: peer did not respond to UPGRADE_PATH_REQUEST; staying on BLE");
                    return Ok(());
                }
            }
        };

        let guard = match crate::hdl::join_wifi(&ssid, &password).await {
            Ok(g) => g,
            Err(e) => {
                warn!("BWU: couldn't join peer network '{ssid}' ({e}); staying on BLE");
                return Ok(());
            }
        };
        let gw: std::net::Ipv4Addr = match gateway.parse() {
            Ok(ip) => ip,
            Err(_) => {
                warn!("BWU: invalid peer gateway '{gateway}'; staying on BLE");
                return Ok(());
            }
        };
        let connect_deadline = tokio::time::Instant::now() + Duration::from_secs(15);
        let mut tcp = loop {
            match tokio::time::timeout(
                Duration::from_secs(5),
                tokio::net::TcpStream::connect((gw, port)),
            )
            .await
            {
                Ok(Ok(s)) => break s,
                _ if tokio::time::Instant::now() < connect_deadline => {
                    tokio::time::sleep(Duration::from_millis(700)).await;
                }
                _ => {
                    warn!("BWU: couldn't reach {gw}:{port} on '{ssid}'; staying on BLE");
                    return Ok(());
                }
            }
        };

        let intro = Self::bwu_frame(
            EventType::ClientIntroduction,
            None,
            Some(location_nearby_connections::bandwidth_upgrade_negotiation_frame::ClientIntroduction {
                endpoint_id: self.remote_endpoint_id.clone(),
                supports_disabling_encryption: Some(disables_enc),
            }),
        );
        send_frame_on(&mut tcp, &intro.encode_to_vec()).await?;
        let _ = tokio::time::timeout(Duration::from_secs(3), read_frame_from(&mut tcp)).await;

        self.drain_prior_channel().await?;
        self.join_guard = Some(guard);
        if disables_enc {
            self.plaintext_channel = true;
        }
        let _ = tcp.set_nodelay(true);
        self.socket = crate::hdl::MigratableStream::Tcp(tcp);
        info!("BWU: upgraded via peer-hosted Wi-Fi '{ssid}'; payload continues over TCP");
        let _ = self.send_keepalive(false).await;
        Ok(())
    }

    /// Host a hotspot and offer it to the sender (no shared LAN): the phone
    /// joins our network, connects to the gateway, and the payload continues
    /// over Wi-Fi. Mirror of the phone-hosted group we join when sending.
    async fn do_bwu_hotspot(&mut self) -> Result<(), anyhow::Error> {
        use location_nearby_connections::bandwidth_upgrade_negotiation_frame::EventType;
        use location_nearby_connections::bandwidth_upgrade_negotiation_frame::UpgradePathInfo;
        use location_nearby_connections::bandwidth_upgrade_negotiation_frame::upgrade_path_info::{
            Medium as UpMedium, WifiHotspotCredentials,
        };

        let guard = match crate::hdl::start_hotspot().await {
            Ok(g) => g,
            Err(e) => {
                warn!("BWU: couldn't host a hotspot ({e}); staying on BLE");
                if self.remote_can_host.0 {
                    return self.do_bwu_via_peer_host().await;
                }
                // Only fall back to the LAN offer if we actually have a LAN.
                self.bwu_try_hotspot = crate::utils::local_ipv4().is_none();
                if !self.bwu_try_hotspot {
                    self.schedule_bwu_retry();
                }
                return Ok(());
            }
        };
        let (port, listener, waiter) = self.open_bwu_endpoint(Some(guard.gateway))?;
        info!(
            "BWU: hosting hotspot '{}' (gateway {}:{port}) for the sender to join",
            guard.ssid, guard.gateway
        );

        let info = UpgradePathInfo {
            medium: Some(UpMedium::WifiHotspot.into()),
            wifi_hotspot_credentials: Some(WifiHotspotCredentials {
                ssid: Some(guard.ssid.clone()),
                password: Some(guard.password.clone()),
                port: Some(port as i32),
                gateway: Some(guard.gateway.to_string()),
                frequency: Some(guard.frequency),
            }),
            supports_client_introduction_ack: Some(true),
            ..Default::default()
        };
        self.encrypt_and_send(&Self::bwu_frame(
            EventType::UpgradePathAvailable,
            Some(info),
            None,
        ))
        .await?;

        // The phone must enable its radio, join our network and get DHCP —
        // allow generously, while keeping the BLE channel read.
        let Some(mut tcp) = self
            .wait_for_bwu_tcp(listener, waiter, Duration::from_secs(45), "hotspot")
            .await?
        else {
            warn!(
                "BWU: hotspot upgrade timed out/rejected (if using ufw, ensure DHCP 67/udp and TCP {port} are allowed)"
            );
            drop(guard);
            if self.remote_can_host.0 {
                return self.do_bwu_via_peer_host().await;
            }
            self.bwu_try_hotspot = crate::utils::local_ipv4().is_none();
            self.schedule_bwu_retry();
            return Ok(());
        };

        // Plaintext CLIENT_INTRODUCTION → CLIENT_INTRODUCTION_ACK on the new socket.
        let intro = tokio::time::timeout(Duration::from_secs(5), read_frame_from(&mut tcp))
            .await
            .map_err(|_| anyhow!("BWU(hotspot): timed out waiting for CLIENT_INTRODUCTION"))??;
        if let Ok(f) = OfflineFrame::decode(&*intro) {
            debug!(
                "BWU: hotspot intro frame type={:?}",
                f.v1.as_ref().map(|v| v.r#type())
            );
        }
        send_frame_on(&mut tcp, &Self::bwu_ack_frame().encode_to_vec()).await?;

        // Drain the BLE channel completely, then swap (see drain_prior_channel).
        self.drain_prior_channel().await?;

        self.hotspot_guard = Some(guard);
        let _ = tcp.set_nodelay(true);
        self.socket = crate::hdl::MigratableStream::Tcp(tcp);
        info!("BWU: upgraded to our hosted hotspot; payload continues over TCP");
        // Announce ourselves on the new channel (both sides restart keep-alives
        // after a channel switch); also un-sticks a sender waiting to see the
        // receiver's traffic before resuming the payload.
        let _ = self.send_keepalive(false).await;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use crate::channel::{Message, TransferAction, TransferKind};
    use crate::hdl::{InboundRequest, OutboundPayload, OutboundRequest, TransferState};
    use crate::utils::{DeviceType, RemoteDeviceInfo};
    use tokio::sync::broadcast;

    #[tokio::test]
    async fn inbound_receives_long_filename_and_completes() {
        let dir = std::env::temp_dir().join(format!(
            "qs_inbound_test_{}",
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        std::fs::create_dir_all(&dir).unwrap();
        let src_name = "The Odyssey (2026) (Hindi DD5.1-224Kbps _ English DD5.1-192Kbps) Dual Audio Hollywood Movie IMAX BluRay HD 1080p ESub.mkv";
        let src_path = dir.join(src_name);
        let dst_dir = dir.join("out");
        std::fs::create_dir_all(&dst_dir).unwrap();
        // Pre-create destination so the collision-renaming loop also runs.
        std::fs::write(dst_dir.join(src_name), b"existing").unwrap();
        let payload_data = vec![0x5au8; 256 * 1024];
        std::fs::write(&src_path, &payload_data).unwrap();
        crate::CUSTOM_DOWNLOAD.write().unwrap().replace(dst_dir.clone());

        let listener = tokio::net::TcpListener::bind("127.0.0.1:0").await.unwrap();
        let addr = listener.local_addr().unwrap();
        let (tx_stream, rx_res) =
            tokio::join!(tokio::net::TcpStream::connect(addr), listener.accept());
        let tx_stream = tx_stream.unwrap();
        let (rx_stream, _) = rx_res.unwrap();
        let (tx, mut rx_events) = broadcast::channel(512);

        let mut ir = InboundRequest::new(rx_stream, "test-in".to_string(), tx.clone());
        let rx_task = tokio::spawn(async move {
            loop {
                match ir.handle().await {
                    Ok(()) => {}
                    Err(e)
                        if matches!(
                            e.downcast_ref::<crate::errors::AppError>(),
                            Some(crate::errors::AppError::NotAnError)
                        ) =>
                    {
                        break Ok(());
                    }
                    Err(e) => break Err(e),
                }
            }
        });

        let mut or = OutboundRequest::new(
            *b"TEST",
            tx_stream,
            "test-out".to_string(),
            tx.clone(),
            OutboundPayload::Files(vec![src_path.to_string_lossy().into_owned()]),
            RemoteDeviceInfo {
                name: "Laptop".to_string(),
                device_type: DeviceType::Laptop,
            },
        );
        or.send_connection_request().await.unwrap();
        or.send_ukey2_client_init().await.unwrap();
        let tx_task = tokio::spawn(async move {
            loop {
                match or.handle().await {
                    Ok(()) => {}
                    Err(e)
                        if matches!(
                            e.downcast_ref::<crate::errors::AppError>(),
                            Some(crate::errors::AppError::NotAnError)
                        ) =>
                    {
                        break Ok(());
                    }
                    Err(e) => break Err(e),
                }
            }
        });

        let mut finished = false;
        let mut consent_sent = false;
        let deadline = tokio::time::Instant::now() + std::time::Duration::from_secs(10);
        while tokio::time::Instant::now() < deadline {
            if let Ok(Ok(msg)) =
                tokio::time::timeout(std::time::Duration::from_secs(5), rx_events.recv()).await
            {
                if let Some(client) = msg.msg.as_client() {
                    if client.kind == TransferKind::Inbound {
                        match client.state {
                            Some(TransferState::WaitingForUserConsent) if !consent_sent => {
                                consent_sent = true;
                                let _ = tx.send(crate::channel::ChannelMessage {
                                    id: msg.id.clone(),
                                    msg: Message::Lib {
                                        action: TransferAction::ConsentAccept,
                                    },
                                });
                            }
                            Some(TransferState::Finished) => {
                                finished = true;
                                break;
                            }
                            _ => {}
                        }
                    }
                }
            } else {
                break;
            }
        }

        assert!(consent_sent, "should reach WaitingForUserConsent");
        assert!(finished, "should reach TransferState::Finished");
        let _ = rx_task.await.unwrap();
        let _ = tx_task.await.unwrap();
        let entries: Vec<_> = std::fs::read_dir(&dst_dir)
            .unwrap()
            .filter_map(|e| e.ok().map(|e| e.file_name()))
            .collect();
        eprintln!("dst_dir entries: {:?}", entries);
        assert_eq!(
            std::fs::read(dst_dir.join(
                "The Odyssey (2026) (Hindi DD5.1-224Kbps _ English DD5.1-192Kbps) Dual Audio Hollywood Movie IMAX BluRay HD 1080p ESub (1).mkv"
            ))
            .unwrap(),
            payload_data
        );
        let _ = std::fs::remove_dir_all(&dir);
    }
}
