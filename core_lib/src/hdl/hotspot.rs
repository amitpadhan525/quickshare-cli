//! Hosting a Wi-Fi network for the send-side bandwidth upgrade (dynamic role
//! switch): when the phone and PC share no LAN, the phone asks the *sender* to
//! host the upgraded medium — exactly what Quick Share for Windows does. We
//! bring up a NetworkManager hotspot (`shared` mode gives us DHCP/NAT at the
//! gateway address), hand its credentials to the phone over the BLE channel,
//! and tear it down when the transfer ends.
use std::net::Ipv4Addr;

use rand::RngExt;
use tokio::process::Command;

use crate::hdl::{ConcurrentHotspotGuard, HotspotMode};

const CON_NAME: &str = "packet-qs-hotspot";
/// Fixed listener port on the hotspot (matches the Quick Share UFW allow rule),
/// so host firewalls don't drop incoming peer connections.
pub const HOTSPOT_TCP_PORT: u16 = 45333;

/// Returns `true` if `dnsmasq` is installed (required by NetworkManager's
/// `ipv4.method=shared` hotspot mode).
pub fn has_dnsmasq() -> bool {
    if std::path::Path::new("/usr/bin/dnsmasq").is_file()
        || std::path::Path::new("/usr/sbin/dnsmasq").is_file()
    {
        return true;
    }
    if let Ok(path) = std::env::var("PATH") {
        for dir in std::env::split_paths(&path) {
            if dir.join("dnsmasq").is_file() {
                return true;
            }
        }
    }
    false
}

/// A live hotspot; dropping it tears the network down and restores the prior
/// Wi-Fi connection if one was active.
pub struct HotspotGuard {
    pub ssid: String,
    pub password: String,
    pub gateway: Ipv4Addr,
    pub frequency: i32,
    /// Which mode is active; reported to the user/logs so it is always obvious
    /// whether internet stays on (`Concurrent`) or pauses (`Exclusive`).
    pub mode: HotspotMode,
    /// Exclusive mode: the prior Wi-Fi connection to restore on teardown.
    prior: Option<String>,
    /// Concurrent mode: owns the hostapd/dnsmasq + virtual AP lifetime.
    concurrent: Option<ConcurrentHotspotGuard>,
    _advert_pause: crate::hdl::BleAdvertPauseGuard,
}

impl std::fmt::Debug for HotspotGuard {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        // Never print the password.
        f.debug_struct("HotspotGuard")
            .field("ssid", &self.ssid)
            .field("gateway", &self.gateway)
            .field("frequency", &self.frequency)
            .field("mode", &self.mode)
            .finish_non_exhaustive()
    }
}

impl Drop for HotspotGuard {
    fn drop(&mut self) {
        match self.mode {
            HotspotMode::Concurrent => {
                if let Some(guard) = self.concurrent.take() {
                    drop(guard);
                }
            }
            HotspotMode::Exclusive => {
                let _ = std::process::Command::new("nmcli")
                    .args(["connection", "delete", CON_NAME])
                    .output();
                if let Some(prior) = &self.prior {
                    let _ = std::process::Command::new("nmcli")
                        .args(["--wait", "0", "connection", "up", prior])
                        .spawn();
                }
            }
        }
        info!("Hotspot: '{}' torn down (mode={})", self.ssid, self.mode);
    }
}

const JOIN_CON_NAME: &str = "packet-qs-join";

/// A temporary membership of a peer-hosted network (the phone's Wi-Fi Direct
/// group / hotspot); dropping it leaves that network and restores the previous
/// Wi-Fi connection.
pub struct JoinGuard {
    ssid: String,
    prior: Option<String>,
    _advert_pause: crate::hdl::BleAdvertPauseGuard,
}

impl std::fmt::Debug for JoinGuard {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.debug_struct("JoinGuard")
            .field("ssid", &self.ssid)
            .finish_non_exhaustive()
    }
}

impl Drop for JoinGuard {
    fn drop(&mut self) {
        let _ = std::process::Command::new("nmcli")
            .args(["connection", "delete", JOIN_CON_NAME])
            .output();
        if let Some(prior) = &self.prior {
            let _ = std::process::Command::new("nmcli")
                .args(["--wait", "0", "connection", "up", prior])
                .spawn();
        }
        info!("Join: left '{}'", self.ssid);
    }
}

/// Joins a peer-hosted Wi-Fi network (the phone's Wi-Fi Direct group appears
/// as a WPA2 AP) and waits for an address. Takes the Wi-Fi interface off its
/// current network for the duration; the guard restores it on drop.
pub async fn join_wifi(ssid: &str, password: &str) -> Result<JoinGuard, anyhow::Error> {
    let devs = nmcli(&["-t", "-f", "DEVICE,TYPE", "device"]).await?;
    let ifname = devs
        .lines()
        .find_map(|l| l.strip_suffix(":wifi").map(str::to_owned))
        .ok_or_else(|| anyhow::anyhow!("no Wi-Fi interface"))?;

    // Remember the current Wi-Fi connection so it can be restored afterwards.
    let suffix = format!(":{ifname}");
    let prior = nmcli(&["-t", "-f", "NAME,DEVICE", "connection", "show", "--active"])
        .await
        .ok()
        .and_then(|out| {
            out.lines()
                .find_map(|l| l.strip_suffix(suffix.as_str()).map(str::to_owned))
        });

    let advert_pause = crate::hdl::BleAdvertPauseGuard::new();
    let _ = nmcli(&["connection", "delete", JOIN_CON_NAME]).await;

    // Try connecting directly first; rescan before retries if the beacon lagged.
    let mut last_err = None;
    for attempt in 1..=5u8 {
        if attempt > 1 {
            let _ = nmcli(&["device", "wifi", "rescan"]).await;
            tokio::time::sleep(std::time::Duration::from_millis(800)).await;
        }
        let mut args = vec![
            "device",
            "wifi",
            "connect",
            ssid,
            "password",
            password,
            "ifname",
            &ifname,
            "name",
            JOIN_CON_NAME,
        ];
        if attempt % 2 == 0 {
            args.extend(["hidden", "yes"]);
        }
        match nmcli(&args).await {
            Ok(_) => {
                last_err = None;
                break;
            }
            Err(e) => {
                debug!("Join: attempt {attempt} to join '{ssid}' failed: {e}");
                let _ = nmcli(&["connection", "delete", JOIN_CON_NAME]).await;
                last_err = Some(e);
            }
        }
    }
    let guard = JoinGuard {
        ssid: ssid.to_string(),
        prior,
        _advert_pause: advert_pause,
    };
    if let Some(e) = last_err {
        drop(guard); // restores the prior connection
        anyhow::bail!("couldn't join '{ssid}': {e}");
    }

    // Wait for an IPv4 address (DHCP from the phone).
    for _ in 0..25 {
        if let Ok(out) = nmcli(&["-g", "IP4.ADDRESS", "device", "show", &ifname]).await {
            if out
                .split('/')
                .next()
                .and_then(|s| s.trim().parse::<Ipv4Addr>().ok())
                .is_some()
            {
                info!("Join: on '{ssid}'");
                return Ok(guard);
            }
        }
        tokio::time::sleep(std::time::Duration::from_millis(400)).await;
    }
    drop(guard);
    anyhow::bail!("joined '{ssid}' but got no address")
}

async fn nmcli(args: &[&str]) -> Result<String, anyhow::Error> {
    let out = Command::new("nmcli")
        .args(args)
        .kill_on_drop(true)
        .output()
        .await?;
    if !out.status.success() {
        anyhow::bail!(
            "nmcli {args:?} failed: {}",
            String::from_utf8_lossy(&out.stderr).trim()
        );
    }
    Ok(String::from_utf8_lossy(&out.stdout).into_owned())
}

/// Brings up a WPA2 hotspot on the Wi-Fi interface and returns its live
/// credentials. Tries concurrent AP+STA mode first (internet stays on);
/// falls back to exclusive NM mode (internet pauses) if impossible.
pub async fn start_hotspot() -> Result<HotspotGuard, anyhow::Error> {
    if !has_dnsmasq() {
        anyhow::bail!(
            "dnsmasq is not installed (required by NetworkManager hotspot; install with: sudo pacman -S dnsmasq)"
        );
    }

    let devs = nmcli(&["-t", "-f", "DEVICE,TYPE", "device"]).await?;
    let ifname = devs
        .lines()
        .find_map(|l| l.strip_suffix(":wifi").map(str::to_owned))
        .ok_or_else(|| anyhow::anyhow!("no Wi-Fi interface"))?;

    // Pause BLE receiver advertising for the duration of the hotspot so
    // 2.4 GHz Bluetooth coexistence cannot starve Wi-Fi throughput.
    let advert_pause = crate::hdl::BleAdvertPauseGuard::new();

    // 1. Try concurrent AP+STA mode first: a dedicated virtual AP interface on
    //    the same channel as the upstream STA, hostapd + dnsmasq, internet
    //    stays up. Falls through to exclusive NM mode if impossible.
    match crate::hdl::hotspot_concurrent::start_concurrent_hotspot(&ifname, HOTSPOT_TCP_PORT).await
    {
        Ok(cguard) => {
            return Ok(HotspotGuard {
                ssid: cguard.ssid.clone(),
                password: cguard.password.clone(),
                gateway: cguard.gateway,
                frequency: cguard.frequency,
                mode: HotspotMode::Concurrent,
                prior: None,
                concurrent: Some(cguard),
                _advert_pause: advert_pause,
            });
        }
        Err(e) => {
            info!(
                "Hotspot: concurrent AP+STA unavailable ({e}); falling back to exclusive mode"
            );
        }
    }

    // 2. Exclusive mode: `nmcli device wifi hotspot` takes over the Wi-Fi
    //    interface; the prior connection is restored on teardown.
    // Remember the current Wi-Fi connection so it can be restored reliably on teardown.
    let suffix = format!(":{ifname}");
    let prior = nmcli(&["-t", "-f", "NAME,DEVICE", "connection", "show", "--active"])
        .await
        .ok()
        .and_then(|out| {
            out.lines().find_map(|l| {
                let name = l.strip_suffix(suffix.as_str())?;
                if name == CON_NAME || name == JOIN_CON_NAME {
                    None
                } else {
                    Some(name.to_owned())
                }
            })
        });

    // Scoped: ThreadRng is !Send and must not live across an await.
    let (ssid, password) = {
        let mut rng = rand::rng();
        let suffix: String = (0..2)
            .map(|_| rng.sample(rand::distr::Alphanumeric) as char)
            .collect();
        let password: String = (0..12)
            .map(|_| rng.sample(rand::distr::Alphanumeric) as char)
            .collect();
        // Temporary hotspot SSID name for peer transfer.
        (format!("FILE-TRANSFER-{suffix}"), password)
    };

    // Drop any stale instance, then bring the hotspot up.
    let _ = nmcli(&["connection", "delete", CON_NAME]).await;
    let env_5ghz = std::env::var("PACKET_HOTSPOT_5GHZ")
        .ok()
        .map(|v| v.trim().to_ascii_lowercase());
    let (try_5ghz, force_5ghz) = match env_5ghz.as_deref() {
        Some("off") | Some("0") | Some("false") => (false, false),
        Some("on") | Some("1") | Some("true") => (true, true),
        _ => (true, false),
    };
    let try_5ghz = if try_5ghz && !force_5ghz && !regdom_allows_5ghz_ap().await {
        info!(
            "Hotspot: 5 GHz AP blocked by regulatory domain (country 00 / PASSIVE-SCAN); falling back to 2.4 GHz (set regdom or reboot to enable 5 GHz)"
        );
        false
    } else {
        try_5ghz
    };
    let started = if try_5ghz {
        match tokio::time::timeout(
            std::time::Duration::from_secs(6),
            nmcli(&[
                "device", "wifi", "hotspot", "ifname", &ifname, "con-name", CON_NAME, "ssid",
                &ssid, "band", "a", "password", &password,
            ]),
        )
        .await
        {
            Ok(Ok(_)) => Ok(()),
            other => {
                info!("Hotspot: 5 GHz AP unavailable ({other:?}); falling back to 2.4 GHz");
                let _ = nmcli(&["connection", "delete", CON_NAME]).await;
                nmcli(&[
                    "device", "wifi", "hotspot", "ifname", &ifname, "con-name", CON_NAME, "ssid",
                    &ssid, "band", "bg", "password", &password,
                ])
                .await
                .map(|_| ())
            }
        }
    } else {
        nmcli(&[
            "device", "wifi", "hotspot", "ifname", &ifname, "con-name", CON_NAME, "ssid", &ssid,
            "band", "bg", "password", &password,
        ])
        .await
        .map(|_| ())
    };
    if let Err(e) = started {
        drop(advert_pause);
        if let Some(p) = &prior {
            let _ = nmcli(&["connection", "up", p]).await;
        }
        return Err(e);
    }

    // Our address on the hotspot (the DHCP gateway) appears once activation
    // completes.
    let mut gateway = None;
    for _ in 0..20 {
        if let Ok(out) = nmcli(&["-g", "IP4.ADDRESS", "device", "show", &ifname]).await {
            if let Some(ip) = out
                .split('/')
                .next()
                .and_then(|s| s.trim().parse::<Ipv4Addr>().ok())
            {
                gateway = Some(ip);
                break;
            }
        }
        tokio::time::sleep(std::time::Duration::from_millis(300)).await;
    }
    let Some(gateway) = gateway else {
        let _ = nmcli(&["connection", "delete", CON_NAME]).await;
        if let Some(p) = &prior {
            let _ = nmcli(&["connection", "up", p]).await;
        }
        anyhow::bail!("hotspot came up without an IPv4 gateway");
    };

    // Operating frequency (MHz) and width for the credentials/logs; best-effort.
    let mut frequency = 2437;
    let mut width_info = String::new();
    if let Ok(o) = Command::new("iw")
        .args(["dev", &ifname, "info"])
        .output()
        .await
    {
        let s = String::from_utf8_lossy(&o.stdout).into_owned();
        if let Some(pos) = s.find(" MHz") {
            let head = &s[..pos];
            if let Some(start) = head.rfind(|c: char| !c.is_ascii_digit()) {
                if let Ok(f) = head[start + 1..].parse::<i32>() {
                    frequency = f;
                }
            }
        }
        if let Some(wpos) = s.find("width: ") {
            let tail = &s[wpos..];
            if let Some(end) = tail.find([',', '\n', '\r']) {
                width_info = format!(", {}", tail[..end].trim());
            }
        }
    }

    info!(
        "Hotspot: '{ssid}' up on {ifname}, gateway {gateway}, freq {frequency} MHz{width_info} (port {HOTSPOT_TCP_PORT}/tcp, mode={})",
        HotspotMode::Exclusive
    );

    Ok(HotspotGuard {
        ssid,
        password,
        gateway,
        frequency,
        mode: HotspotMode::Exclusive,
        prior,
        concurrent: None,
        _advert_pause: advert_pause,
    })
}

/// Returns `true` if `iw reg get` shows at least one 5 GHz band without
/// `PASSIVE-SCAN` / `NO-IR` / `DFS` (i.e., AP beacons are allowed). When `iw`
/// is unavailable or reports no 5 GHz rules, returns `true` so `nmcli ... band a`
/// still gets a bounded attempt before falling back to 2.4 GHz.
async fn regdom_allows_5ghz_ap() -> bool {
    let Ok(out) = Command::new("iw").args(["reg", "get"]).output().await else {
        return true;
    };
    if !out.status.success() {
        return true;
    }
    parse_regdom_allows_5ghz_ap(&String::from_utf8_lossy(&out.stdout))
}

fn parse_regdom_allows_5ghz_ap(reg_output: &str) -> bool {
    let mut saw_5ghz = false;
    for line in reg_output.lines() {
        let trimmed = line.trim();
        let Some(rest) = trimmed.strip_prefix('(') else {
            continue;
        };
        let digits: String = rest.chars().take_while(|c| c.is_ascii_digit()).collect();
        let Ok(start_mhz) = digits.parse::<u32>() else {
            continue;
        };
        if !(5000..=5925).contains(&start_mhz) {
            continue;
        }
        saw_5ghz = true;
        let upper = trimmed.to_ascii_uppercase();
        if !upper.contains("PASSIVE-SCAN") && !upper.contains("NO-IR") && !upper.contains("DFS") {
            return true;
        }
    }
    !saw_5ghz
}

#[cfg(test)]
mod tests {
    use super::parse_regdom_allows_5ghz_ap;

    #[test]
    fn regdom_country_00_blocks_5ghz_ap() {
        let out = "\
global
country 00: DFS-UNSET
\t(2402 - 2472 @ 40), (6, 20), (N/A)
\t(5170 - 5250 @ 80), (6, 20), (N/A), AUTO-BW, PASSIVE-SCAN
\t(5250 - 5330 @ 80), (6, 20), (0 ms), DFS, AUTO-BW, PASSIVE-SCAN
\t(5735 - 5835 @ 80), (6, 20), (N/A), PASSIVE-SCAN
";
        assert!(!parse_regdom_allows_5ghz_ap(out));
    }

    #[test]
    fn regdom_country_in_allows_5ghz_ap() {
        let out = "\
global
country IN: DFS-JP
\t(2402 - 2482 @ 40), (N/A, 20), (N/A)
\t(5170 - 5250 @ 80), (N/A, 20), (N/A), AUTO-BW
\t(5250 - 5330 @ 80), (N/A, 20), (0 ms), DFS, AUTO-BW
\t(5735 - 5835 @ 80), (N/A, 30), (N/A)
";
        assert!(parse_regdom_allows_5ghz_ap(out));
    }

    #[test]
    fn empty_regdom_defaults_to_allowing_attempt() {
        assert!(parse_regdom_allows_5ghz_ap(""));
    }
}
