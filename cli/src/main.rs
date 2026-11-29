use std::collections::BTreeMap;
use std::io::{self, Write};
use std::path::PathBuf;
use std::time::Duration;

use anyhow::{Context, Result, anyhow};
use clap::{Parser, Subcommand, ValueEnum};
use rqs_lib::channel::{ChannelMessage, Message, TransferAction, TransferKind};
use rqs_lib::hdl::info::{TransferMetadata, TransferPayload, TransferPayloadKind};
use rqs_lib::{EndpointInfo, OutboundPayload, RQS, SendInfo, TransferState, Visibility};
use tokio::io::{AsyncBufReadExt, BufReader};
use tokio::sync::broadcast;
use tracing_subscriber::EnvFilter;

#[derive(Parser)]
#[command(
    name = "quickshare",
    version,
    about = "Linux Quick Share (Nearby Share) CLI powered by open-quickshare"
)]
struct Cli {
    /// Enable verbose debug/trace logging (overridden by RUST_LOG)
    #[arg(short, long, global = true)]
    verbose: bool,

    #[command(subcommand)]
    command: Command,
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
    Discover {
        /// Discovery duration in seconds
        #[arg(short, long, default_value_t = 8)]
        timeout: u64,

        /// Disable mDNS discovery (scan BLE 0xFEF3 receivers only)
        #[arg(long)]
        ble_only: bool,

        /// Disable BLE recipient scanning (mDNS only)
        #[arg(long)]
        no_ble: bool,
    },

    /// Send one or more files to a nearby Quick Share device
    Send {
        /// Files to send
        #[arg(required = true)]
        files: Vec<PathBuf>,

        /// Target device name substring or endpoint ID (skips menu if unique match found)
        #[arg(long)]
        to: Option<String>,

        /// Discovery wait timeout in seconds
        #[arg(short, long, default_value_t = 12)]
        timeout: u64,

        /// Local device name advertised during discovery
        #[arg(short, long)]
        name: Option<String>,

        /// Discover/connect over BLE only (exercises BLE L2CAP + Wi-Fi upgrade)
        #[arg(long)]
        ble: bool,

        /// Disable BLE recipient scanning (mDNS only)
        #[arg(long)]
        no_ble: bool,

        /// Metadata profile: windows (default), linux, norole, or plain
        #[arg(long, default_value = "windows")]
        send_meta: String,

        /// Skip confirmation prompt and send immediately when a unique target is found
        #[arg(short = 'y', long)]
        yes: bool,
    },
}

fn init_logging(verbose: bool) {
    let filter = if std::env::var("RUST_LOG").is_ok() {
        EnvFilter::builder().from_env_lossy()
    } else if verbose {
        EnvFilter::builder()
            .parse_lossy("INFO,rqs_lib=TRACE,mdns_sd=ERROR,polling=ERROR,neli=ERROR,bluez_async=ERROR,bluer=INFO,btleplug=INFO")
    } else {
        EnvFilter::builder()
            .parse_lossy("WARN,mdns_sd=OFF,rqs_lib::hdl::hotspot=INFO,rqs_lib::hdl::blea=INFO")
    };
    let _ = tracing_subscriber::fmt()
        .with_env_filter(filter)
        .with_target(verbose)
        .try_init();
}

fn human_bytes(n: u64) -> String {
    const UNITS: [&str; 5] = ["B", "KB", "MB", "GB", "TB"];
    let mut val = n as f64;
    let mut idx = 0usize;
    while val >= 1024.0 && idx + 1 < UNITS.len() {
        val /= 1024.0;
        idx += 1;
    }
    if idx == 0 {
        format!("{} B", n)
    } else {
        format!("{:.1} {}", val, UNITS[idx])
    }
}

fn default_download_dir() -> PathBuf {
    dirs_next::UserDirs::new()
        .and_then(|u| u.download_dir().map(|p| p.to_path_buf()))
        .or_else(|| dirs_next::UserDirs::new().map(|u| u.home_dir().join("Downloads")))
        .unwrap_or_else(|| PathBuf::from("."))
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
    print!("{prompt}");
    io::stdout().flush().ok();
    let mut line = String::new();
    let mut reader = BufReader::new(tokio::io::stdin());
    let n = reader.read_line(&mut line).await?;
    if n == 0 {
        return Err(anyhow!("EOF on stdin"));
    }
    Ok(line.trim().to_string())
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
            lines.push(format!("Wi-Fi credentials: SSID={ssid:?} ({security_type:?})"));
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

    let out_dir = dir.unwrap_or_else(default_download_dir);
    std::fs::create_dir_all(&out_dir)
        .with_context(|| format!("create output directory {}", out_dir.display()))?;

    let mut rqs = RQS::new(visibility.into(), port, Some(out_dir.clone()), name);
    let _ = rqs.run().await?;
    let mut msg_rx = rqs.message_sender.subscribe();
    let msg_tx = rqs.message_sender.clone();

    println!("Quick Share receiver active");
    println!("  Device Name : {}", rqs.get_device_name());
    if let Some(p) = rqs.port_number {
        println!("  TCP Port    : {p}");
    }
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

                        println!("\nIncoming Quick Share from {sender_name:?} ({dev_type}, id={})", msg.id);
                        println!("  PIN Code: {pin}");
                        if let Some(m) = md {
                            for line in format_offer_summary(m) {
                                println!("  {line}");
                            }
                        }

                        let accept = if auto_accept {
                            println!("  Auto-accepting transfer...");
                            true
                        } else {
                            let ans = prompt_line("Accept transfer? [y/N]: ").await.unwrap_or_default();
                            matches!(ans.to_ascii_lowercase().as_str(), "y" | "yes")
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
                                let pct = (md.ack_bytes.saturating_mul(100) / md.total_bytes).min(100);
                                print!(
                                    "\r  Receiving: {:3}% ({} / {})   ",
                                    pct,
                                    human_bytes(md.ack_bytes),
                                    human_bytes(md.total_bytes)
                                );
                                io::stdout().flush().ok();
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
                            } else if let Some(TransferPayload::Url(u)) = &md.payload {
                                println!("Received URL: {u}");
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

    rqs.stop().await;
    Ok(())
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
        println!("  - Ensure the target device's Quick Share receive screen is open or set to Everyone.");
    }

    rqs.stop().await;
    Ok(())
}

async fn run_send(
    files: Vec<PathBuf>,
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
    if !send_meta.eq_ignore_ascii_case("windows") {
        unsafe { std::env::set_var("PACKET_SEND_META", send_meta) };
    }

    let mut resolved_files = Vec::with_capacity(files.len());
    let mut total_size = 0u64;
    for f in files {
        let meta = std::fs::metadata(&f)
            .with_context(|| format!("cannot access file {}", f.display()))?;
        if !meta.is_file() {
            return Err(anyhow!("{} is not a regular file", f.display()));
        }
        total_size += meta.len();
        let abs = std::fs::canonicalize(&f).unwrap_or(f);
        resolved_files.push(abs.to_string_lossy().into_owned());
    }

    let mut rqs = RQS::new(Visibility::Invisible, None, None, name);
    let (send_tx, _) = rqs.run().await?;
    let mut msg_rx = rqs.message_sender.subscribe();
    let (disc_tx, mut disc_rx) = broadcast::channel(32);
    rqs.discovery(disc_tx)?;

    println!(
        "Scanning for target ({}s) to send {} file(s) ({})...",
        timeout_secs,
        resolved_files.len(),
        human_bytes(total_size)
    );

    let scan_window = if to.is_some() {
        Duration::from_secs(timeout_secs)
    } else {
        Duration::from_secs(timeout_secs.min(6))
    };
    let found = collect_endpoints(&mut disc_rx, scan_window, to.as_deref(), ble, false).await;

    // Stop discovery/0xFE2C advertising before dialing over BLE L2CAP or TCP.
    rqs.stop_discovery();
    tokio::time::sleep(Duration::from_millis(350)).await;

    let candidates: Vec<EndpointInfo> = found.into_values().collect();
    if candidates.is_empty() {
        rqs.stop().await;
        return Err(anyhow!("no Quick Share recipient found within {}s", timeout_secs));
    }

    let target = if let Some(filter) = &to {
        let f_l = filter.to_ascii_lowercase();
        let matches: Vec<EndpointInfo> = candidates
            .into_iter()
            .filter(|ei| {
                ei.id.to_ascii_lowercase().contains(&f_l)
                    || ei.name.as_deref().unwrap_or("").to_ascii_lowercase().contains(&f_l)
            })
            .collect();
        match matches.len() {
            0 => {
                rqs.stop().await;
                return Err(anyhow!("no discovered device matching {filter:?}"));
            }
            1 => matches.into_iter().next().unwrap(),
            _ => {
                println!("Matching devices:");
                for (idx, ei) in matches.iter().enumerate() {
                    println!(
                        "  [{}] {:<24} [{}] ({})",
                        idx + 1,
                        ei.name.as_deref().unwrap_or("<unnamed>"),
                        transport_label(ei),
                        endpoint_target_summary(ei)
                    );
                }
                let ans = prompt_line(&format!("Select device [1-{}]: ", matches.len())).await?;
                let choice: usize = ans.parse().context("invalid selection")?;
                matches
                    .into_iter()
                    .nth(choice.saturating_sub(1))
                    .ok_or_else(|| anyhow!("selection out of range"))?
            }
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
                rqs.stop().await;
                return Err(anyhow!("canceled"));
            }
        }
        candidates.into_iter().next().unwrap()
    } else {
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
            .ok_or_else(|| anyhow!("selection out of range"))?
    };

    let target_name = target.name.clone().unwrap_or_else(|| target.id.clone());
    let via_ble = target.ble_addr.is_some();
    let si = SendInfo {
        id: target.id.clone(),
        name: target_name.clone(),
        addr: endpoint_target_summary(&target),
        ob: OutboundPayload::Files(resolved_files),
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
    let result = loop {
        tokio::select! {
            _ = &mut ctrl_c => {
                if progress_active {
                    println!();
                }
                break Err(anyhow!("canceled by user"));
            }
            ev = msg_rx.recv() => {
                let msg: ChannelMessage = match ev {
                    Ok(m) => m,
                    Err(broadcast::error::RecvError::Lagged(_)) => continue,
                    Err(broadcast::error::RecvError::Closed) => {
                        break Err(anyhow!("session event channel closed"));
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
                                let pct = (md.ack_bytes.saturating_mul(100) / md.total_bytes).min(100);
                                print!(
                                    "\r  Sending: {:3}% ({} / {})   ",
                                    pct,
                                    human_bytes(md.ack_bytes),
                                    human_bytes(md.total_bytes)
                                );
                                io::stdout().flush().ok();
                                progress_active = true;
                            }
                        }
                    }
                    TransferState::Finished => {
                        if progress_active {
                            println!();
                        }
                        println!("Transfer complete!");
                        break Ok(());
                    }
                    TransferState::Rejected => {
                        if progress_active {
                            println!();
                        }
                        break Err(anyhow!("transfer rejected by recipient"));
                    }
                    TransferState::Cancelled => {
                        if progress_active {
                            println!();
                        }
                        break Err(anyhow!("transfer canceled"));
                    }
                    TransferState::Disconnected => {
                        if progress_active {
                            println!();
                        }
                        break Err(anyhow!("transfer failed or disconnected (re-run with -v for protocol trace)"));
                    }
                    _ => {}
                }
            }
        }
    };

    rqs.stop().await;
    result
}

#[tokio::main]
async fn main() -> Result<()> {
    let cli = Cli::parse();
    init_logging(cli.verbose);

    match cli.command {
        Command::Receive {
            name,
            dir,
            port,
            auto_accept,
            once,
            visibility,
            no_l2cap,
            no_ble_listener,
            advert_mode,
        } => {
            run_receive(
                name,
                dir,
                port,
                auto_accept,
                once,
                visibility,
                no_l2cap,
                no_ble_listener,
                advert_mode,
            )
            .await
        }
        Command::Discover {
            timeout,
            ble_only,
            no_ble,
        } => run_discover(timeout, ble_only, no_ble).await,
        Command::Send {
            files,
            to,
            timeout,
            name,
            ble,
            no_ble,
            send_meta,
            yes,
        } => run_send(files, to, timeout, name, ble, no_ble, send_meta, yes).await,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn cli_parses_subcommands() {
        assert!(Cli::try_parse_from(["quickshare", "receive", "--auto-accept", "--once", "--advert-mode", "header", "--no-ble-listener"]).is_ok());
        assert!(Cli::try_parse_from(["quickshare", "discover", "--timeout", "5", "--ble-only"]).is_ok());
        assert!(Cli::try_parse_from(["quickshare", "send", "--ble", "--send-meta", "linux", "--to", "Phone", "a.txt"]).is_ok());
    }

    #[test]
    fn human_bytes_formats_cleanly() {
        assert_eq!(human_bytes(512), "512 B");
        assert_eq!(human_bytes(1536), "1.5 KB");
        assert_eq!(human_bytes(2 * 1024 * 1024), "2.0 MB");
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
