mod config;
mod tui;

use std::collections::BTreeMap;
use std::io::{self, Write};
use std::path::{Path, PathBuf};
use std::time::Duration;

use anyhow::{Context, Result, anyhow};
use clap::{Parser, Subcommand, ValueEnum};
use config::{AppConfig, expand_home};
use rqs_lib::channel::{ChannelMessage, Message, TransferAction, TransferKind};
use rqs_lib::hdl::info::{TransferMetadata, TransferPayload, TransferPayloadKind};
use rqs_lib::{EndpointInfo, OutboundPayload, RQS, SendInfo, TransferState, Visibility};
use tokio::sync::broadcast;
use tracing_subscriber::EnvFilter;
use tui::{DevicePickerAction, FileManagerAction, MenuOption, PromptAction, human_bytes};

const VERSION: &str = env!("CARGO_PKG_VERSION");

#[derive(Parser)]
#[command(
    name = "quickshare",
    version,
    about = "Cross-platform Quick Share CLI (Android, Windows 11, Linux) powered by open-quickshare"
)]
struct Cli {
    /// Path to configuration JSON file
    #[arg(long, global = true)]
    config: Option<String>,

    /// Enable verbose debug/trace logging (overridden by RUST_LOG)
    #[arg(short, long, global = true)]
    verbose: bool,

    #[command(subcommand)]
    command: Option<Command>,
}

#[derive(Clone, Copy, ValueEnum)]
enum VisibilityArg {
    Visible,
    Invisible,
    Temporarily,
}

impl From<VisibilityArg> for Visibility {
    fn from(v: VisibilityArg) -> Self {
        match v {
            VisibilityArg::Visible => Visibility::Visible,
            VisibilityArg::Invisible => Visibility::Invisible,
            VisibilityArg::Temporarily => Visibility::Temporarily,
        }
    }
}

#[derive(Subcommand)]
enum Command {
    /// Listen for incoming Quick Share transfers over Wi-Fi (mDNS) and BLE (L2CAP/GATT)
    #[command(visible_aliases = ["recv", "listen"])]
    Receive {
        /// Device name advertised to nearby senders
        #[arg(short, long)]
        name: Option<String>,

        /// Output directory for received files
        #[arg(short, long)]
        dir: Option<PathBuf>,

        /// TCP port to listen on (0 = automatic)
        #[arg(short, long)]
        port: Option<u32>,

        /// Automatically accept incoming transfers without prompting
        #[arg(short = 'y', long)]
        auto_accept: bool,

        /// Exit after completing one transfer
        #[arg(long)]
        once: bool,

        /// Initial visibility mode (hidden/invisible starts off-air)
        #[arg(long, value_enum, default_value_t = VisibilityArg::Visible)]
        visibility: VisibilityArg,

        /// Disable BLE L2CAP listener (force GATT Weave)
        #[arg(long)]
        no_l2cap: bool,

        /// Disable background BLE 0xFE2C wake-up scanning while advertising receiver
        #[arg(long)]
        no_ble_listener: bool,

        /// BLE receiver advertisement layout: dual (default), header (15/17B GATT/PSM), or full
        #[arg(long, default_value = "dual")]
        advert_mode: String,
    },

    /// Discover nearby Quick Share devices over Wi-Fi (mDNS) and BLE
    #[command(visible_aliases = ["scan", "ls"])]
    Discover {
        /// Discovery duration in seconds
        #[arg(short, long)]
        timeout: Option<u64>,

        /// Disable mDNS discovery (scan BLE 0xFEF3 receivers only)
        #[arg(long)]
        ble_only: bool,

        /// Disable BLE recipient scanning (mDNS only)
        #[arg(long)]
        no_ble: bool,
    },

    /// Send files, text, or a URL to a nearby Quick Share device
    Send {
        /// Files or folders to send
        files: Vec<PathBuf>,

        /// Send a text snippet instead of files
        #[arg(long)]
        text: Option<String>,

        /// Send a URL instead of files
        #[arg(long)]
        url: Option<String>,

        /// Target device name substring or endpoint ID (skips menu if unique match found)
        #[arg(long)]
        to: Option<String>,

        /// Discovery wait timeout in seconds
        #[arg(short, long)]
        timeout: Option<u64>,

        /// Local device name advertised during discovery
        #[arg(short, long)]
        name: Option<String>,

        /// Discover/connect over BLE only (exercises BLE L2CAP + Wi-Fi upgrade)
        #[arg(long)]
        ble: bool,

        /// Disable BLE recipient scanning (mDNS only)
        #[arg(long)]
        no_ble: bool,

        /// Metadata profile: auto (default), windows, linux, norole, or plain
        #[arg(long, default_value = "auto")]
        send_meta: String,

        /// Skip confirmation prompt and send immediately when a unique target is found
        #[arg(short = 'y', long)]
        yes: bool,
    },

    /// View or modify persistent configuration
    #[command(visible_aliases = ["cfg", "settings"])]
    Config {
        #[command(subcommand)]
        action: Option<ConfigAction>,
    },

    /// Show version information
    Version,
}

#[derive(Subcommand)]
enum ConfigAction {
    /// Print current configuration JSON
    Show,
    /// Print configuration file path
    Path,
    /// Reset configuration to defaults
    #[command(visible_alias = "reset")]
    Init,
    /// Set a configuration key to a new value
    Set {
        key: String,
        #[arg(required = true)]
        value: Vec<String>,
    },
}

fn init_logging(verbose: bool) {
    let filter = if std::env::var("RUST_LOG").is_ok() {
        EnvFilter::builder().from_env_lossy()
    } else if verbose {
        EnvFilter::builder().parse_lossy(
            "INFO,rqs_lib=TRACE,mdns_sd=ERROR,polling=ERROR,neli=ERROR,bluez_async=ERROR,bluer=INFO,btleplug=INFO",
        )
    } else {
        EnvFilter::builder()
            .parse_lossy("WARN,mdns_sd=OFF,rqs_lib::hdl::hotspot=INFO,rqs_lib::hdl::blea=INFO")
    };
    let _ = tracing_subscriber::fmt()
        .with_env_filter(filter)
        .with_target(verbose)
        .try_init();
}

fn transport_label(ei: &EndpointInfo) -> String {
    if ei.ble_addr.is_some() {
        "BLE/L2CAP".to_string()
    } else if ei.ip.is_some() {
        "Wi-Fi".to_string()
    } else {
        "Unknown".to_string()
    }
}

fn endpoint_target_summary(ei: &EndpointInfo) -> String {
    if let (Some(addr), Some(psm)) = (&ei.ble_addr, ei.ble_psm) {
        format!("{addr} PSM #{psm}")
    } else if let Some(addr) = &ei.ble_addr {
        addr.clone()
    } else if let (Some(ip), Some(port)) = (&ei.ip, &ei.port) {
        format!("{ip}:{port}")
    } else {
        ei.id.clone()
    }
}

async fn prompt_line(prompt: &str) -> Result<String> {
    let p = prompt.to_string();
    tokio::task::spawn_blocking(move || tui::prompt_line_sync(&p)).await?
}

fn print_progress(label: &str, ack: u64, total: u64) {
    let short_label = if label.chars().count() > 24 {
        let head: String = label.chars().take(21).collect();
        format!("{head}...")
    } else {
        label.to_string()
    };
    let line = if total == 0 {
        format!("  {short_label:<24} 100% ({})", human_bytes(ack))
    } else {
        let pct = ((ack as f64) * 100.0 / (total as f64)).min(100.0);
        const BAR_WIDTH: usize = 24;
        let filled = ((pct / 100.0) * (BAR_WIDTH as f64)).round() as usize;
        let filled = filled.min(BAR_WIDTH);
        let bar = format!("{}{}", "=".repeat(filled), " ".repeat(BAR_WIDTH - filled));
        format!(
            "  {short_label:<24} [{bar}] {pct:5.1}% ({} / {})",
            human_bytes(ack),
            human_bytes(total)
        )
    };
    print!("\r{line}");
    io::stdout().flush().ok();
}

fn format_offer_summary(md: &TransferMetadata) -> Vec<String> {
    let mut lines = Vec::new();
    match &md.payload {
        Some(TransferPayload::Files(files)) => {
            lines.push(format!(
                "Files ({}, {} total):",
                files.len(),
                human_bytes(md.total_bytes)
            ));
            for f in files {
                lines.push(format!("  - {f}"));
            }
        }
        Some(TransferPayload::Text(t)) => {
            lines.push(format!("Text ({} bytes): {t}", t.len()));
        }
        Some(TransferPayload::Url(u)) => {
            lines.push(format!("URL: {u}"));
        }
        Some(TransferPayload::Wifi {
            ssid,
            security_type,
            ..
        }) => {
            lines.push(format!(
                "Wi-Fi credentials: SSID={ssid:?} ({security_type:?})"
            ));
        }
        None => match md.payload_kind {
            TransferPayloadKind::Files => {
                lines.push(format!("Files ({} total)", human_bytes(md.total_bytes)));
            }
            TransferPayloadKind::Text => {
                if let Some(p) = &md.payload_preview {
                    lines.push(format!("Text preview: {p}"));
                } else {
                    lines.push("Text snippet".to_string());
                }
            }
            TransferPayloadKind::Url => {
                if let Some(p) = &md.payload_preview {
                    lines.push(format!("URL: {p}"));
                } else {
                    lines.push("URL".to_string());
                }
            }
            TransferPayloadKind::WiFi => {
                lines.push("Wi-Fi credentials".to_string());
            }
        },
    }
    lines
}

fn expand_input_files(inputs: &[PathBuf]) -> Result<(Vec<String>, u64)> {
    let mut resolved = Vec::new();
    let mut total_size = 0u64;
    for path in inputs {
        let meta = std::fs::metadata(path)
            .with_context(|| format!("cannot access {}", path.display()))?;
        if meta.is_file() {
            total_size += meta.len();
            let abs = std::fs::canonicalize(path).unwrap_or_else(|_| path.clone());
            resolved.push(abs.to_string_lossy().into_owned());
        } else if meta.is_dir() {
            collect_dir_files(path, &mut resolved, &mut total_size)?;
        } else {
            return Err(anyhow!("{} is not a regular file or directory", path.display()));
        }
    }
    if resolved.is_empty() {
        return Err(anyhow!("no regular files found in selection"));
    }
    Ok((resolved, total_size))
}

fn collect_dir_files(dir: &Path, out: &mut Vec<String>, total_size: &mut u64) -> Result<()> {
    for entry in std::fs::read_dir(dir)? {
        let entry = entry?;
        let p = entry.path();
        let meta = std::fs::metadata(&p)?;
        if meta.is_file() {
            *total_size += meta.len();
            let abs = std::fs::canonicalize(&p).unwrap_or(p);
            out.push(abs.to_string_lossy().into_owned());
        } else if meta.is_dir() {
            collect_dir_files(&p, out, total_size)?;
        }
    }
    Ok(())
}

fn split_input_paths(line: &str) -> Vec<PathBuf> {
    let mut args = Vec::new();
    let mut cur = String::new();
    let mut quote: Option<char> = None;
    let mut escaped = false;

    for ch in line.chars() {
        if escaped {
            cur.push(ch);
            escaped = false;
            continue;
        }
        if let Some(q) = quote {
            if ch == q {
                quote = None;
            } else if q == '"' && ch == '\\' {
                escaped = true;
            } else {
                cur.push(ch);
            }
            continue;
        }
        match ch {
            '\'' | '"' => quote = Some(ch),
            '\\' => escaped = true,
            c if c.is_whitespace() => {
                if !cur.is_empty() {
                    args.push(normalize_input_path(&cur));
                    cur.clear();
                }
            }
            c => cur.push(c),
        }
    }
    if !cur.is_empty() {
        args.push(normalize_input_path(&cur));
    }
    args
}

fn normalize_input_path(p: &str) -> PathBuf {
    let stripped = p.strip_prefix("file://").unwrap_or(p);
    PathBuf::from(expand_home(stripped))
}

async fn start_rqs_with_preferred_port(
    visibility: Visibility,
    preferred_port: Option<u32>,
    download_dir: Option<PathBuf>,
    name: Option<String>,
) -> Result<(RQS, tokio::sync::mpsc::Sender<SendInfo>)> {
    match preferred_port {
        Some(p) => {
            let mut r = RQS::new(visibility, Some(p), download_dir.clone(), name.clone());
            match r.run().await {
                Ok((tx, _)) => Ok((r, tx)),
                Err(e)
                    if e.downcast_ref::<std::io::Error>()
                        .is_some_and(|io| io.kind() == std::io::ErrorKind::AddrInUse) =>
                {
                    tracing::warn!(
                        "Port {p} already in use ({e}); falling back to ephemeral port"
                    );
                    let mut r = RQS::new(visibility, None, download_dir, name);
                    let (tx, _) = r.run().await?;
                    Ok((r, tx))
                }
                Err(e) => Err(e),
            }
        }
        None => {
            let mut r = RQS::new(visibility, None, download_dir, name);
            let (tx, _) = r.run().await?;
            Ok((r, tx))
        }
    }
}

#[allow(clippy::too_many_arguments)]
async fn run_receive(
    name: Option<String>,
    dir: Option<PathBuf>,
    port: Option<u32>,
    auto_accept: bool,
    once: bool,
    visibility: VisibilityArg,
    no_l2cap: bool,
    no_ble_listener: bool,
    advert_mode: String,
    save_received_text: bool,
) -> Result<()> {
    if no_l2cap {
        unsafe { std::env::set_var("PACKET_BLE_L2CAP", "off") };
    }
    if no_ble_listener {
        unsafe { std::env::set_var("PACKET_BLE_LISTENER", "off") };
    }
    if !advert_mode.eq_ignore_ascii_case("dual") {
        unsafe { std::env::set_var("PACKET_BLE_ADVERT", advert_mode) };
    }

    let out_dir = dir.unwrap_or_else(|| PathBuf::from(config::default_download_dir()));
    std::fs::create_dir_all(&out_dir)
        .with_context(|| format!("create output directory {}", out_dir.display()))?;

    let preferred_port = port.or(Some(rqs_lib::hdl::HOTSPOT_TCP_PORT as u32));
    let (mut rqs, _) = start_rqs_with_preferred_port(
        visibility.into(),
        preferred_port,
        Some(out_dir.clone()),
        name,
    )
    .await?;
    let mut msg_rx = rqs.message_sender.subscribe();
    let msg_tx = rqs.message_sender.clone();

    println!("Quick Share receiver active");
    println!("  Device Name : {}", rqs.get_device_name());
    if let Some(p) = rqs.port_number {
        println!("  TCP Port    : {p} (mDNS + BWU)");
    }
    println!("  Bluetooth   : BLE 0xFEF3 + L2CAP/GATT active");
    println!("  Output Dir  : {}", out_dir.display());
    println!("Waiting for incoming transfers (press Ctrl+C to stop)...");

    let ctrl_c = tokio::signal::ctrl_c();
    tokio::pin!(ctrl_c);

    let mut progress_active = false;
    loop {
        tokio::select! {
            _ = &mut ctrl_c => {
                if progress_active {
                    println!();
                }
                println!("\nShutting down receiver...");
                break;
            }
            ev = msg_rx.recv() => {
                let msg: ChannelMessage = match ev {
                    Ok(m) => m,
                    Err(broadcast::error::RecvError::Lagged(_)) => continue,
                    Err(broadcast::error::RecvError::Closed) => break,
                };
                let Some(client) = msg.msg.as_client() else { continue };
                if client.kind != TransferKind::Inbound {
                    continue;
                }
                let Some(state) = &client.state else { continue };

                match state {
                    TransferState::WaitingForUserConsent => {
                        if progress_active {
                            println!();
                            progress_active = false;
                        }
                        let md = client.metadata.as_ref();
                        let sender_name = md
                            .and_then(|m| m.source.as_ref().map(|s| s.name.as_str()))
                            .unwrap_or("Unknown device");
                        let dev_type = md
                            .and_then(|m| m.source.as_ref().map(|s| format!("{:?}", s.device_type)))
                            .unwrap_or_else(|| "Unknown".to_string());
                        let pin = md.and_then(|m| m.pin_code.as_deref()).unwrap_or("----");

                        let summary_lines = md.map(format_offer_summary).unwrap_or_default();
                        let subtitle = format!("From {sender_name:?} ({dev_type}) | PIN Code: {pin}");

                        println!("\nIncoming Quick Share from {sender_name:?} ({dev_type}, id={})", msg.id);
                        println!("  PIN Code: {pin}");
                        for line in &summary_lines {
                            println!("  {line}");
                        }

                        let accept = if auto_accept {
                            println!("  Auto-accepting transfer...");
                            true
                        } else {
                            let mut details = vec![format!("PIN Code: {pin}")];
                            details.extend(summary_lines);
                            let sub_clone = subtitle.clone();
                            tokio::task::spawn_blocking(move || {
                                tui::confirm_transfer(&sub_clone, &details)
                            })
                            .await?
                            .unwrap_or(false)
                        };

                        let action = if accept {
                            TransferAction::ConsentAccept
                        } else {
                            TransferAction::ConsentDecline
                        };
                        let _ = msg_tx.send(ChannelMessage {
                            id: msg.id.clone(),
                            msg: Message::Lib { action },
                        });
                    }
                    TransferState::ReceivingFiles => {
                        if let Some(md) = &client.metadata {
                            if md.total_bytes > 0 {
                                let label = match &md.payload {
                                    Some(TransferPayload::Files(fs)) if !fs.is_empty() => fs[0].as_str(),
                                    _ => "Receiving",
                                };
                                print_progress(label, md.ack_bytes, md.total_bytes);
                                progress_active = true;
                            }
                        }
                    }
                    TransferState::Finished => {
                        if progress_active {
                            println!();
                            progress_active = false;
                        }
                        if let Some(md) = &client.metadata {
                            if let Some(paths) = &md.saved_paths {
                                println!("Transfer complete ({}):", human_bytes(md.total_bytes));
                                for p in paths {
                                    println!("  Saved: {p}");
                                }
                            } else if let Some(TransferPayload::Text(t)) = &md.payload {
                                println!("Received text:\n{t}");
                                if save_received_text {
                                    save_text_to_dir(&out_dir, t);
                                }
                            } else if let Some(TransferPayload::Url(u)) = &md.payload {
                                println!("Received URL: {u}");
                                if save_received_text {
                                    save_text_to_dir(&out_dir, u);
                                }
                            } else if let Some(TransferPayload::Wifi { ssid, password, security_type }) = &md.payload {
                                println!("Received Wi-Fi credentials:");
                                println!("  SSID     : {ssid}");
                                println!("  Password : {password}");
                                println!("  Security : {security_type:?}");
                            } else {
                                println!("Transfer complete.");
                            }
                        } else {
                            println!("Transfer complete.");
                        }
                        if once {
                            break;
                        }
                    }
                    TransferState::Rejected => {
                        if progress_active {
                            println!();
                            progress_active = false;
                        }
                        println!("Transfer rejected.");
                        if once {
                            break;
                        }
                    }
                    TransferState::Cancelled | TransferState::Disconnected => {
                        if progress_active {
                            println!();
                            progress_active = false;
                        }
                        println!("Session ended ({state:?}).");
                        if once {
                            break;
                        }
                    }
                    _ => {}
                }
            }
        }
    }

    let _ = tokio::time::timeout(Duration::from_secs(6), rqs.stop()).await;
    Ok(())
}

fn save_text_to_dir(out_dir: &Path, content: &str) {
    let ts = std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .map(|d| d.as_millis())
        .unwrap_or(0);
    let path = out_dir.join(format!("received-text-{ts}.txt"));
    if std::fs::write(&path, content).is_ok() {
        println!("  Saved text: {}", path.display());
    }
}

async fn collect_endpoints(
    disc_rx: &mut broadcast::Receiver<EndpointInfo>,
    timeout: Duration,
    target_filter: Option<&str>,
    prefer_ble: bool,
    print_live: bool,
) -> BTreeMap<String, EndpointInfo> {
    let mut map: BTreeMap<String, EndpointInfo> = BTreeMap::new();
    let deadline = tokio::time::Instant::now() + timeout;

    loop {
        let now = tokio::time::Instant::now();
        if now >= deadline {
            break;
        }
        tokio::select! {
            _ = tokio::signal::ctrl_c() => break,
            _ = tokio::time::sleep_until(deadline) => break,
            ev = disc_rx.recv() => {
                let ei = match ev {
                    Ok(e) => e,
                    Err(broadcast::error::RecvError::Lagged(_)) => continue,
                    Err(broadcast::error::RecvError::Closed) => break,
                };
                if ei.present == Some(false) {
                    map.remove(&ei.id);
                    continue;
                }
                let is_new = !map.contains_key(&ei.id);
                map.insert(ei.id.clone(), ei.clone());
                if print_live && is_new {
                    let name = ei.name.as_deref().unwrap_or("<unnamed>");
                    let rtype = ei.rtype.as_ref().map(|d| format!("{d:?}")).unwrap_or_else(|| "Unknown".into());
                    println!(
                        "  {:<24} [{}] type={:<7} id={} target={}",
                        name,
                        transport_label(&ei),
                        rtype,
                        ei.id,
                        endpoint_target_summary(&ei)
                    );
                }
                if let Some(needle) = target_filter {
                    let needle_l = needle.to_ascii_lowercase();
                    let matches = ei.id.to_ascii_lowercase().contains(&needle_l)
                        || ei.name.as_deref().unwrap_or("").to_ascii_lowercase().contains(&needle_l);
                    let transport_ok = !prefer_ble || ei.ble_addr.is_some();
                    if matches && transport_ok {
                        break;
                    }
                }
            }
        }
    }
    map
}

async fn run_discover(timeout_secs: u64, ble_only: bool, no_ble: bool) -> Result<()> {
    unsafe {
        std::env::set_var("PACKET_RECEIVER", "off");
        std::env::set_var("PACKET_BLE_LISTENER", "off");
    }
    if ble_only {
        unsafe { std::env::set_var("PACKET_PREFER_BLE", "on") };
    }
    if no_ble {
        unsafe { std::env::set_var("PACKET_BLE_SEND", "off") };
    }

    let mut rqs = RQS::new(Visibility::Invisible, None, None, None);
    let _ = rqs.run().await?;
    let (disc_tx, mut disc_rx) = broadcast::channel(32);
    rqs.discovery(disc_tx)?;

    println!("Scanning for Quick Share devices ({timeout_secs}s)...");
    let found = collect_endpoints(
        &mut disc_rx,
        Duration::from_secs(timeout_secs),
        None,
        ble_only,
        true,
    )
    .await;

    if found.is_empty() {
        println!("No Quick Share devices found.");
        println!("Tips:");
        println!(
            "  - Ensure the target device's Quick Share receive screen is open or set to Everyone."
        );
    }

    let _ = tokio::time::timeout(Duration::from_secs(6), rqs.stop()).await;
    Ok(())
}

enum SendSpec {
    Files(Vec<PathBuf>),
    Text(String),
    Url(String),
}

#[allow(clippy::too_many_arguments)]
async fn run_send(
    spec: SendSpec,
    to: Option<String>,
    timeout_secs: u64,
    name: Option<String>,
    ble: bool,
    no_ble: bool,
    send_meta: String,
    yes: bool,
) -> Result<()> {
    unsafe {
        std::env::set_var("PACKET_RECEIVER", "off");
        std::env::set_var("PACKET_BLE_LISTENER", "off");
    }
    if ble {
        unsafe { std::env::set_var("PACKET_PREFER_BLE", "on") };
    }
    if no_ble {
        unsafe { std::env::set_var("PACKET_BLE_SEND", "off") };
    }
    if !send_meta.eq_ignore_ascii_case("auto") {
        unsafe { std::env::set_var("PACKET_SEND_META", send_meta) };
    }

    let (outbound_payload, summary_label, progress_label) = match spec {
        SendSpec::Files(files) => {
            let (resolved, total_size) = expand_input_files(&files)?;
            let first_name = Path::new(&resolved[0])
                .file_name()
                .map(|n| n.to_string_lossy().into_owned())
                .unwrap_or_else(|| "file".to_string());
            let label = format!("{} file(s) ({})", resolved.len(), human_bytes(total_size));
            (OutboundPayload::Files(resolved), label, first_name)
        }
        SendSpec::Text(t) => {
            let len = t.len() as u64;
            (
                OutboundPayload::Text(t),
                format!("text ({})", human_bytes(len)),
                "text".to_string(),
            )
        }
        SendSpec::Url(u) => {
            let len = u.len() as u64;
            (
                OutboundPayload::Url(u),
                format!("URL ({})", human_bytes(len)),
                "url".to_string(),
            )
        }
    };

    let preferred_port = Some(rqs_lib::hdl::HOTSPOT_TCP_PORT as u32);
    let (mut rqs, send_tx) =
        start_rqs_with_preferred_port(Visibility::Invisible, preferred_port, None, name).await?;
    let mut msg_rx = rqs.message_sender.subscribe();
    let (disc_tx, mut disc_rx) = broadcast::channel(32);
    rqs.discovery(disc_tx)?;

    println!("Scanning for target ({timeout_secs}s) to send {summary_label}...");

    let scan_window = if to.is_some() {
        Duration::from_secs(timeout_secs)
    } else {
        Duration::from_secs(timeout_secs.min(6))
    };
    let found = collect_endpoints(&mut disc_rx, scan_window, to.as_deref(), ble, false).await;

    rqs.stop_discovery();
    tokio::time::sleep(Duration::from_millis(350)).await;

    let candidates: Vec<EndpointInfo> = found.into_values().collect();
    if candidates.is_empty() {
        let _ = tokio::time::timeout(Duration::from_secs(6), rqs.stop()).await;
        return Err(anyhow!(
            "no Quick Share recipient found within {timeout_secs}s"
        ));
    }

    let target = if let Some(filter) = &to {
        let f_l = filter.to_ascii_lowercase();
        let matches: Vec<EndpointInfo> = candidates
            .into_iter()
            .filter(|ei| {
                ei.id.to_ascii_lowercase().contains(&f_l)
                    || ei
                        .name
                        .as_deref()
                        .unwrap_or("")
                        .to_ascii_lowercase()
                        .contains(&f_l)
            })
            .collect();
        match matches.len() {
            0 => {
                let _ = tokio::time::timeout(Duration::from_secs(6), rqs.stop()).await;
                return Err(anyhow!("no discovered device matching {filter:?}"));
            }
            1 => matches.into_iter().next().unwrap(),
            _ => pick_from_cli_list(matches).await?,
        }
    } else if candidates.len() == 1 {
        let ei = &candidates[0];
        if !yes {
            let ans = prompt_line(&format!(
                "Send to {:?} [{}] ({})? [y/N]: ",
                ei.name.as_deref().unwrap_or("<unnamed>"),
                transport_label(ei),
                endpoint_target_summary(ei)
            ))
            .await?;
            if !matches!(ans.to_ascii_lowercase().as_str(), "y" | "yes") {
                let _ = tokio::time::timeout(Duration::from_secs(6), rqs.stop()).await;
                return Err(anyhow!("canceled"));
            }
        }
        candidates.into_iter().next().unwrap()
    } else {
        pick_from_cli_list(candidates).await?
    };

    let result =
        execute_send_to_target(&rqs, &send_tx, &mut msg_rx, target, outbound_payload, &progress_label)
            .await;

    let _ = tokio::time::timeout(Duration::from_secs(6), rqs.stop()).await;
    result
}

async fn pick_from_cli_list(candidates: Vec<EndpointInfo>) -> Result<EndpointInfo> {
    println!("Found devices:");
    for (idx, ei) in candidates.iter().enumerate() {
        println!(
            "  [{}] {:<24} [{}] ({})",
            idx + 1,
            ei.name.as_deref().unwrap_or("<unnamed>"),
            transport_label(ei),
            endpoint_target_summary(ei)
        );
    }
    let ans = prompt_line(&format!("Select device [1-{}]: ", candidates.len())).await?;
    let choice: usize = ans.parse().context("invalid selection")?;
    candidates
        .into_iter()
        .nth(choice.saturating_sub(1))
        .ok_or_else(|| anyhow!("selection out of range"))
}

async fn execute_send_to_target(
    _rqs: &RQS,
    send_tx: &tokio::sync::mpsc::Sender<SendInfo>,
    msg_rx: &mut broadcast::Receiver<ChannelMessage>,
    target: EndpointInfo,
    payload: OutboundPayload,
    progress_label: &str,
) -> Result<()> {
    let target_name = target.name.clone().unwrap_or_else(|| target.id.clone());
    let via_ble = target.ble_addr.is_some();
    let si = SendInfo {
        id: target.id.clone(),
        name: target_name.clone(),
        addr: endpoint_target_summary(&target),
        ob: payload,
        ble: via_ble,
    };

    println!(
        "Connecting to {:?} via {} ({})...",
        target_name,
        if via_ble { "BLE L2CAP" } else { "Wi-Fi TCP" },
        endpoint_target_summary(&target)
    );
    send_tx
        .send(si)
        .await
        .map_err(|_| anyhow!("internal send channel closed"))?;

    let ctrl_c = tokio::signal::ctrl_c();
    tokio::pin!(ctrl_c);

    let mut shown_pin = false;
    let mut progress_active = false;
    loop {
        tokio::select! {
            _ = &mut ctrl_c => {
                if progress_active {
                    println!();
                }
                return Err(anyhow!("canceled by user"));
            }
            ev = msg_rx.recv() => {
                let msg: ChannelMessage = match ev {
                    Ok(m) => m,
                    Err(broadcast::error::RecvError::Lagged(_)) => continue,
                    Err(broadcast::error::RecvError::Closed) => {
                        return Err(anyhow!("session event channel closed"));
                    }
                };
                if msg.id != target.id {
                    continue;
                }
                let Some(client) = msg.msg.as_client() else { continue };
                if client.kind != TransferKind::Outbound {
                    continue;
                }
                let Some(state) = &client.state else { continue };

                match state {
                    TransferState::SentUkeyClientInit
                    | TransferState::SentUkeyClientFinish
                    | TransferState::SentIntroduction
                    | TransferState::WaitingForUserConsent => {
                        if !shown_pin {
                            if let Some(pin) = client.metadata.as_ref().and_then(|m| m.pin_code.as_deref()) {
                                println!("  PIN Code: {pin} (waiting for recipient consent...)");
                                shown_pin = true;
                            }
                        }
                    }
                    TransferState::SendingFiles => {
                        if let Some(md) = &client.metadata {
                            if md.total_bytes > 0 {
                                print_progress(progress_label, md.ack_bytes, md.total_bytes);
                                progress_active = true;
                            }
                        }
                    }
                    TransferState::Finished => {
                        if progress_active {
                            println!();
                        }
                        println!("Transfer complete!");
                        return Ok(());
                    }
                    TransferState::Rejected => {
                        if progress_active {
                            println!();
                        }
                        return Err(anyhow!("transfer rejected by recipient"));
                    }
                    TransferState::Cancelled => {
                        if progress_active {
                            println!();
                        }
                        return Err(anyhow!("transfer canceled"));
                    }
                    TransferState::Disconnected => {
                        if progress_active {
                            println!();
                        }
                        return Err(anyhow!("transfer failed or disconnected (re-run with -v for protocol trace)"));
                    }
                    _ => {}
                }
            }
        }
    }
}

async fn run_interactive(mut app_cfg: AppConfig, cfg_path: PathBuf) -> Result<()> {
    loop {
        let beta_tag = if app_cfg.beta_offline_transport {
            "ON"
        } else {
            "OFF"
        };
        let subtitle = format!(
            "Device: {} ({}) | Save: {} | Offline BT/BLE: {}",
            app_cfg.device_name, app_cfg.device_type, app_cfg.download_dir, beta_tag
        );
        let opts = vec![
            MenuOption::new(
                "1",
                "Send",
                "Pick files in terminal file manager, then select device",
                "send",
            ),
            MenuOption::new(
                "2",
                "Receive",
                &format!("Accept incoming files into {}", app_cfg.download_dir),
                "receive",
            ),
            MenuOption::new(
                "3",
                "Settings",
                "Change download folder, device name, port, auto-accept",
                "settings",
            ),
            MenuOption::new("0", "Exit", "", "exit"),
        ];
        let title = format!("Quick Share CLI ({VERSION})");
        let choice = tokio::task::spawn_blocking(move || {
            tui::select_menu(&title, &subtitle, &[], &opts)
        })
        .await??;

        match choice.as_deref() {
            Some("send") => {
                if interactive_send_flow(&app_cfg).await? {
                    return Ok(());
                }
            }
            Some("receive") => {
                if interactive_receive_flow(&app_cfg).await? {
                    return Ok(());
                }
            }
            Some("settings") => {
                if interactive_settings_flow(&mut app_cfg, &cfg_path).await? {
                    return Ok(());
                }
            }
            _ => return Ok(()),
        }
    }
}

async fn interactive_send_flow(app_cfg: &AppConfig) -> Result<bool> {
    loop {
        let Some((payload, progress_label)) = choose_send_payload(app_cfg).await? else {
            return Ok(false);
        };

        unsafe {
            std::env::set_var("PACKET_RECEIVER", "off");
            std::env::set_var("PACKET_BLE_LISTENER", "off");
            if app_cfg.beta_offline_transport {
                std::env::remove_var("PACKET_BLE_SEND");
            } else {
                std::env::set_var("PACKET_BLE_SEND", "off");
            }
        }

        let target = loop {
            let (mut rqs, send_tx) = start_rqs_with_preferred_port(
                Visibility::Invisible,
                Some(rqs_lib::hdl::HOTSPOT_TCP_PORT as u32),
                None,
                Some(app_cfg.device_name.clone()),
            )
            .await?;
            let (disc_tx, mut disc_rx) = broadcast::channel(32);
            rqs.discovery(disc_tx)?;

            let scan_dur = Duration::from_secs(app_cfg.scan_timeout_seconds);
            let action = if tui::is_tty() {
                tokio::task::spawn_blocking(move || tui::pick_device(&mut disc_rx, scan_dur))
                    .await??
            } else {
                let found = collect_endpoints(&mut disc_rx, scan_dur, None, false, false).await;
                let list: Vec<EndpointInfo> = found.into_values().collect();
                if list.is_empty() {
                    println!("No Quick Share devices found.");
                    DevicePickerAction::Back
                } else {
                    DevicePickerAction::Selected(pick_from_cli_list(list).await?)
                }
            };

            rqs.stop_discovery();
            tokio::time::sleep(Duration::from_millis(350)).await;

            match action {
                DevicePickerAction::Rescan => {
                    let _ = tokio::time::timeout(Duration::from_secs(4), rqs.stop()).await;
                    continue;
                }
                DevicePickerAction::Back => {
                    let _ = tokio::time::timeout(Duration::from_secs(4), rqs.stop()).await;
                    break None;
                }
                DevicePickerAction::Exit => {
                    let _ = tokio::time::timeout(Duration::from_secs(4), rqs.stop()).await;
                    return Ok(true);
                }
                DevicePickerAction::Selected(ei) => {
                    break Some((rqs, send_tx, ei));
                }
            }
        };

        let Some((mut rqs, send_tx, target_ei)) = target else {
            continue;
        };

        let target_name = target_ei.name.clone().unwrap_or_else(|| target_ei.id.clone());
        let mut msg_rx = rqs.message_sender.subscribe();
        let send_res = execute_send_to_target(
            &rqs,
            &send_tx,
            &mut msg_rx,
            target_ei,
            payload,
            &progress_label,
        )
        .await;
        let _ = tokio::time::timeout(Duration::from_secs(6), rqs.stop()).await;

        let (menu_title, menu_sub) = match &send_res {
            Ok(()) => (
                "Transfer Complete".to_string(),
                format!("Sent successfully to {target_name:?}"),
            ),
            Err(e) => {
                eprintln!("Transfer failed: {e}");
                ("Transfer Failed".to_string(), format!("Error: {e}"))
            }
        };
        let opts = vec![
            MenuOption::new("1", "Send another", "", "again"),
            MenuOption::new("2", "Main menu", "", "main"),
            MenuOption::new("0", "Exit", "", "exit"),
        ];
        let next = tokio::task::spawn_blocking(move || {
            tui::select_menu(&menu_title, &menu_sub, &[], &opts)
        })
        .await??;
        match next.as_deref() {
            Some("again") => continue,
            Some("main") => return Ok(false),
            _ => return Ok(true),
        }
    }
}

async fn choose_send_payload(app_cfg: &AppConfig) -> Result<Option<(OutboundPayload, String)>> {
    if !tui::is_tty() {
        loop {
            let raw = prompt_line(
                "Enter file/folder path(s) to send (or text:<msg> / url:<url>, b=back, 0=exit): ",
            )
            .await?;
            let raw = raw.trim();
            if raw == "0" || raw.eq_ignore_ascii_case("b") {
                return Ok(None);
            }
            if let Some(t) = raw.strip_prefix("text:") {
                let t = t.trim().to_string();
                if !t.is_empty() {
                    return Ok(Some((OutboundPayload::Text(t), "text".to_string())));
                }
            } else if let Some(u) = raw.strip_prefix("url:") {
                let u = u.trim().to_string();
                if !u.is_empty() {
                    return Ok(Some((OutboundPayload::Url(u), "url".to_string())));
                }
            } else if !raw.is_empty() {
                let inputs = split_input_paths(raw);
                if let Ok((resolved, _)) = expand_input_files(&inputs) {
                    let first = Path::new(&resolved[0])
                        .file_name()
                        .map(|n| n.to_string_lossy().into_owned())
                        .unwrap_or_else(|| "file".to_string());
                    return Ok(Some((OutboundPayload::Files(resolved), first)));
                }
            }
        }
    }

    let mut start_dir = std::env::current_dir()
        .unwrap_or_else(|_| PathBuf::from(&app_cfg.download_dir));

    loop {
        let dir_for_fm = start_dir.clone();
        let action = tokio::task::spawn_blocking(move || tui::pick_files(&dir_for_fm)).await??;
        match action {
            FileManagerAction::Back | FileManagerAction::Exit => return Ok(None),
            FileManagerAction::Files(paths) => {
                if let Some(parent) = Path::new(&paths[0]).parent() {
                    start_dir = parent.to_path_buf();
                }
                let inputs: Vec<PathBuf> = paths.into_iter().map(PathBuf::from).collect();
                match expand_input_files(&inputs) {
                    Ok((resolved, _)) => {
                        let first = Path::new(&resolved[0])
                            .file_name()
                            .map(|n| n.to_string_lossy().into_owned())
                            .unwrap_or_else(|| "file".to_string());
                        return Ok(Some((OutboundPayload::Files(resolved), first)));
                    }
                    Err(e) => {
                        eprintln!("Error collecting files: {e}");
                    }
                }
            }
            FileManagerAction::Text => {
                let res = tokio::task::spawn_blocking(|| {
                    tui::prompt_text(
                        "Send Text Snippet",
                        "Type text to share with the receiving device",
                        "Enter message...",
                    )
                })
                .await??;
                match res {
                    PromptAction::Submit(v) if !v.trim().is_empty() => {
                        return Ok(Some((
                            OutboundPayload::Text(v.trim().to_string()),
                            "text".to_string(),
                        )));
                    }
                    PromptAction::Exit => return Ok(None),
                    _ => continue,
                }
            }
            FileManagerAction::Url => {
                let res = tokio::task::spawn_blocking(|| {
                    tui::prompt_text("Send URL", "Type or paste a link (https://...)", "https://...")
                })
                .await??;
                match res {
                    PromptAction::Submit(v) if !v.trim().is_empty() => {
                        return Ok(Some((
                            OutboundPayload::Url(v.trim().to_string()),
                            "url".to_string(),
                        )));
                    }
                    PromptAction::Exit => return Ok(None),
                    _ => continue,
                }
            }
            FileManagerAction::Path => {
                let res = tokio::task::spawn_blocking(|| {
                    tui::prompt_text(
                        "Send File / Folder Path",
                        "Type or paste one or more file/folder paths",
                        "~/quickshare/photo.jpg",
                    )
                })
                .await??;
                match res {
                    PromptAction::Submit(v) if !v.trim().is_empty() => {
                        let inputs = split_input_paths(&v);
                        if let Ok((resolved, _)) = expand_input_files(&inputs) {
                            let first = Path::new(&resolved[0])
                                .file_name()
                                .map(|n| n.to_string_lossy().into_owned())
                                .unwrap_or_else(|| "file".to_string());
                            return Ok(Some((OutboundPayload::Files(resolved), first)));
                        }
                    }
                    PromptAction::Exit => return Ok(None),
                    _ => continue,
                }
            }
        }
    }
}

async fn interactive_receive_flow(app_cfg: &AppConfig) -> Result<bool> {
    loop {
        println!();
        let res = run_receive(
            Some(app_cfg.device_name.clone()),
            Some(PathBuf::from(&app_cfg.download_dir)),
            Some(app_cfg.port as u32),
            app_cfg.auto_accept,
            true,
            VisibilityArg::Visible,
            false,
            false,
            "dual".to_string(),
            app_cfg.save_received_text,
        )
        .await;
        if let Err(e) = res {
            eprintln!("Receive error: {e}");
        }
        let opts = vec![
            MenuOption::new("1", "Receive another", "", "again"),
            MenuOption::new("2", "Main menu", "", "main"),
            MenuOption::new("0", "Exit", "", "exit"),
        ];
        let next = tokio::task::spawn_blocking(move || {
            tui::select_menu("Receive Finished", "Choose what to do next", &[], &opts)
        })
        .await??;
        match next.as_deref() {
            Some("again") => continue,
            Some("main") => return Ok(false),
            _ => return Ok(true),
        }
    }
}

async fn interactive_settings_flow(app_cfg: &mut AppConfig, cfg_path: &Path) -> Result<bool> {
    loop {
        let subtitle = format!("Config file: {}", cfg_path.display());
        let opts = vec![
            MenuOption::new("1", &format!("download_dir           = {}", app_cfg.download_dir), "", "download_dir"),
            MenuOption::new("2", &format!("device_name            = {}", app_cfg.device_name), "", "device_name"),
            MenuOption::new("3", &format!("device_type            = {}", app_cfg.device_type), "", "device_type"),
            MenuOption::new("4", &format!("port                   = {}", app_cfg.port), "", "port"),
            MenuOption::new("5", &format!("auto_accept            = {}", app_cfg.auto_accept), "", "auto_accept"),
            MenuOption::new("6", &format!("scan_timeout_seconds   = {}", app_cfg.scan_timeout_seconds), "", "scan_timeout_seconds"),
            MenuOption::new("7", &format!("qr_timeout_seconds     = {}", app_cfg.qr_timeout_seconds), "", "qr_timeout_seconds"),
            MenuOption::new("8", &format!("save_received_text     = {}", app_cfg.save_received_text), "", "save_received_text"),
            MenuOption::new("9", &format!("beta_offline_transport = {}", app_cfg.beta_offline_transport), "", "beta_offline_transport"),
            MenuOption::new("v", &format!("verbose                = {}", app_cfg.verbose), "", "verbose"),
            MenuOption::new("0", "Back to main menu", "", "back"),
        ];
        let sub_clone = subtitle.clone();
        let sel = tokio::task::spawn_blocking(move || {
            tui::select_menu("Quick Share Settings", &sub_clone, &[], &opts)
        })
        .await??;
        let Some(key) = sel else { return Ok(false) };
        if key == "back" {
            return Ok(false);
        }

        let title = format!("Update Setting: {key}");
        let sub_clone = subtitle.clone();
        let prompt_res = tokio::task::spawn_blocking(move || {
            tui::prompt_text(&title, &sub_clone, "Enter new value...")
        })
        .await??;
        match prompt_res {
            PromptAction::Exit => return Ok(true),
            PromptAction::Back => continue,
            PromptAction::Submit(val) => {
                if let Err(e) = app_cfg.set(&key, &val) {
                    eprintln!("Invalid value: {e}");
                    continue;
                }
                if let Err(e) = app_cfg.save(cfg_path) {
                    eprintln!("Failed to save config: {e}");
                    continue;
                }
                println!("Saved {key}.");
            }
        }
    }
}

fn run_config_cmd(action: Option<ConfigAction>, cfg_override: Option<&str>) -> Result<()> {
    match action.unwrap_or(ConfigAction::Show) {
        ConfigAction::Path => {
            let (_, path) = AppConfig::load_or_create(cfg_override)?;
            println!("{}", path.display());
        }
        ConfigAction::Init => {
            let path = config::resolve_config_path(cfg_override)?;
            let def = AppConfig::default();
            def.save(&path)?;
            println!("Saved default configuration to {}", path.display());
            println!("{}", serde_json::to_string_pretty(&def)?);
        }
        ConfigAction::Show => {
            let (cfg, path) = AppConfig::load_or_create(cfg_override)?;
            println!("Config file: {}", path.display());
            println!("{}", serde_json::to_string_pretty(&cfg)?);
        }
        ConfigAction::Set { key, value } => {
            let (mut cfg, path) = AppConfig::load_or_create(cfg_override)?;
            let joined = value.join(" ");
            cfg.set(&key, &joined)?;
            cfg.save(&path)?;
            println!("Updated {key} in {}", path.display());
        }
    }
    Ok(())
}

#[tokio::main]
async fn main() -> Result<()> {
    let cli = Cli::parse();
    let (app_cfg, cfg_path) = match AppConfig::load_or_create(cli.config.as_deref()) {
        Ok(res) => res,
        Err(e) => {
            eprintln!("Config warning: {e} (using defaults)");
            (
                AppConfig::default(),
                config::resolve_config_path(cli.config.as_deref())?,
            )
        }
    };
    init_logging(cli.verbose || app_cfg.verbose);

    match cli.command {
        None => run_interactive(app_cfg, cfg_path).await,
        Some(Command::Version) => {
            println!(
                "quickshare {VERSION} ({}/{})",
                std::env::consts::OS,
                std::env::consts::ARCH
            );
            Ok(())
        }
        Some(Command::Config { action }) => run_config_cmd(action, cli.config.as_deref()),
        Some(Command::Receive {
            name,
            dir,
            port,
            auto_accept,
            once,
            visibility,
            no_l2cap,
            no_ble_listener,
            advert_mode,
        }) => {
            run_receive(
                Some(name.unwrap_or_else(|| app_cfg.device_name.clone())),
                Some(dir.unwrap_or_else(|| PathBuf::from(&app_cfg.download_dir))),
                port.or(Some(app_cfg.port as u32)),
                auto_accept || app_cfg.auto_accept,
                once,
                visibility,
                no_l2cap,
                no_ble_listener,
                advert_mode,
                app_cfg.save_received_text,
            )
            .await
        }
        Some(Command::Discover {
            timeout,
            ble_only,
            no_ble,
        }) => {
            let no_ble = no_ble || !app_cfg.beta_offline_transport;
            run_discover(
                timeout.unwrap_or(app_cfg.scan_timeout_seconds),
                ble_only,
                no_ble,
            )
            .await
        }
        Some(Command::Send {
            files,
            text,
            url,
            to,
            timeout,
            name,
            ble,
            no_ble,
            send_meta,
            yes,
        }) => {
            if text.is_some() && url.is_some() {
                return Err(anyhow!("specify only one of --text or --url"));
            }
            let spec = if let Some(t) = text {
                if !files.is_empty() {
                    return Err(anyhow!("cannot pass file arguments together with --text"));
                }
                SendSpec::Text(t)
            } else if let Some(u) = url {
                if !files.is_empty() {
                    return Err(anyhow!("cannot pass file arguments together with --url"));
                }
                SendSpec::Url(u)
            } else {
                if files.is_empty() {
                    return Err(anyhow!("usage: quickshare send [flags] <file1> [file2 ...]"));
                }
                SendSpec::Files(files)
            };

            let no_ble = no_ble || !app_cfg.beta_offline_transport;
            run_send(
                spec,
                to,
                timeout.unwrap_or(12),
                Some(name.unwrap_or_else(|| app_cfg.device_name.clone())),
                ble,
                no_ble,
                send_meta,
                yes,
            )
            .await
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn cli_parses_subcommands_and_no_args() {
        assert!(Cli::try_parse_from(["quickshare"]).is_ok());
        assert!(
            Cli::try_parse_from([
                "quickshare",
                "receive",
                "--auto-accept",
                "--once",
                "--advert-mode",
                "header",
                "--no-ble-listener"
            ])
            .is_ok()
        );
        assert!(
            Cli::try_parse_from(["quickshare", "discover", "--timeout", "5", "--ble-only"]).is_ok()
        );
        assert!(
            Cli::try_parse_from([
                "quickshare",
                "send",
                "--ble",
                "--send-meta",
                "linux",
                "--to",
                "Phone",
                "a.txt"
            ])
            .is_ok()
        );
        assert!(
            Cli::try_parse_from(["quickshare", "send", "--text", "hello", "--to", "Phone"]).is_ok()
        );
        assert!(Cli::try_parse_from(["quickshare", "config", "show"]).is_ok());
    }

    #[test]
    fn human_bytes_formats_cleanly() {
        assert_eq!(human_bytes(512), "512 B");
        assert_eq!(human_bytes(1536), "1.5 KiB");
        assert_eq!(human_bytes(2 * 1024 * 1024), "2.0 MiB");
    }

    #[test]
    fn endpoint_summary_prefers_ble_when_present() {
        let mut ei = EndpointInfo::default();
        ei.id = "ble://Phone".into();
        ei.ble_addr = Some("25:31:E9:07:BA:98".into());
        ei.ble_psm = Some(130);
        assert_eq!(transport_label(&ei), "BLE/L2CAP");
        assert_eq!(endpoint_target_summary(&ei), "25:31:E9:07:BA:98 PSM #130");
    }
}
