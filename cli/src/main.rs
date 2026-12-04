mod config;
mod tui;

use std::collections::BTreeMap;
use std::io::{self, Write};
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};

use anyhow::{Context, Result, anyhow};
use clap::{Parser, Subcommand, ValueEnum};
use config::{AppConfig, expand_home};
use rqs_lib::channel::{ChannelMessage, Message, TransferAction, TransferKind};
use rqs_lib::hdl::info::{TransferMetadata, TransferPayload, TransferPayloadKind};
use rqs_lib::{EndpointInfo, OutboundPayload, RQS, SendInfo, TransferState, Visibility};
use tokio::sync::broadcast;
use tracing_subscriber::layer::SubscriberExt;
use tracing_subscriber::util::SubscriberInitExt;
use tracing_subscriber::{EnvFilter, Layer};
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
        _no_ble_listener: bool,

        /// BLE receiver advertisement layout: header (default, 15/17B GATT/PSM), dual, or full
        #[arg(long, default_value = "header")]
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

    /// Run environment diagnostic (same checks as check.sh).
    Doctor {
        /// Also bring up and tear down a temporary concurrent hotspot to
        /// verify channel match + internet stay-on (needs root/polkit).
        #[arg(long)]
        live: bool,
    },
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

static LOG_FILE_PATH: OnceLock<PathBuf> = OnceLock::new();

#[derive(Clone)]
struct LogFileWriter(Arc<Mutex<std::fs::File>>);

struct LogFileGuard<'a>(std::sync::MutexGuard<'a, std::fs::File>);

impl io::Write for LogFileGuard<'_> {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        self.0.write(buf)
    }

    fn flush(&mut self) -> io::Result<()> {
        self.0.flush()
    }
}

impl<'a> tracing_subscriber::fmt::MakeWriter<'a> for LogFileWriter {
    type Writer = LogFileGuard<'a>;

    fn make_writer(&'a self) -> Self::Writer {
        LogFileGuard(self.0.lock().unwrap_or_else(|e| e.into_inner()))
    }
}

fn log_file_display() -> String {
    LOG_FILE_PATH
        .get()
        .cloned()
        .unwrap_or_else(config::resolve_log_path)
        .display()
        .to_string()
}

fn open_log_file() -> Option<(PathBuf, LogFileWriter)> {
    const MAX_LOG_BYTES: u64 = 4 * 1024 * 1024;
    let path = config::resolve_log_path();
    if let Some(parent) = path.parent() {
        let _ = std::fs::create_dir_all(parent);
    }
    if let Ok(meta) = std::fs::metadata(&path) {
        if meta.len() > MAX_LOG_BYTES {
            let mut backup = path.as_os_str().to_os_string();
            backup.push(".1");
            let _ = std::fs::rename(&path, PathBuf::from(backup));
        }
    }
    let file = std::fs::OpenOptions::new()
        .create(true)
        .append(true)
        .open(&path)
        .ok()?;
    let _ = LOG_FILE_PATH.set(path.clone());
    Some((path, LogFileWriter(Arc::new(Mutex::new(file)))))
}

fn build_console_filter(verbose: bool) -> EnvFilter {
    if std::env::var("RUST_LOG").is_ok() {
        EnvFilter::builder().from_env_lossy()
    } else if verbose {
        EnvFilter::builder().parse_lossy(
            "INFO,rqs_lib=TRACE,mdns_sd=ERROR,polling=ERROR,neli=ERROR,bluez_async=ERROR,bluer=INFO,btleplug=INFO",
        )
    } else {
        EnvFilter::builder().parse_lossy("OFF")
    }
}

fn init_logging(verbose: bool) {
    let file_level = if verbose {
        "INFO,rqs_lib=TRACE,quickshare=DEBUG,mdns_sd=WARN,polling=WARN,neli=WARN,bluez_async=WARN,bluer=INFO,btleplug=INFO"
    } else {
        "INFO,rqs_lib=DEBUG,quickshare=DEBUG,mdns_sd=WARN,polling=WARN,neli=WARN,bluez_async=WARN,bluer=INFO,btleplug=INFO"
    };
    let file_filter = EnvFilter::builder().parse_lossy(file_level);

    if let Some((_path, file_writer)) = open_log_file() {
        let file_layer = tracing_subscriber::fmt::layer()
            .with_ansi(false)
            .with_target(true)
            .with_writer(file_writer)
            .with_filter(file_filter);
        let console_layer = tracing_subscriber::fmt::layer()
            .with_target(verbose)
            .with_writer(tui::tui_safe_log_writer)
            .with_filter(build_console_filter(verbose));
        let _ = tracing_subscriber::registry()
            .with(file_layer)
            .with(console_layer)
            .try_init();
    } else {
        let console_layer = tracing_subscriber::fmt::layer()
            .with_target(verbose)
            .with_writer(tui::tui_safe_log_writer)
            .with_filter(build_console_filter(verbose));
        let _ = tracing_subscriber::registry().with(console_layer).try_init();
    }
}

fn transport_label(ei: &EndpointInfo) -> String {
    if ei.ble_addr.is_some() {
        if ei.ble_psm.is_some() {
            "BLE/L2CAP".to_string()
        } else {
            "BLE/GATT".to_string()
        }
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

struct ProgressTracker {
    started: Option<Instant>,
    last_draw: Option<Instant>,
    sample_time: Option<Instant>,
    sample_bytes: u64,
    speed_bps: f64,
    active: bool,
    last_ack: u64,
}

impl ProgressTracker {
    fn new() -> Self {
        Self {
            started: None,
            last_draw: None,
            sample_time: None,
            sample_bytes: 0,
            speed_bps: 0.0,
            active: false,
            last_ack: 0,
        }
    }

    fn reset(&mut self) {
        self.started = None;
        self.last_draw = None;
        self.sample_time = None;
        self.sample_bytes = 0;
        self.speed_bps = 0.0;
        self.active = false;
        self.last_ack = 0;
    }

    fn clear_line(&mut self) {
        if self.active {
            println!();
            self.active = false;
        }
    }

    fn update(&mut self, label: &str, ack: u64, total: u64) {
        let now = Instant::now();
        if self.started.is_none() {
            self.started = Some(now);
            self.sample_time = Some(now);
            self.sample_bytes = ack;
        }
        self.last_ack = ack;

        if let Some(st) = self.sample_time {
            let dt = now.duration_since(st).as_secs_f64();
            if dt >= 0.3 && ack >= self.sample_bytes {
                let inst = (ack - self.sample_bytes) as f64 / dt;
                self.speed_bps = if self.speed_bps <= 0.0 {
                    inst
                } else {
                    0.35 * inst + 0.65 * self.speed_bps
                };
                self.sample_time = Some(now);
                self.sample_bytes = ack;
            }
        }
        if self.speed_bps <= 0.0 {
            if let Some(started) = self.started {
                let elapsed = started.duration_since(started).as_secs_f64().max(now.duration_since(started).as_secs_f64());
                if elapsed > 0.15 {
                    self.speed_bps = ack as f64 / elapsed;
                }
            }
        }

        let complete = total > 0 && ack >= total;
        if !complete
            && self
                .last_draw
                .is_some_and(|prev| now.duration_since(prev) < Duration::from_millis(80))
        {
            return;
        }
        self.last_draw = Some(now);

        let short_label = if label.chars().count() > 22 {
            let head: String = label.chars().take(19).collect();
            format!("{head}...")
        } else {
            label.to_string()
        };

        let speed_str = if self.speed_bps > 0.0 {
            format!("{}/s", human_bytes(self.speed_bps.round() as u64))
        } else {
            "--/s".to_string()
        };

        let line = if total == 0 {
            format!("  {short_label:<22} 100%  {} · {speed_str}", human_bytes(ack))
        } else {
            let pct = ((ack as f64) * 100.0 / (total as f64)).min(100.0);
            const BAR_WIDTH: usize = 22;
            let filled = ((pct / 100.0) * (BAR_WIDTH as f64)).round() as usize;
            let filled = filled.min(BAR_WIDTH);
            let bar = format!("{}{}", "█".repeat(filled), "░".repeat(BAR_WIDTH - filled));
            let eta_str = if !complete && self.speed_bps > 1.0 && total > ack {
                let rem_secs = ((total - ack) as f64 / self.speed_bps).ceil() as u64;
                format!(" · {:02}:{:02}", rem_secs / 60, rem_secs % 60)
            } else {
                String::new()
            };
            format!(
                "  {short_label:<22} [{bar}] {pct:5.1}%  {} / {} · {speed_str}{eta_str}",
                human_bytes(ack),
                human_bytes(total),
            )
        };
        print!("\x1b[2K\r{line}");
        io::stdout().flush().ok();
        self.active = true;
    }

    fn finish_summary(&mut self, bytes: u64) -> Option<String> {
        let started = self.started?;
        let elapsed = started.elapsed().as_secs_f64().max(0.05);
        let used_bytes = if bytes > 0 { bytes } else { self.last_ack };
        let avg_bps = (used_bytes as f64 / elapsed).round() as u64;
        Some(format!(
            "{} in {:.1}s ({}/s)",
            human_bytes(used_bytes),
            elapsed,
            human_bytes(avg_bps)
        ))
    }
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
    _no_ble_listener: bool,
    advert_mode: String,
    save_received_text: bool,
) -> Result<()> {
    let res = run_receive_inner(
        name,
        dir,
        port,
        auto_accept,
        once,
        visibility,
        no_l2cap,
        _no_ble_listener,
        advert_mode,
        save_received_text,
    )
    .await;
    res.map(|_| ())
}

#[allow(clippy::too_many_arguments)]
async fn run_receive_inner(
    name: Option<String>,
    dir: Option<PathBuf>,
    port: Option<u32>,
    auto_accept: bool,
    once: bool,
    visibility: VisibilityArg,
    no_l2cap: bool,
    _no_ble_listener: bool,
    advert_mode: String,
    save_received_text: bool,
) -> Result<Vec<String>> {
    unsafe {
        std::env::remove_var("PACKET_RECEIVER");
        std::env::remove_var("PACKET_PREFER_BLE");
        std::env::remove_var("PACKET_BLE_SEND");
        std::env::remove_var("PACKET_SEND_META");
        if no_l2cap {
            std::env::set_var("PACKET_BLE_L2CAP", "off");
        } else {
            std::env::remove_var("PACKET_BLE_L2CAP");
        }
        // During receive, disable BLE listener/scanning to avoid radio
        // contention between scanning and the ReceiverAdvertiser (0xFEF3)
        // advertisement on single-radio adapters.
        std::env::set_var("PACKET_BLE_LISTENER", "off");
        if !advert_mode.eq_ignore_ascii_case("header") {
            std::env::set_var("PACKET_BLE_ADVERT", &advert_mode);
        } else {
            std::env::remove_var("PACKET_BLE_ADVERT");
        }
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

    tracing::info!(
        "receiver active: name={} port={:?} advert_mode={} dir={}",
        rqs.get_device_name(),
        rqs.port_number,
        advert_mode,
        out_dir.display()
    );
    println!("Quick Share — Ready to Receive");
    println!("  Device : {}", rqs.get_device_name());
    println!("  Saving : {}", out_dir.display());
    println!("Waiting for incoming transfers (Ctrl+C to stop)...");

    let ctrl_c = tokio::signal::ctrl_c();
    tokio::pin!(ctrl_c);

    let mut summary: Vec<String> = Vec::new();
    let mut progress = ProgressTracker::new();
    let mut saw_offer = false;
    loop {
        tokio::select! {
            _ = &mut ctrl_c => {
                progress.clear_line();
                println!("\nReceiver stopped.");
                summary.push("Stopped by user.".to_string());
                break;
            }
            ev = msg_rx.recv() => {
                let msg: ChannelMessage = match ev {
                    Ok(m) => m,
                    Err(broadcast::error::RecvError::Lagged(_)) => continue,
                    Err(broadcast::error::RecvError::Closed) => {
                        summary.push("Session ended.".to_string());
                        break;
                    }
                };
                let Some(client) = msg.msg.as_client() else { continue };
                if client.kind != TransferKind::Inbound {
                    continue;
                }
                let Some(state) = &client.state else { continue };

                match state {
                    TransferState::WaitingForUserConsent => {
                        saw_offer = true;
                        progress.clear_line();
                        progress.reset();
                        let md = client.metadata.as_ref();
                        let sender_name = md
                            .and_then(|m| m.source.as_ref().map(|s| s.name.as_str()))
                            .unwrap_or("Unknown device");
                        let dev_type = md
                            .and_then(|m| m.source.as_ref().map(|s| format!("{:?}", s.device_type)))
                            .unwrap_or_else(|| "Device".to_string());
                        let pin = md.and_then(|m| m.pin_code.as_deref()).unwrap_or("----");

                        let summary_lines = md.map(format_offer_summary).unwrap_or_default();
                        let subtitle = format!("From {sender_name} ({dev_type}) · PIN: {pin}");

                        println!("\nIncoming share from {sender_name} (PIN: {pin})");
                        for line in &summary_lines {
                            println!("  {line}");
                        }

                        let accept = if auto_accept {
                            println!("  Auto-accepting...");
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
                                progress.update(label, md.ack_bytes, md.total_bytes);
                            }
                        }
                    }
                    TransferState::Finished => {
                        progress.clear_line();
                        let stats = client
                            .metadata
                            .as_ref()
                            .and_then(|m| progress.finish_summary(m.total_bytes));
                        if let Some(md) = &client.metadata {
                            if let Some(paths) = &md.saved_paths {
                                let hdr = match &stats {
                                    Some(s) => format!("Transfer complete ({s}):"),
                                    None => format!("Transfer complete ({}):", human_bytes(md.total_bytes)),
                                };
                                println!("{hdr}");
                                summary.push(hdr);
                                for p in paths {
                                    println!("  Saved: {p}");
                                    summary.push(format!("Saved: {p}"));
                                }
                            } else if let Some(TransferPayload::Text(t)) = &md.payload {
                                println!("Received text:\n{t}");
                                summary.push(format!("Received text ({} chars)", t.len()));
                                if save_received_text {
                                    save_text_to_dir(&out_dir, t);
                                }
                            } else if let Some(TransferPayload::Url(u)) = &md.payload {
                                println!("Received URL: {u}");
                                summary.push(format!("Received URL: {u}"));
                                if save_received_text {
                                    save_text_to_dir(&out_dir, u);
                                }
                            } else if let Some(TransferPayload::Wifi { ssid, password, security_type }) = &md.payload {
                                println!("Received Wi-Fi credentials:");
                                println!("  SSID     : {ssid}");
                                println!("  Password : {password}");
                                println!("  Security : {security_type:?}");
                                summary.push(format!("Received Wi-Fi credentials: {ssid}"));
                            } else {
                                println!("Transfer complete.");
                                summary.push("Transfer complete.".to_string());
                            }
                        } else {
                            println!("Transfer complete.");
                            summary.push("Transfer complete.".to_string());
                        }
                        if once {
                            break;
                        }
                    }
                    TransferState::Rejected => {
                        progress.clear_line();
                        println!("Transfer declined.");
                        summary.push("Transfer declined.".to_string());
                        if once {
                            break;
                        }
                    }
                    TransferState::Cancelled | TransferState::Disconnected => {
                        progress.clear_line();
                        if matches!(state, TransferState::Disconnected) && !saw_offer {
                            tracing::debug!("pre-transfer BLE probe disconnected before offer; continuing to listen");
                            continue;
                        }
                        println!("Transfer ended ({state:?}).");
                        summary.push(format!("Transfer ended ({state:?})."));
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
    Ok(summary)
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
    let mut deadline = tokio::time::Instant::now() + timeout;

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
                        if prefer_ble || ei.ble_addr.is_none() {
                            break;
                        }
                        // Matched over BLE first: wait briefly (up to 800ms) in case
                        // the same device resolves over Wi-Fi mDNS right after.
                        deadline = deadline.min(tokio::time::Instant::now() + Duration::from_millis(800));
                    }
                } else if !print_live && is_new {
                    // Stop fairly soon once at least one device is found so interactive CLI
                    // doesn't wait the entire scan timeout while still catching siblings.
                    deadline = deadline.min(tokio::time::Instant::now() + Duration::from_millis(1200));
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
        if ble_only {
            std::env::set_var("PACKET_PREFER_BLE", "on");
        } else {
            std::env::remove_var("PACKET_PREFER_BLE");
        }
        if no_ble {
            std::env::set_var("PACKET_BLE_SEND", "off");
        } else {
            std::env::remove_var("PACKET_BLE_SEND");
        }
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
        if ble {
            std::env::set_var("PACKET_PREFER_BLE", "on");
        } else {
            std::env::remove_var("PACKET_PREFER_BLE");
        }
        if no_ble {
            std::env::set_var("PACKET_BLE_SEND", "off");
        } else {
            std::env::remove_var("PACKET_BLE_SEND");
        }
        if !send_meta.eq_ignore_ascii_case("auto") {
            std::env::set_var("PACKET_SEND_META", send_meta);
        } else {
            std::env::remove_var("PACKET_SEND_META");
        }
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

    println!("Scanning for devices ({timeout_secs}s) to send {summary_label}...");

    let scan_window = Duration::from_secs(timeout_secs);
    let found = collect_endpoints(&mut disc_rx, scan_window, to.as_deref(), ble, false).await;

    rqs.stop_discovery();
    tokio::time::sleep(Duration::from_millis(100)).await;

    let mut candidates: Vec<EndpointInfo> = found.into_values().collect();
    candidates.sort_by_key(|ei| {
        if ble {
            (ei.ble_addr.is_none(), ei.name.clone().unwrap_or_default())
        } else {
            (ei.ble_addr.is_some(), ei.name.clone().unwrap_or_default())
        }
    });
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
            _ => {
                let wifi_matches: Vec<EndpointInfo> = matches
                    .iter()
                    .filter(|ei| ei.ble_addr.is_none())
                    .cloned()
                    .collect();
                if !ble && wifi_matches.len() == 1 {
                    wifi_matches.into_iter().next().unwrap()
                } else {
                    pick_from_cli_list(matches).await?
                }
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
                let _ = tokio::time::timeout(Duration::from_secs(6), rqs.stop()).await;
                return Err(anyhow!("canceled"));
            }
        }
        candidates.into_iter().next().unwrap()
    } else {
        pick_from_cli_list(candidates).await?
    };

    let res = execute_send_to_target(
        &rqs,
        &send_tx,
        &mut msg_rx,
        target,
        outbound_payload,
        &progress_label,
    )
    .await;

    let _ = tokio::time::timeout(Duration::from_secs(6), rqs.stop()).await;
    res.map(|_| ())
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
) -> Result<Option<String>> {
    let target_name = target.name.clone().unwrap_or_else(|| target.id.clone());
    let via_ble = target.ble_addr.is_some();
    let target_addr = endpoint_target_summary(&target);
    let si = SendInfo {
        id: target.id.clone(),
        name: target_name.clone(),
        addr: target_addr.clone(),
        ob: payload,
        ble: via_ble,
    };

    tracing::info!(
        "outbound connect: name={:?} via={} addr={}",
        target_name,
        if via_ble { "ble" } else { "wifi" },
        target_addr
    );
    println!("Connecting to {target_name:?}...");
    send_tx
        .send(si)
        .await
        .map_err(|_| anyhow!("internal send channel closed"))?;

    let ctrl_c = tokio::signal::ctrl_c();
    tokio::pin!(ctrl_c);

    let mut shown_pin = false;
    let mut progress = ProgressTracker::new();
    loop {
        tokio::select! {
            _ = &mut ctrl_c => {
                progress.clear_line();
                return Err(anyhow!("canceled by user"));
            }
            ev = msg_rx.recv() => {
                let msg: ChannelMessage = match ev {
                    Ok(m) => m,
                    Err(broadcast::error::RecvError::Lagged(_)) => continue,
                    Err(broadcast::error::RecvError::Closed) => {
                        progress.clear_line();
                        return Err(anyhow!("session closed"));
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
                                println!("  PIN Code: {pin} — Waiting for acceptance...");
                                shown_pin = true;
                            }
                        }
                    }
                    TransferState::SendingFiles => {
                        if let Some(md) = &client.metadata {
                            if md.total_bytes > 0 {
                                progress.update(progress_label, md.ack_bytes, md.total_bytes);
                            }
                        }
                    }
                    TransferState::Finished => {
                        progress.clear_line();
                        let stats = client
                            .metadata
                            .as_ref()
                            .and_then(|m| progress.finish_summary(m.total_bytes));
                        match &stats {
                            Some(s) => println!("Transfer complete ({s})."),
                            None => println!("Transfer complete."),
                        }
                        return Ok(stats);
                    }
                    TransferState::Rejected => {
                        progress.clear_line();
                        return Err(anyhow!("transfer declined by recipient"));
                    }
                    TransferState::Cancelled => {
                        progress.clear_line();
                        return Err(anyhow!("transfer canceled"));
                    }
                    TransferState::Disconnected => {
                        progress.clear_line();
                        return Err(anyhow!("transfer failed or disconnected (log: {})", log_file_display()));
                    }
                    _ => {}
                }
            }
        }
    }
}

async fn run_interactive(mut app_cfg: AppConfig, cfg_path: PathBuf) -> Result<()> {
    loop {
        let subtitle = format!(
            "Device: {} · Saving to: {}",
            app_cfg.device_name, app_cfg.download_dir
        );
        let opts = vec![
            MenuOption::new(
                "1",
                "Send",
                "Choose files, text, or URL to send",
                "send",
            ),
            MenuOption::new(
                "2",
                "Receive",
                &format!("Wait for incoming files ({})", app_cfg.download_dir),
                "receive",
            ),
            MenuOption::new(
                "3",
                "Settings",
                "Device name, download folder, auto-accept",
                "settings",
            ),
            MenuOption::new("0", "Exit", "", "exit"),
        ];
        let title = format!("Quick Share ({VERSION})");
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
            std::env::remove_var("PACKET_PREFER_BLE");
            std::env::remove_var("PACKET_SEND_META");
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
            tokio::time::sleep(Duration::from_millis(100)).await;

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

        let (menu_title, menu_sub, details) = match &send_res {
            Ok(Some(stats)) => (
                "Transfer Complete".to_string(),
                format!("Sent to {target_name}"),
                vec![format!("Summary: {stats}")],
            ),
            Ok(None) => (
                "Transfer Complete".to_string(),
                format!("Sent to {target_name}"),
                vec![],
            ),
            Err(e) => (
                "Transfer Failed".to_string(),
                format!("Could not complete transfer to {target_name}"),
                vec![format!("Reason: {e}")],
            ),
        };
        let opts = vec![
            MenuOption::new("1", "Send another", "", "again"),
            MenuOption::new("2", "Main menu", "", "main"),
            MenuOption::new("0", "Exit", "", "exit"),
        ];
        let next = tokio::task::spawn_blocking(move || {
            tui::select_menu(&menu_title, &menu_sub, &details, &opts)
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
        let res = run_receive_inner(
            Some(app_cfg.device_name.clone()),
            Some(PathBuf::from(&app_cfg.download_dir)),
            Some(app_cfg.port as u32),
            app_cfg.auto_accept,
            true,
            VisibilityArg::Visible,
            false,
            false,
            "header".to_string(),
            app_cfg.save_received_text,
        )
        .await;
        let (menu_title, menu_sub, details) = match res {
            Ok(summary) => (
                "Receive Finished".to_string(),
                "Choose what to do next".to_string(),
                summary,
            ),
            Err(e) => (
                "Receive Failed".to_string(),
                format!("Error: {e}"),
                vec![format!("Log file: {}", log_file_display())],
            ),
        };
        let opts = vec![
            MenuOption::new("1", "Receive another", "", "again"),
            MenuOption::new("2", "Main menu", "", "main"),
            MenuOption::new("0", "Exit", "", "exit"),
        ];
        let next = tokio::task::spawn_blocking(move || {
            tui::select_menu(&menu_title, &menu_sub, &details, &opts)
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
    let mut status_msg: Option<String> = None;
    loop {
        let subtitle = format!("Config: {}", cfg_path.display());
        let opts = vec![
            MenuOption::new(
                "1",
                &format!("Device Name         {}", app_cfg.device_name),
                "",
                "device_name",
            ),
            MenuOption::new(
                "2",
                &format!("Download Folder     {}", app_cfg.download_dir),
                "",
                "download_dir",
            ),
            MenuOption::new(
                "3",
                &format!("Device Type         {} (press to cycle)", app_cfg.device_type),
                "",
                "device_type",
            ),
            MenuOption::new(
                "4",
                &format!(
                    "Auto-Accept         {}",
                    if app_cfg.auto_accept { "On" } else { "Off" }
                ),
                "",
                "auto_accept",
            ),
            MenuOption::new(
                "5",
                &format!("Scan Timeout        {}s", app_cfg.scan_timeout_seconds),
                "",
                "scan_timeout_seconds",
            ),
            MenuOption::new(
                "6",
                &format!(
                    "Save Received Text  {}",
                    if app_cfg.save_received_text { "On" } else { "Off" }
                ),
                "",
                "save_received_text",
            ),
            MenuOption::new("0", "Back to main menu", "", "back"),
        ];
        let mut details = vec![format!("Log file: {}", log_file_display())];
        if let Some(msg) = status_msg.take() {
            details.insert(0, msg);
        }
        let sub_clone = subtitle.clone();
        let sel = tokio::task::spawn_blocking(move || {
            tui::select_menu("Settings", &sub_clone, &details, &opts)
        })
        .await??;
        let Some(key) = sel else { return Ok(false) };
        if key == "back" {
            return Ok(false);
        }

        // Handle toggles and cycles immediately without opening a text input box.
        let instant_val = match key.as_str() {
            "auto_accept" => Some(if app_cfg.auto_accept { "false" } else { "true" }),
            "save_received_text" => Some(if app_cfg.save_received_text { "false" } else { "true" }),
            "device_type" => Some(match app_cfg.device_type.as_str() {
                "laptop" => "phone",
                "phone" => "tablet",
                _ => "laptop",
            }),
            _ => None,
        };
        if let Some(val) = instant_val {
            if let Err(e) = app_cfg.set(&key, val).and_then(|_| app_cfg.save(cfg_path)) {
                status_msg = Some(format!("Error: {e}"));
            } else {
                status_msg = Some(format!("Updated {key} = {val}"));
            }
            continue;
        }

        let title = match key.as_str() {
            "device_name" => "Device Name",
            "download_dir" => "Download Folder",
            "scan_timeout_seconds" => "Scan Timeout (seconds)",
            _ => "Update Setting",
        };
        let sub_clone = subtitle.clone();
        let prompt_res = tokio::task::spawn_blocking(move || {
            tui::prompt_text(title, &sub_clone, "Enter new value...")
        })
        .await??;
        match prompt_res {
            PromptAction::Exit => return Ok(true),
            PromptAction::Back => continue,
            PromptAction::Submit(val) => {
                if let Err(e) = app_cfg.set(&key, &val).and_then(|_| app_cfg.save(cfg_path)) {
                    status_msg = Some(format!("Error: {e}"));
                } else {
                    status_msg = Some(format!("Saved {key}."));
                }
            }
        }
    }
}

/// Locate the `qs-doctor.sh` helper.
fn doctor_helper_path() -> Option<std::path::PathBuf> {
    for name in ["qs-doctor", "qs-doctor.sh"] {
        if let Ok(p) = std::env::var("PATH") {
            for dir in std::env::split_paths(&p) {
                let cand = dir.join(name);
                if cand.is_file() {
                    return Some(cand);
                }
            }
        }
    }
    if let Ok(exe) = std::env::current_exe() {
        let mut dir = exe.parent().unwrap().to_path_buf();
        for _ in 0..5 {
            for cand in [dir.join("scripts").join("qs-doctor.sh"), dir.join("qs-doctor.sh")] {
                if cand.is_file() {
                    return Some(cand);
                }
            }
            if !dir.pop() {
                break;
            }
        }
    }
    None
}

/// Run the environment diagnostic (same checks as check.sh).
fn run_doctor(live: bool) -> Result<()> {
    let helper = match doctor_helper_path() {
        Some(p) => p,
        None => {
            return Err(anyhow::anyhow!(
                "qs-doctor.sh helper not found (install quickshare-cli or run from the repo)"
            ));
        }
    };

    let mut args: Vec<std::ffi::OsString> = Vec::new();
    if live {
        args.push("--live".into());
    }

    let runner = if live { "pkexec" } else { "bash" };

    let status = std::process::Command::new(runner)
        .arg(&helper)
        .args(&args)
        .status()
        .context(format!("failed to run {runner} {helper:?}"))?;

    if status.success() {
        Ok(())
    } else {
        Err(anyhow::anyhow!(
            "qs-doctor.sh exited with {}",
            status.code().map(|c| c.to_string()).unwrap_or_else(|| "signal".into())
        ))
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
    tui::install_panic_hook();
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
    init_logging(cli.verbose);
    tracing::info!(
        "=== quickshare {} started (cmd={}, log={}) ===",
        VERSION,
        cli.command.as_ref().map(|c| match c {
            Command::Receive { .. } => "receive",
            Command::Discover { .. } => "discover",
            Command::Send { .. } => "send",
            Command::Config { .. } => "config",
            Command::Doctor { .. } => "doctor",
            Command::Version => "version",
        }).unwrap_or("interactive"),
        log_file_display()
    );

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
        Some(Command::Doctor { live }) => run_doctor(live),
        Some(Command::Receive {
            name,
            dir,
            port,
            auto_accept,
            once,
            visibility,
            no_l2cap,
            _no_ble_listener,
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
                _no_ble_listener,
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
