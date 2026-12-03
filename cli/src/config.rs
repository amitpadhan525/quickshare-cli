use std::fs;
use std::path::{Path, PathBuf};

use anyhow::{Context, Result, anyhow};
use serde::{Deserialize, Serialize};

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(default)]
pub struct AppConfig {
    pub device_name: String,
    pub device_type: String,
    pub download_dir: String,
    pub port: u16,
    pub auto_accept: bool,
    pub scan_timeout_seconds: u64,
    pub qr_timeout_seconds: u64,
    pub save_received_text: bool,
    pub beta_offline_transport: bool,
    pub verbose: bool,
}

impl Default for AppConfig {
    fn default() -> Self {
        Self {
            device_name: default_hostname(),
            device_type: "laptop".to_string(),
            download_dir: default_download_dir(),
            port: 45333,
            auto_accept: false,
            scan_timeout_seconds: 10,
            qr_timeout_seconds: 120,
            save_received_text: false,
            beta_offline_transport: true,
            verbose: false,
        }
    }
}

impl AppConfig {
    pub fn load_or_create(cfg_path_override: Option<&str>) -> Result<(Self, PathBuf)> {
        let path = resolve_config_path(cfg_path_override)?;
        if !path.exists() {
            let cfg = Self::default();
            if let Err(e) = cfg.save(&path) {
                return Err(anyhow!("create default config {}: {e}", path.display()));
            }
            return Ok((cfg, path));
        }

        let raw = fs::read_to_string(&path)
            .with_context(|| format!("read config {}", path.display()))?;
        let mut cfg: Self = if raw.trim().is_empty() {
            Self::default()
        } else {
            serde_json::from_str(&raw)
                .with_context(|| format!("parse config {}", path.display()))?
        };
        cfg.normalize();
        cfg.validate()
            .with_context(|| format!("invalid config {}", path.display()))?;
        Ok((cfg, path))
    }

    pub fn save(&self, path: &Path) -> Result<()> {
        let mut cfg = self.clone();
        cfg.normalize();
        cfg.validate()?;
        if let Some(parent) = path.parent() {
            if !parent.as_os_str().is_empty() {
                fs::create_dir_all(parent)
                    .with_context(|| format!("create config dir {}", parent.display()))?;
            }
        }
        let mut out = serde_json::to_string_pretty(&cfg)?;
        out.push('\n');
        fs::write(path, out).with_context(|| format!("write config {}", path.display()))?;
        Ok(())
    }

    pub fn set(&mut self, key: &str, value: &str) -> Result<()> {
        let val = value.trim();
        match key.trim().to_ascii_lowercase().as_str() {
            "device_name" => {
                if val.is_empty() {
                    return Err(anyhow!("device_name cannot be empty"));
                }
                self.device_name = val.to_string();
            }
            "device_type" => {
                let norm = val.to_ascii_lowercase();
                if !matches!(norm.as_str(), "laptop" | "phone" | "tablet") {
                    return Err(anyhow!(
                        "device_type must be laptop, phone, or tablet, got {val:?}"
                    ));
                }
                self.device_type = norm;
            }
            "download_dir" => {
                if val.is_empty() {
                    return Err(anyhow!("download_dir cannot be empty"));
                }
                self.download_dir = expand_home(val);
            }
            "port" => {
                let p: u16 = val
                    .parse()
                    .map_err(|_| anyhow!("port must be between 0 and 65535, got {val:?}"))?;
                self.port = p;
            }
            "auto_accept" => {
                self.auto_accept = parse_bool(val, "auto_accept")?;
            }
            "scan_timeout_seconds" => {
                let s: u64 = val.parse().map_err(|_| {
                    anyhow!("scan_timeout_seconds must be between 1 and 300, got {val:?}")
                })?;
                if !(1..=300).contains(&s) {
                    return Err(anyhow!(
                        "scan_timeout_seconds must be between 1 and 300, got {val:?}"
                    ));
                }
                self.scan_timeout_seconds = s;
            }
            "qr_timeout_seconds" => {
                let s: u64 = val.parse().map_err(|_| {
                    anyhow!("qr_timeout_seconds must be between 5 and 600, got {val:?}")
                })?;
                if !(5..=600).contains(&s) {
                    return Err(anyhow!(
                        "qr_timeout_seconds must be between 5 and 600, got {val:?}"
                    ));
                }
                self.qr_timeout_seconds = s;
            }
            "save_received_text" => {
                self.save_received_text = parse_bool(val, "save_received_text")?;
            }
            "beta_offline_transport" => {
                self.beta_offline_transport = parse_bool(val, "beta_offline_transport")?;
            }
            "verbose" => {
                self.verbose = parse_bool(val, "verbose")?;
            }
            other => {
                return Err(anyhow!("unknown config key {other:?}"));
            }
        }
        self.validate()
    }

    pub fn validate(&self) -> Result<()> {
        if self.device_name.trim().is_empty() {
            return Err(anyhow!("device_name cannot be empty"));
        }
        if !matches!(
            self.device_type.as_str(),
            "laptop" | "phone" | "tablet" | "unknown"
        ) {
            return Err(anyhow!("invalid device_type {:?}", self.device_type));
        }
        if self.download_dir.trim().is_empty() {
            return Err(anyhow!("download_dir cannot be empty"));
        }
        if !(1..=300).contains(&self.scan_timeout_seconds) {
            return Err(anyhow!(
                "scan_timeout_seconds {} out of range (1-300)",
                self.scan_timeout_seconds
            ));
        }
        if !(5..=600).contains(&self.qr_timeout_seconds) {
            return Err(anyhow!(
                "qr_timeout_seconds {} out of range (5-600)",
                self.qr_timeout_seconds
            ));
        }
        Ok(())
    }

    pub fn normalize(&mut self) {
        if self.device_name.trim().is_empty() {
            self.device_name = default_hostname();
        }
        if self.device_type.trim().is_empty() {
            self.device_type = "laptop".to_string();
        } else {
            self.device_type = self.device_type.trim().to_ascii_lowercase();
        }
        if self.download_dir.trim().is_empty() {
            self.download_dir = default_download_dir();
        } else {
            self.download_dir = expand_home(&self.download_dir);
        }
        if self.scan_timeout_seconds == 0 {
            self.scan_timeout_seconds = 10;
        }
        if self.qr_timeout_seconds == 0 {
            self.qr_timeout_seconds = 120;
        }
    }
}

fn parse_bool(val: &str, key: &str) -> Result<bool> {
    match val.to_ascii_lowercase().as_str() {
        "true" | "1" | "yes" | "y" | "on" => Ok(true),
        "false" | "0" | "no" | "n" | "off" => Ok(false),
        _ => Err(anyhow!("{key} must be true or false, got {val:?}")),
    }
}

pub fn resolve_config_path(cfg_path_override: Option<&str>) -> Result<PathBuf> {
    if let Some(p) = cfg_path_override.map(str::trim).filter(|s| !s.is_empty()) {
        return Ok(PathBuf::from(expand_home(p)));
    }
    if let Ok(env) = std::env::var("QUICKSHARE_CONFIG") {
        let env = env.trim();
        if !env.is_empty() {
            return Ok(PathBuf::from(expand_home(env)));
        }
    }
    if let Some(base) = dirs_next::BaseDirs::new() {
        return Ok(base.config_dir().join("quickshare").join("config.json"));
    }
    Ok(PathBuf::from("quickshare-config.json"))
}

pub fn resolve_log_path() -> PathBuf {
    if let Ok(env) = std::env::var("QUICKSHARE_LOG") {
        let env = env.trim();
        if !env.is_empty() {
            return PathBuf::from(expand_home(env));
        }
    }
    if let Some(base) = dirs_next::BaseDirs::new() {
        let dir = base
            .state_dir()
            .unwrap_or_else(|| base.cache_dir())
            .join("quickshare");
        return dir.join("quickshare.log");
    }
    std::env::temp_dir().join("quickshare.log")
}

pub fn default_download_dir() -> String {
    if let Some(u) = dirs_next::UserDirs::new() {
        return u.home_dir().join("quickshare").to_string_lossy().into_owned();
    }
    "quickshare".to_string()
}

pub fn expand_home(p: &str) -> String {
    if p == "~" || p.starts_with("~/") || p.starts_with("~\\") {
        if let Some(u) = dirs_next::UserDirs::new() {
            let home = u.home_dir();
            if p == "~" {
                return home.to_string_lossy().into_owned();
            }
            return home.join(&p[2..]).to_string_lossy().into_owned();
        }
    }
    p.to_string()
}

fn default_hostname() -> String {
    if let Ok(h) = std::env::var("HOSTNAME") {
        let h = h.trim().trim_end_matches(".local");
        if !h.is_empty() {
            return h.to_string();
        }
    }
    if let Ok(h) = fs::read_to_string("/etc/hostname") {
        let h = h.trim().trim_end_matches(".local");
        if !h.is_empty() {
            return h.to_string();
        }
    }
    "QuickShare-CLI".to_string()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn config_set_and_validate_works() {
        let mut cfg = AppConfig::default();
        assert_eq!(cfg.port, 45333);
        assert!(cfg.beta_offline_transport);

        cfg.set("device_name", "Arch-Laptop").unwrap();
        cfg.set("auto_accept", "true").unwrap();
        cfg.set("scan_timeout_seconds", "10").unwrap();
        cfg.set("port", "45333").unwrap();
        assert_eq!(cfg.device_name, "Arch-Laptop");
        assert!(cfg.auto_accept);
        assert_eq!(cfg.scan_timeout_seconds, 10);

        assert!(cfg.set("device_name", "   ").is_err());
        assert!(cfg.set("scan_timeout_seconds", "0").is_err());
        assert!(cfg.set("unknown_key", "1").is_err());
    }

    #[test]
    fn expand_home_expands_tilde() {
        let expanded = expand_home("~/quickshare");
        assert!(!expanded.starts_with("~/"));
        assert!(expanded.ends_with("quickshare"));
    }
}
