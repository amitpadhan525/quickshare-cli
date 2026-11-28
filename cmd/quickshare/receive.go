package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"

	"github.com/amitpadhan525/quickshare-cli/internal/discovery"
	"github.com/amitpadhan525/quickshare-cli/internal/pb/sharing"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	"github.com/amitpadhan525/quickshare-cli/internal/session"
)

const defaultReceivePort = 45333

func runReceive(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("receive", flag.ContinueOnError)
	name := fs.String("name", defaultDeviceName(), "Device name advertised to nearby senders")
	devTypeStr := fs.String("type", "laptop", "Device type (laptop, phone, tablet)")
	outDir := fs.String("dir", defaultDownloadsDir(), "Directory to save received files")
	port := fs.Int("port", -1, fmt.Sprintf("TCP port to listen on (default %d, 0 = automatic)", defaultReceivePort))
	autoAccept := fs.Bool("auto-accept", false, "Automatically accept incoming transfers without prompting")
	once := fs.Bool("once", false, "Exit after completing one transfer")
	verbose := fs.Bool("verbose", false, "Log incoming connection attempts")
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

	var ln net.Listener
	if *port < 0 {
		ln, err = net.Listen("tcp", fmt.Sprintf(":%d", defaultReceivePort))
		if err != nil {
			ln, err = net.Listen("tcp", ":0")
		}
	} else {
		ln, err = net.Listen("tcp", fmt.Sprintf(":%d", *port))
	}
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
	if isUFWActive() {
		fmt.Printf("  Firewall    : ufw is active! Allow incoming transfers with:\n")
		fmt.Printf("                sudo ufw allow %d/tcp\n", listenPort)
	}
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
			if *verbose {
				fmt.Printf("\n[%s] Incoming TCP connection from %s\n", endpointID, c.RemoteAddr())
			} else {
				fmt.Printf("\nIncoming connection from %s, negotiating...\n", c.RemoteAddr())
			}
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

func isUFWActive() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	out, err := exec.Command("systemctl", "is-active", "ufw").Output()
	if err == nil && strings.TrimSpace(string(out)) == "active" {
		return true
	}
	return false
}
