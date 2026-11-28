package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/amitpadhan525/quickshare-cli/internal/ble"
	"github.com/amitpadhan525/quickshare-cli/internal/bt"
	"github.com/amitpadhan525/quickshare-cli/internal/config"
	"github.com/amitpadhan525/quickshare-cli/internal/discovery"
	"github.com/amitpadhan525/quickshare-cli/internal/pb/sharing"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	"github.com/amitpadhan525/quickshare-cli/internal/session"
	"github.com/amitpadhan525/quickshare-cli/internal/tui"
)

func runReceive(ctx context.Context, args []string, appCfg config.Config) error {
	fs := flag.NewFlagSet("receive", flag.ContinueOnError)
	name := fs.String("name", appCfg.DeviceName, "Device name advertised to nearby senders")
	devTypeStr := fs.String("type", appCfg.DeviceType, "Device type (laptop, phone, tablet)")
	outDir := fs.String("dir", appCfg.DownloadDir, "Directory to save received files")
	port := fs.Int("port", appCfg.Port, "TCP port to listen on (0 = automatic)")
	autoAccept := fs.Bool("auto-accept", appCfg.AutoAccept, "Automatically accept incoming transfers without prompting")
	once := fs.Bool("once", false, "Exit after completing one transfer")
	beta := fs.Bool("beta", appCfg.BetaOfflineTransport, "[BETA] Enable Bluetooth RFCOMM + Wi-Fi upgrade receiver")
	verbose := fs.Bool("verbose", appCfg.Verbose, "Log incoming connection attempts")
	if err := fs.Parse(args); err != nil {
		return err
	}

	resolvedDir := config.ExpandHome(*outDir)
	devType, err := protocol.ParseDeviceType(*devTypeStr)
	if err != nil {
		return err
	}
	endpointID, err := protocol.GenerateEndpointID()
	if err != nil {
		return err
	}

	if err := os.MkdirAll(resolvedDir, 0o755); err != nil {
		return fmt.Errorf("prepare output dir: %w", err)
	}

	var ln net.Listener
	if *port == appCfg.Port && *port > 0 {
		ln, err = net.Listen("tcp", fmt.Sprintf(":%d", *port))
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

	connCh := make(chan net.Conn, 8)
	rxCtx, rxCancel := context.WithCancel(ctx)
	defer rxCancel()

	var slot0Store atomic.Value
	var blePSM uint16
	var stopBT, stopL2 func()
	var btErr, l2Err error
	if *beta {
		stopBT, btErr = bt.ListenRFCOMM(rxCtx, bt.NearbySharingUUID(), func(c net.Conn) {
			select {
			case connCh <- c:
			case <-rxCtx.Done():
				_ = c.Close()
			}
		})
		if stopBT != nil {
			defer stopBT()
		}
		adapterMAC, _ := ble.LocalAdapterMAC()
		blePSM, stopL2, l2Err = bt.ListenBLEL2CAP(rxCtx, adapterMAC, func() []byte {
			if v := slot0Store.Load(); v != nil {
				b, _ := v.([]byte)
				return b
			}
			return nil
		}, func(c net.Conn) {
			select {
			case connCh <- c:
			case <-rxCtx.Done():
				_ = c.Close()
			}
		})
		if stopL2 != nil {
			defer stopL2()
		}
	}

	adv, err := discovery.AdvertiseWithBLEPSM(endpointID, epInfo, listenPort, blePSM)
	if err != nil {
		return err
	}
	if s0 := adv.BLESlot0(); len(s0) > 0 {
		slot0Store.Store(s0)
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
	if bleActive, bleErr := adv.BLEReceiverStatus(); bleActive {
		fmt.Printf("  Bluetooth   : BLE 0xFEF3 receiver wake-up active\n")
	} else if bleErr != nil && *verbose {
		fmt.Printf("  Bluetooth   : inactive (%v)\n", bleErr)
	}
	fmt.Printf("  Output Dir  : %s\n", resolvedDir)
	if isUFWActive() {
		fmt.Printf("  Firewall    : ufw is active! Allow incoming transfers with:\n")
		fmt.Printf("                sudo ufw allow %d/tcp\n", listenPort)
	}
	fmt.Println("Waiting for incoming transfers (press Ctrl+C to stop)...")

	var promptMu sync.Mutex
	var activeWG sync.WaitGroup
	defer activeWG.Wait()

	if *beta {
		if btErr == nil && stopBT != nil {
			fmt.Printf("  Bluetooth   : [BETA] RFCOMM listener active\n")
		} else if btErr != nil && *verbose {
			fmt.Printf("  Bluetooth   : RFCOMM inactive (%v)\n", btErr)
		}
		if l2Err == nil && stopL2 != nil {
			fmt.Printf("  Bluetooth   : [BETA] BLE L2CAP listener active (PSM %d)\n", blePSM)
		} else if l2Err != nil && *verbose {
			fmt.Printf("  Bluetooth   : BLE L2CAP inactive (%v)\n", l2Err)
		}
	}

	go func() {
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			select {
			case connCh <- conn:
			case <-rxCtx.Done():
				_ = conn.Close()
				return
			}
		}
	}()

	handle := func(c net.Conn) {
		if *verbose {
			fmt.Printf("\n[%s] Incoming %s connection from %s\n", endpointID, c.RemoteAddr().Network(), c.RemoteAddr())
		} else {
			fmt.Printf("\nIncoming connection from %s (%s), negotiating...\n", c.RemoteAddr(), c.RemoteAddr().Network())
		}
		var progressPrinted bool
		err := session.HandleInbound(ctx, c, session.InboundCallbacks{
			OutputDir:        resolvedDir,
			LocalEndpointID:  endpointID,
			AllowWifiUpgrade: *beta,
			OnStatus: func(msg string) {
				if progressPrinted {
					fmt.Println()
					progressPrinted = false
				}
				fmt.Printf("  %s\n", msg)
			},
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
				senderHeader := fmt.Sprintf("From: %q (%s, ID: %s)  |  PIN: %s",
					offer.Remote.Name, offer.Remote.DeviceType, offer.Remote.EndpointID, offer.PinCode)
				var details []string
				if offer.IsText {
					details = append(details, fmt.Sprintf("Type: %s (%s)", offer.TextType, offer.TextTitle))
				} else {
					details = append(details, fmt.Sprintf("Files (%d) -> %s:", len(offer.Files), resolvedDir))
					for _, f := range offer.Files {
						details = append(details, fmt.Sprintf("  - %s (%s)", f.Name, humanBytes(f.Size)))
					}
				}
				return tui.ConfirmTransfer(consentCtx, senderHeader, details, func(p string) (string, error) {
					return promptLine(consentCtx, p)
				})
			},
			OnProgress: func(p session.TransferProgress) {
				progressPrinted = true
				printProgress(p)
			},
			OnText: func(title string, kind sharing.TextMetadata_Type, content string) {
				fmt.Printf("\nReceived %s (%s):\n%s\n", kind, title, content)
				if appCfg.SaveReceivedText {
					dest := session.UniqueDestPath(resolvedDir, fmt.Sprintf("quickshare-%s.txt", time.Now().Format("2006-01-02-150405")))
					if wErr := os.WriteFile(dest, []byte(content), 0o644); wErr == nil {
						fmt.Printf("  Saved text: %s\n", dest)
					} else {
						fmt.Fprintf(os.Stderr, "  Failed to save text: %v\n", wErr)
					}
				}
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

	for {
		select {
		case <-ctx.Done():
			return nil
		case conn := <-connCh:
			if *once {
				handle(conn)
				return nil
			}
			activeWG.Add(1)
			go func(c net.Conn) {
				defer activeWG.Done()
				handle(c)
			}(conn)
		}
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
