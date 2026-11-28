package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"sync"

	"github.com/amitpadhan525/quickshare-cli/internal/discovery"
	"github.com/amitpadhan525/quickshare-cli/internal/pb/sharing"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	"github.com/amitpadhan525/quickshare-cli/internal/session"
)

func runReceive(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("receive", flag.ContinueOnError)
	name := fs.String("name", defaultDeviceName(), "Device name advertised to nearby senders")
	devTypeStr := fs.String("type", "laptop", "Device type (laptop, phone, tablet)")
	outDir := fs.String("dir", defaultDownloadsDir(), "Directory to save received files")
	port := fs.Int("port", 0, "TCP port to listen on (0 = automatic)")
	autoAccept := fs.Bool("auto-accept", false, "Automatically accept incoming transfers without prompting")
	once := fs.Bool("once", false, "Exit after completing one transfer")
	if err := fs.Parse(args); err != nil {
		return err
	}

	devType, err := protocol.ParseDeviceType(*devTypeStr)
	if err != nil {
		return err
	}
	endpointID, err := protocol.GenerateEndpointID()
	if err != nil {
		return err
	}

	if err := os.MkdirAll(*outDir, 0o755); err != nil {
		return fmt.Errorf("prepare output dir: %w", err)
	}

	ln, err := net.Listen("tcp", fmt.Sprintf(":%d", *port))
	if err != nil {
		return fmt.Errorf("listen tcp: %w", err)
	}
	defer ln.Close()

	listenPort := ln.Addr().(*net.TCPAddr).Port
	epInfo := &protocol.EndpointInfo{
		Name:       *name,
		DeviceType: devType,
		Visible:    true,
	}
	adv, err := discovery.Advertise(endpointID, epInfo, listenPort)
	if err != nil {
		return err
	}
	defer adv.Close()

	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	fmt.Printf("Quick Share receiver active\n")
	fmt.Printf("  Device Name : %s (%s)\n", *name, devType)
	fmt.Printf("  Endpoint ID : %s\n", endpointID)
	fmt.Printf("  Listening   : TCP port %d (mDNS %s)\n", listenPort, protocol.ServiceType)
	fmt.Printf("  Output Dir  : %s\n", *outDir)
	fmt.Println("Waiting for incoming transfers (press Ctrl+C to stop)...")

	var promptMu sync.Mutex

	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("accept connection: %w", err)
		}

		handle := func(c net.Conn) {
			var progressPrinted bool
			err := session.HandleInbound(ctx, c, session.InboundCallbacks{
				OutputDir: *outDir,
				OnConsent: func(consentCtx context.Context, offer session.IncomingOffer) (bool, error) {
					promptMu.Lock()
					defer promptMu.Unlock()

					fmt.Printf("\nIncoming Quick Share from %q (%s, ID: %s)\n",
						offer.Remote.Name, offer.Remote.DeviceType, offer.Remote.EndpointID)
					fmt.Printf("  PIN Code: %s\n", offer.PinCode)
					if offer.IsText {
						fmt.Printf("  Type    : %s (%s)\n", offer.TextType, offer.TextTitle)
					} else {
						fmt.Printf("  Files (%d):\n", len(offer.Files))
						for _, f := range offer.Files {
							fmt.Printf("    - %s (%s)\n", f.Name, humanBytes(f.Size))
						}
					}
					if *autoAccept {
						fmt.Println("  Auto-accepting transfer...")
						return true, nil
					}
					return promptYesNo(consentCtx, "Accept transfer? [y/N]: ")
				},
				OnProgress: func(p session.TransferProgress) {
					progressPrinted = true
					printProgress(p)
				},
				OnText: func(title string, kind sharing.TextMetadata_Type, content string) {
					fmt.Printf("\nReceived %s (%s):\n%s\n", kind, title, content)
				},
				OnFileDone: func(item session.FileItem) {
					if progressPrinted {
						fmt.Println()
						progressPrinted = false
					}
					fmt.Printf("  Saved: %s (%s)\n", item.DestPath, humanBytes(item.Size))
				},
			})
			if progressPrinted {
				fmt.Println()
			}
			if err != nil {
				if ctx.Err() == nil {
					fmt.Fprintf(os.Stderr, "Transfer ended with error: %v\n", err)
				}
				return
			}
			fmt.Println("Transfer complete.")
		}

		if *once {
			handle(conn)
			return nil
		}
		go handle(conn)
	}
}
