package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultDownloadDirIsQuickshareInHome(t *testing.T) {
	cfg := Default()
	if filepath.Base(cfg.DownloadDir) != "quickshare" {
		t.Fatalf("DownloadDir = %q, expected folder named 'quickshare'", cfg.DownloadDir)
	}
	if cfg.Port != 45333 {
		t.Fatalf("Port = %d, want 45333", cfg.Port)
	}
	if !cfg.BetaOfflineTransport {
		t.Fatalf("expected BetaOfflineTransport default to be true")
	}
}

func TestLoadOrCreateAndSet(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "quickshare", "config.json")

	cfg, gotPath, err := LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("LoadOrCreate: %v", err)
	}
	if gotPath != cfgPath {
		t.Fatalf("path = %q, want %q", gotPath, cfgPath)
	}

	if err := cfg.Set("auto_accept", "true"); err != nil {
		t.Fatalf("Set auto_accept: %v", err)
	}
	if err := cfg.Set("download_dir", "~/my-shares"); err != nil {
		t.Fatalf("Set download_dir: %v", err)
	}
	if err := cfg.Set("port", "50505"); err != nil {
		t.Fatalf("Set port: %v", err)
	}
	if err := Save(cfgPath, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}

	reloaded, _, err := LoadOrCreate(cfgPath)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !reloaded.AutoAccept || reloaded.Port != 50505 || !strings.HasSuffix(reloaded.DownloadDir, "my-shares") {
		t.Fatalf("unexpected reloaded config: %+v", reloaded)
	}

	if err := cfg.Set("port", "99999"); err == nil {
		t.Fatalf("expected error for invalid port")
	}
}

func TestLoadOrCreateInvalidReturnsDefaults(t *testing.T) {
	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"port": 99999, "device_name": "Broken"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, _, err := LoadOrCreate(cfgPath)
	if err == nil {
		t.Fatalf("expected validation error")
	}
	if cfg.Port != 45333 {
		t.Fatalf("expected default port 45333 on error, got %d", cfg.Port)
	}
}
