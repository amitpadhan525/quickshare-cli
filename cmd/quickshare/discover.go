package main

import (
	"context"
	"flag"
	"fmt"
	"sync"
	"time"

	"github.com/amitpadhan525/quickshare-cli/internal/bt"
	"github.com/amitpadhan525/quickshare-cli/internal/config"
	"github.com/amitpadhan525/quickshare-cli/internal/discovery"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
)

func runDiscover(ctx context.Context, args []string, appCfg config.Config) error {
	fs := flag.NewFlagSet("discover", flag.ContinueOnError)
	defaultDur := time.Duration(appCfg.ScanTimeoutSeconds) * time.Second
	timeout := fs.Duration("timeout", defaultDur, "How long to scan for devices")
	beta := fs.Bool("beta", appCfg.BetaOfflineTransport, "[BETA] Also scan BLE 0xFEF3 advertisements")
	if err := fs.Parse(args); err != nil {
		return err
	}

	selfID, err := protocol.GenerateEndpointID()
	if err != nil {
		return err
	}

	scanCtx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	if *beta {
		fmt.Printf("Scanning for Quick Share devices (%s, Wi-Fi + BLE [BETA])...\n", *timeout)
	} else {
		fmt.Printf("Scanning for Quick Share devices (%s)...\n", *timeout)
	}

	var mu sync.Mutex
	seen := make(map[string]discovery.Peer)
	err = discovery.BrowseAll(scanCtx, selfID, *beta, func(p discovery.Peer) {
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
		targetInfo := fmt.Sprintf("%v", p.Addrs())
		if len(p.Addrs()) == 0 && p.HasBTAddr {
			targetInfo = "BT " + bt.FormatMAC(p.BTAddr)
		}
		fmt.Printf("  %-24s  [%-9s]  type=%-8s  id=%s  addr=%s\n", name, p.TransportLabel(), p.DeviceType, p.EndpointID, targetInfo)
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
