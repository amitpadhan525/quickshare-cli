use std::collections::HashMap;
use std::net::Ipv4Addr;

use anyhow::{anyhow, Context, bail};
use tokio::process::Command;

const HELPER: &str = "qs-hotspot";

/// How the hotspot is being run. Reported to the user/logs so it is always
/// obvious whether internet stays on (`Concurrent`) or pauses (`Exclusive`).
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum HotspotMode {
    Concurrent,
    Exclusive,
}

impl std::fmt::Display for HotspotMode {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match self {
            HotspotMode::Concurrent => write!(f, "concurrent (internet stays on)"),
            HotspotMode::Exclusive => write!(f, "exclusive (internet pauses)"),
        }
    }
}

/// A live concurrent AP+STA hotspot. Dropping it tears hostapd/dnsmasq down,
/// deletes the virtual AP interface and closes the firewall rules.
pub struct ConcurrentHotspotGuard {
    pub ssid: String,
    pub password: String,
    pub gateway: Ipv4Addr,
    pub frequency: i32,
    pub port: u16,
    pub ap_iface: String,
    pub sta_iface: String,
    state_dir: String,
}

impl Drop for ConcurrentHotspotGuard {
    fn drop(&mut self) {
        let _ = Command::new("pkexec")
            .args([
                HELPER,
                "--state",
                &self.state_dir,
                "stop",
                &self.port.to_string(),
            ])
            .output();
        info!(
            "Concurrent hotspot '{}' on {} torn down",
            self.ssid, self.ap_iface
        );
    }
}

/// Run `qs-hotspot detect` (read-only, no root needed).
async fn helper_detect() -> Result<HashMap<String, String>, anyhow::Error> {
    let out = Command::new(HELPER)
        .arg("detect")
        .output()
        .await
        .context(format!(
            "could not run '{HELPER} detect' (is the quickshare-cli helper installed?)"
        ))?;
    if !out.status.success() {
        bail!(
            "{HELPER} detect failed: {}",
            String::from_utf8_lossy(&out.stderr).trim()
        );
    }
    Ok(parse_kv(String::from_utf8_lossy(&out.stdout).trim()))
}

/// Run `qs-hotspot start <sta> <port>` (direct if root, else pkexec).
async fn helper_start(
    state_dir: &str,
    sta: &str,
    port: u16,
) -> Result<HashMap<String, String>, anyhow::Error> {
    let direct = Command::new(HELPER)
        .args(["--state", state_dir, "start", sta, &port.to_string()])
        .output()
        .await;
    if let Ok(out) = direct {
        if out.status.success() {
            return Ok(parse_kv(String::from_utf8_lossy(&out.stdout).trim()));
        }
    }
    let out = Command::new("pkexec")
        .args([
            HELPER,
            "--state",
            state_dir,
            "start",
            sta,
            &port.to_string(),
        ])
        .output()
        .await
        .context(format!("could not run 'pkexec {HELPER} start' (is polkit/pkexec available?)"))?;
    if !out.status.success() {
        bail!(
            "{HELPER} start failed: {}",
            String::from_utf8_lossy(&out.stderr).trim()
        );
    }
    Ok(parse_kv(String::from_utf8_lossy(&out.stdout).trim()))
}

/// Parse `KEY=VALUE` lines into a map (last value wins).
fn parse_kv(text: &str) -> HashMap<String, String> {
    let mut m = HashMap::new();
    for line in text.lines() {
        let line = line.trim();
        if line.is_empty() || line.starts_with('#') {
            continue;
        }
        if let Some((k, v)) = line.split_once('=') {
            m.insert(k.trim().to_owned(), v.trim().to_owned());
        }
    }
    m
}

fn req(map: &HashMap<String, String>, key: &str, what: &str) -> Result<String, anyhow::Error> {
    map.get(key)
        .cloned()
        .ok_or_else(|| anyhow!("{HELPER} output missing {key} ({what})"))
}

/// Bring up a concurrent AP+STA hotspot beside `sta` (the connected Wi-Fi
/// client interface) on the transfer `port`. Returns a guard that owns the
/// hotspot lifetime.
pub async fn start_concurrent_hotspot(sta: &str, port: u16) -> Result<ConcurrentHotspotGuard, anyhow::Error> {
    let detect = helper_detect()
        .await
        .context("failed to probe Wi-Fi environment")?;
    if detect.get("concurrent").map(|v| v.as_str()) != Some("yes") {
        bail!("driver does not support concurrent managed+AP");
    }
    if detect.get("dfs").map(|v| v.as_str()) == Some("yes") {
        let ch = detect.get("channel").cloned().unwrap_or_else(|| "?".into());
        bail!("upstream channel {ch} is DFS (52-144); concurrent AP refused");
    }
    let freq: i32 = detect
        .get("freq_mhz")
        .and_then(|v| v.parse().ok())
        .unwrap_or(0);

    let state_dir = std::env::temp_dir()
        .join(format!("qs-hotspot-{}", std::process::id()))
        .to_string_lossy()
        .into_owned();
    std::fs::create_dir_all(&state_dir)
        .context(format!("create hotspot state dir {state_dir}"))?;

    let result = helper_start(&state_dir, sta, port).await?;
    let mode = req(&result, "mode", "hotspot mode")?;
    if mode != "concurrent" {
        bail!("{HELPER} start did not return concurrent mode (got {mode:?})");
    }

    let ssid = req(&result, "ssid", "hotspot SSID")?;
    let password = req(&result, "password", "hotspot password")?;
    let gateway: Ipv4Addr = req(&result, "gateway", "hotspot gateway")
        .and_then(|g| g.parse().context("invalid gateway address"))?;
    let channel: u32 = req(&result, "channel", "hotspot channel")
        .and_then(|c| c.parse().context("invalid channel"))?;
    let ap_iface = req(&result, "ap_iface", "AP interface")?;
    let ret_port: u16 =
        req(&result, "port", "transfer port").and_then(|p| p.parse().context("invalid port"))?;

    if freq != 0 {
        let upstream_channel = match detect.get("band").map(|s| s.as_str()) {
            Some("5") => ((freq - 5000) / 5) as u32,
            Some("2.4") => ((freq - 2407) / 5 + 1) as u32,
            _ => channel,
        };
        if upstream_channel != channel {
            bail!(
                "hotspot channel {channel} != upstream channel {upstream_channel} ({freq} MHz)"
            );
        }
    }

    info!(
        "Concurrent hotspot: '{}' up on {} beside {} (gateway {}, port {}, mode={})",
        ssid, ap_iface, sta, gateway, ret_port, HotspotMode::Concurrent
    );

    Ok(ConcurrentHotspotGuard {
        ssid,
        password,
        gateway,
        frequency: freq,
        port: ret_port,
        ap_iface,
        sta_iface: sta.to_owned(),
        state_dir,
    })
}
