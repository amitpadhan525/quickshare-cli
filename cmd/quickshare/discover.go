package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/amitpadhan525/quickshare-cli/internal/ble"
	"github.com/amitpadhan525/quickshare-cli/internal/config"
	"github.com/amitpadhan525/quickshare-cli/internal/discovery"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
)

func runDiscover(ctx context.Context, args []string, appCfg config.Config) error {
	fs := flag.NewFlagSet("discover", flag.ContinueOnError)
	defaultDur := time.Duration(appCfg.ScanTimeoutSeconds) * time.Second
	timeout := fs.Duration("timeout", defaultDur, "How long to scan for devices")
	bleFlag := fs.Bool("ble", appCfg.BetaOfflineTransport, "Scan BLE 0xFEF3 advertisements in addition to mDNS")
	bleDebug := fs.Bool("ble-debug", false, "Log raw BLE 0xFEF3/0xFE2C advertisement bytes and GATT reads")
	beta := fs.Bool("beta", appCfg.BetaOfflineTransport, "[BETA] Alias for --ble")
	if err := fs.Parse(args); err != nil {
		return err
	}
	useBLE := *bleFlag || *beta
	if *bleDebug {
		ble.SetDebugLogger(func(msg string) { fmt.Fprintf(os.Stderr, "  [BLE-DEBUG] %s\n", msg) })
		defer ble.SetDebugLogger(nil)
	}

	selfID, err := protocol.GenerateEndpointID()
	if err != nil {
		return err
	}

	scanCtx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	if useBLE {
		fmt.Printf("Scanning for Quick Share devices (%s, Wi-Fi + BLE)...\n", *timeout)
	} else {
		fmt.Printf("Scanning for Quick Share devices (%s)...\n", *timeout)
	}

	var mu sync.Mutex
	seen := make(map[string]discovery.Peer)
	err = discovery.BrowseAll(scanCtx, selfID, useBLE, func(p discovery.Peer) {
		mu.Lock()
		defer mu.Unlock()
		if existing, ok := seen[p.EndpointID]; ok {
			merged := existing.Merge(p)
			seen[p.EndpointID] = merged
			if existing.ViaWiFi == merged.ViaWiFi && existing.ViaBLE == merged.ViaBLE {
				return
			}
			p = merged
		} else {
			seen[p.EndpointID] = p
		}
		name := p.Name
		if name == "" {
			name = "<hidden>"
		}
		fmt.Printf("  %-24s  [%-9s]  type=%-8s  id=%s  addr=%s\n", name, p.TransportLabel(), p.DeviceType, p.EndpointID, p.TargetSummary())
	})
	if err != nil && ctx.Err() == nil {
		return err
	}
	if len(seen) == 0 {
		fmt.Println("No Quick Share devices found on the local network.")
		fmt.Println("Tips:")
		fmt.Println("  - Ensure Quick Share visibility is set to \"Everyone\" on the target device.")
		fmt.Println("  - Note: Android phones hosting a Wi-Fi hotspot often do not advertise mDNS on the hotspot interface; connect both devices to the same Wi-Fi router or use \"quickshare send --qr\".")
	}
	return nil
}
