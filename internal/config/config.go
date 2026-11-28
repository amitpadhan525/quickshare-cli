package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
)

// Config stores persistent settings for quickshare-cli.
type Config struct {
	DeviceName           string `json:"device_name"`
	DeviceType           string `json:"device_type"`
	DownloadDir          string `json:"download_dir"`
	Port                 int    `json:"port"`
	AutoAccept           bool   `json:"auto_accept"`
	ScanTimeoutSeconds   int    `json:"scan_timeout_seconds"`
	QRTimeoutSeconds     int    `json:"qr_timeout_seconds"`
	SaveReceivedText     bool   `json:"save_received_text"`
	BetaOfflineTransport bool   `json:"beta_offline_transport"`
	Verbose              bool   `json:"verbose"`
}

// Default returns the default configuration with DownloadDir set to ~/quickshare.
func Default() Config {
	return Config{
		DeviceName:           defaultHostname(),
		DeviceType:           "laptop",
		DownloadDir:          DefaultDownloadDir(),
		Port:                 45333,
		AutoAccept:           false,
		ScanTimeoutSeconds:   5,
		QRTimeoutSeconds:     120,
		SaveReceivedText:     false,
		BetaOfflineTransport: true,
		Verbose:              false,
	}
}

// DefaultDownloadDir returns ~/quickshare (e.g. /home/<user>/quickshare on Linux).
func DefaultDownloadDir() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "quickshare"
	}
	return filepath.Join(home, "quickshare")
}

// DefaultPath returns the default config file path (~/.config/quickshare/config.json).
func DefaultPath() (string, error) {
	if env := strings.TrimSpace(os.Getenv("QUICKSHARE_CONFIG")); env != "" {
		return ExpandHome(env), nil
	}
	base, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(base) == "" {
		home, hErr := os.UserHomeDir()
		if hErr != nil || strings.TrimSpace(home) == "" {
			return "quickshare-config.json", nil
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "quickshare", "config.json"), nil
}

// LoadOrCreate reads the config file at path (or DefaultPath if empty), creating it with defaults if missing.
func LoadOrCreate(path string) (Config, string, error) {
	if strings.TrimSpace(path) == "" {
		var err error
		path, err = DefaultPath()
		if err != nil {
			return Default(), "", err
		}
	} else {
		path = ExpandHome(path)
	}

	cfg := Default()
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if saveErr := Save(path, cfg); saveErr != nil {
				return cfg, path, fmt.Errorf("create default config %s: %w", path, saveErr)
			}
			return cfg, path, nil
		}
		return cfg, path, fmt.Errorf("read config %s: %w", path, err)
	}

	if len(strings.TrimSpace(string(data))) > 0 {
		if err := json.Unmarshal(data, &cfg); err != nil {
			return Default(), path, fmt.Errorf("parse config %s: %w", path, err)
		}
	}
	cfg.normalize()
	if err := cfg.Validate(); err != nil {
		return Default(), path, fmt.Errorf("invalid config %s: %w", path, err)
	}
	return cfg, path, nil
}

// Save writes cfg formatted as JSON to path.
func Save(path string, cfg Config) error {
	cfg.normalize()
	if err := cfg.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(path, data, 0o644)
}

// Set updates a single configuration key from a string value.
func (c *Config) Set(key, value string) error {
	val := strings.TrimSpace(value)
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "device_name":
		if val == "" {
			return errors.New("device_name cannot be empty")
		}
		c.DeviceName = val
	case "device_type":
		if _, err := protocol.ParseDeviceType(val); err != nil {
			return err
		}
		c.DeviceType = strings.ToLower(val)
	case "download_dir":
		if val == "" {
			return errors.New("download_dir cannot be empty")
		}
		c.DownloadDir = ExpandHome(val)
	case "port":
		p, err := strconv.Atoi(val)
		if err != nil || p < 0 || p > 65535 {
			return fmt.Errorf("port must be between 0 and 65535, got %q", val)
		}
		c.Port = p
	case "auto_accept":
		b, err := strconv.ParseBool(val)
		if err != nil {
			return fmt.Errorf("auto_accept must be true or false, got %q", val)
		}
		c.AutoAccept = b
	case "scan_timeout_seconds":
		s, err := strconv.Atoi(val)
		if err != nil || s < 1 || s > 300 {
			return fmt.Errorf("scan_timeout_seconds must be between 1 and 300, got %q", val)
		}
		c.ScanTimeoutSeconds = s
	case "qr_timeout_seconds":
		s, err := strconv.Atoi(val)
		if err != nil || s < 5 || s > 600 {
			return fmt.Errorf("qr_timeout_seconds must be between 5 and 600, got %q", val)
		}
		c.QRTimeoutSeconds = s
	case "save_received_text":
		b, err := strconv.ParseBool(val)
		if err != nil {
			return fmt.Errorf("save_received_text must be true or false, got %q", val)
		}
		c.SaveReceivedText = b
	case "beta_offline_transport":
		b, err := strconv.ParseBool(val)
		if err != nil {
			return fmt.Errorf("beta_offline_transport must be true or false, got %q", val)
		}
		c.BetaOfflineTransport = b
	case "verbose":
		b, err := strconv.ParseBool(val)
		if err != nil {
			return fmt.Errorf("verbose must be true or false, got %q", val)
		}
		c.Verbose = b
	default:
		return fmt.Errorf("unknown config key %q", key)
	}
	return c.Validate()
}

// Validate checks configuration values.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.DeviceName) == "" {
		return errors.New("device_name cannot be empty")
	}
	if _, err := protocol.ParseDeviceType(c.DeviceType); err != nil {
		return err
	}
	if strings.TrimSpace(c.DownloadDir) == "" {
		return errors.New("download_dir cannot be empty")
	}
	if c.Port < 0 || c.Port > 65535 {
		return fmt.Errorf("port %d out of range (0-65535)", c.Port)
	}
	if c.ScanTimeoutSeconds < 1 || c.ScanTimeoutSeconds > 300 {
		return fmt.Errorf("scan_timeout_seconds %d out of range (1-300)", c.ScanTimeoutSeconds)
	}
	if c.QRTimeoutSeconds < 5 || c.QRTimeoutSeconds > 600 {
		return fmt.Errorf("qr_timeout_seconds %d out of range (5-600)", c.QRTimeoutSeconds)
	}
	return nil
}

func (c *Config) normalize() {
	if strings.TrimSpace(c.DeviceName) == "" {
		c.DeviceName = defaultHostname()
	}
	if strings.TrimSpace(c.DeviceType) == "" {
		c.DeviceType = "laptop"
	} else {
		c.DeviceType = strings.ToLower(strings.TrimSpace(c.DeviceType))
	}
	if strings.TrimSpace(c.DownloadDir) == "" {
		c.DownloadDir = DefaultDownloadDir()
	} else {
		c.DownloadDir = ExpandHome(c.DownloadDir)
	}
	if c.ScanTimeoutSeconds == 0 {
		c.ScanTimeoutSeconds = 5
	}
	if c.QRTimeoutSeconds == 0 {
		c.QRTimeoutSeconds = 120
	}
}

// ExpandHome replaces a leading ~/ or ~\ with the current user's home directory.
func ExpandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		home, err := os.UserHomeDir()
		if err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func defaultHostname() string {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		return "QuickShare-CLI"
	}
	return strings.TrimSuffix(host, ".local")
}
