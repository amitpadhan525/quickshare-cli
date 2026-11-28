package main

import (
	"context"
	"flag"
	"fmt"
	"sync"
	"time"

	"github.com/amitpadhan525/quickshare-cli/internal/discovery"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
)

func runDiscover(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("discover", flag.ContinueOnError)
	timeout := fs.Duration("timeout", 5*time.Second, "How long to scan for devices")
	if err := fs.Parse(args); err != nil {
		return err
	}

	selfID, err := protocol.GenerateEndpointID()
	if err != nil {
		return err
	}

	scanCtx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	fmt.Printf("Scanning for Quick Share devices (%s)...\n", *timeout)

	var mu sync.Mutex
	seen := make(map[string]struct{})
	err = discovery.Browse(scanCtx, selfID, func(p discovery.Peer) {
		mu.Lock()
		defer mu.Unlock()
		if _, ok := seen[p.EndpointID]; ok {
			return
		}
		seen[p.EndpointID] = struct{}{}
		name := p.Name
		if name == "" {
			name = "<hidden>"
		}
		fmt.Printf("  %-24s  type=%-8s  id=%s  addrs=%v\n", name, p.DeviceType, p.EndpointID, p.Addrs())
	})
	if err != nil && ctx.Err() == nil {
		return err
	}
	if len(seen) == 0 {
		fmt.Println("No Quick Share devices found on the local network.")
	}
	return nil
}
