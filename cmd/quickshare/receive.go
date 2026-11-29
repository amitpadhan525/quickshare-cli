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
	"time"

	"github.com/amitpadhan525/quickshare-cli/internal/ble"
	"github.com/amitpadhan525/quickshare-cli/internal/bt"
	"github.com/amitpadhan525/quickshare-cli/internal/config"
	"github.com/amitpadhan525/quickshare-cli/internal/discovery"
	"github.com/amitpadhan525/quickshare-cli/internal/pb/connections"
	"github.com/amitpadhan525/quickshare-cli/internal/pb/sharing"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	"github.com/amitpadhan525/quickshare-cli/internal/session"
	"github.com/amitpadhan525/quickshare-cli/internal/tui"
	"google.golang.org/protobuf/proto"
)

func runReceive(ctx context.Context, args []string, appCfg config.Config) error {
	fs := flag.NewFlagSet("receive", flag.ContinueOnError)
	name := fs.String("name", appCfg.DeviceName, "Device name advertised to nearby senders")
	devTypeStr := fs.String("type", appCfg.DeviceType, "Device type (laptop, phone, tablet)")
	outDir := fs.String("dir", appCfg.DownloadDir, "Directory to save received files")
	port := fs.Int("port", appCfg.Port, "TCP port to listen on (0 = automatic)")
	autoAccept := fs.Bool("auto-accept", appCfg.AutoAccept, "Automatically accept incoming transfers without prompting")
	once := fs.Bool("once", false, "Exit after completing one transfer")
	bleFlag := fs.Bool("ble", appCfg.BetaOfflineTransport, "Enable BlueZ BLE/BT offline discovery, handshake, and Wi-Fi upgrades")
	bleDebug := fs.Bool("ble-debug", false, "Log raw BLE 0xFEF3/0xFE2C advertisement bytes and GATT reads")
	beta := fs.Bool("beta", appCfg.BetaOfflineTransport, "[BETA] Enable Bluetooth/BLE + Wi-Fi upgrade receiver")
	verbose := fs.Bool("verbose", appCfg.Verbose, "Log incoming connection attempts")
	if err := fs.Parse(args); err != nil {
		return err
	}
	useBLE := *bleFlag || *beta
	if *bleDebug {
		ble.SetDebugLogger(func(msg string) { fmt.Fprintf(os.Stderr, "  [BLE-DEBUG] %s\n", msg) })
		defer ble.SetDebugLogger(nil)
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

	connCh := make(chan session.Transport, 8)
	rxCtx, rxCancel := context.WithCancel(ctx)
	defer rxCancel()

	var advMu sync.RWMutex
	var advSlot0 []byte
	var blePSM uint16
	var stopL2CAP, stopBT func()
	var l2capErr, btErr error
	pushTransport := func(tr session.Transport) {
		select {
		case connCh <- tr:
		case <-rxCtx.Done():
			_ = tr.Close()
		}
	}
	if useBLE {
		blePSM, stopL2CAP, l2capErr = bt.ListenBLEL2CAP(rxCtx, [6]byte{}, func() []byte {
			advMu.RLock()
			defer advMu.RUnlock()
			return advSlot0
		}, func(c net.Conn) {
			pushTransport(session.NewNetConnTransport(c, session.MediumBLEL2CAP))
		})
		if stopL2CAP != nil {
			defer stopL2CAP()
		}
		stopBT, btErr = bt.ListenRFCOMM(rxCtx, bt.NearbySharingUUID(), func(c net.Conn) {
			pushTransport(session.NewNetConnTransport(c, session.MediumBluetoothRFCOMM))
		})
		if stopBT != nil {
			defer stopBT()
		}
	}

	// Keep IncludeBTMAC=false so Android uses pairing-free BLE Weave / BLE L2CAP
	// instead of popping up a Bluetooth classic pairing request on Linux.
	bleOpts := ble.ReceiverAdvOptions{
		PSM:          blePSM,
		IncludeBTMAC: false,
	}
	if useBLE {
		bleOpts.OnWeaveConn = func(c net.Conn) {
			pushTransport(session.NewNetConnTransport(c, session.MediumBLEWeave))
		}
	}
	adv, err := discovery.AdvertiseWithOptions(endpointID, epInfo, listenPort, bleOpts)
	if err != nil {
		return err
	}
	defer adv.Close()

	advMu.Lock()
	advSlot0 = adv.BLESlot0()
	advMu.Unlock()

	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	fmt.Printf("Quick Share receiver active\n")
	fmt.Printf("  Device Name : %s (%s)\n", *name, devType)
	fmt.Printf("  Endpoint ID : %s\n", endpointID)
	fmt.Printf("  Listening   : TCP port %d (mDNS %s)\n", listenPort, protocol.ServiceType)
	if bleActive, bleErr := adv.BLEReceiverStatus(); bleActive {
		if useBLE {
			fmt.Printf("  Bluetooth   : BLE 0xFEF3 + GATT Weave receiver active\n")
		} else {
			fmt.Printf("  Bluetooth   : BLE 0xFEF3 receiver wake-up active\n")
		}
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

	if useBLE {
		if l2capErr == nil && blePSM > 0 {
			fmt.Printf("  Bluetooth   : [BETA] BLE L2CAP listener active on PSM #%d\n", blePSM)
		} else if l2capErr != nil && *verbose {
			fmt.Printf("  Bluetooth   : BLE L2CAP inactive (%v)\n", l2capErr)
		}
		if btErr == nil && stopBT != nil {
			fmt.Printf("  Bluetooth   : [BETA] RFCOMM fallback listener active\n")
		} else if btErr != nil && *verbose {
			fmt.Printf("  Bluetooth   : RFCOMM inactive (%v)\n", btErr)
		}
	}

	upgReg := newUpgradeRegistry()
	acceptUpgradeConn := upgReg.acceptUpgradeConn

	go func() {
		for {
			conn, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go func(c net.Conn) {
				_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
				rawFrame, rErr := protocol.ReadFrame(c)
				_ = c.SetReadDeadline(time.Time{})
				if rErr != nil {
					_ = c.Close()
					return
				}
				if upgReg.routeClientIntroduction(c, rawFrame) {
					return
				}
				wrapped := session.NewPrefixedTransport(session.NewNetConnTransport(c, session.MediumWifiLAN), rawFrame)
				select {
				case connCh <- wrapped:
				case <-rxCtx.Done():
					_ = wrapped.Close()
				}
			}(conn)
		}
	}()

	handle := func(tr session.Transport) {
		netKind := "tcp"
		if session.IsLowBandwidthMedium(tr.Medium()) {
			netKind = "bluetooth"
		}
		if *verbose {
			fmt.Printf("\n[%s] Incoming %s connection from %s\n", endpointID, netKind, tr.RemoteLabel())
		} else {
			fmt.Printf("\nIncoming connection from %s (%s), negotiating...\n", tr.RemoteLabel(), netKind)
		}
		var progressPrinted bool
		err := session.HandleInbound(ctx, tr, session.InboundCallbacks{
			OutputDir:         resolvedDir,
			LocalEndpointID:   endpointID,
			AllowWifiUpgrade:  useBLE,
			UpgradeListenPort: listenPort,
			AcceptUpgradeConn: acceptUpgradeConn,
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
			go func(tr session.Transport) {
				defer activeWG.Done()
				handle(tr)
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

type upgradeRegistry struct {
	mu      sync.Mutex
	waiters map[string]chan session.Transport
}

func newUpgradeRegistry() *upgradeRegistry {
	return &upgradeRegistry{waiters: make(map[string]chan session.Transport)}
}

func (r *upgradeRegistry) acceptUpgradeConn(remoteID string) (<-chan session.Transport, func()) {
	ch := make(chan session.Transport, 1)
	r.mu.Lock()
	r.waiters[remoteID] = ch
	r.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			r.mu.Lock()
			if cur := r.waiters[remoteID]; cur == ch {
				delete(r.waiters, remoteID)
			}
			r.mu.Unlock()
			close(ch)
		})
	}
}

func (r *upgradeRegistry) routeClientIntroduction(c net.Conn, rawFrame []byte) bool {
	var frame connections.OfflineFrame
	if proto.Unmarshal(rawFrame, &frame) != nil ||
		frame.GetV1().GetType() != connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION ||
		frame.GetV1().GetBandwidthUpgradeNegotiation().GetEventType() != connections.BandwidthUpgradeNegotiationFrame_CLIENT_INTRODUCTION {
		return false
	}
	remoteID := frame.GetV1().GetBandwidthUpgradeNegotiation().GetClientIntroduction().GetEndpointId()

	r.mu.Lock()
	ch := r.waiters[remoteID]
	matchKey := remoteID
	if ch == nil && len(r.waiters) == 1 {
		for k, v := range r.waiters {
			ch = v
			matchKey = k
			break
		}
	}
	r.mu.Unlock()
	if ch == nil {
		_ = c.Close()
		return true
	}
	ackBytes, mErr := session.NewClientIntroductionAckBytes()
	if mErr != nil || protocol.WriteFrame(c, ackBytes) != nil {
		_ = c.Close()
		return true
	}
	tr := session.NewNetConnTransport(c, session.MediumWifiLAN)
	r.mu.Lock()
	if cur := r.waiters[matchKey]; cur == ch {
		select {
		case ch <- tr:
			c = nil
		default:
		}
	}
	r.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
	return true
}

// startUpgradeListener binds preferredPort (or ephemeral :0) and routes incoming
// Nearby CLIENT_INTRODUCTION TCP connections for outbound BWU role switches.
func startUpgradeListener(preferredPort int) (int, func(string) (<-chan session.Transport, func()), func()) {
	var ln net.Listener
	var err error
	if preferredPort > 0 {
		ln, err = net.Listen("tcp", fmt.Sprintf(":%d", preferredPort))
	}
	if ln == nil || err != nil {
		ln, err = net.Listen("tcp", ":0")
	}
	if err != nil {
		return 0, nil, func() {}
	}
	port := ln.Addr().(*net.TCPAddr).Port
	reg := newUpgradeRegistry()

	go func() {
		for {
			c, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go func(conn net.Conn) {
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				rawFrame, rErr := protocol.ReadFrame(conn)
				_ = conn.SetReadDeadline(time.Time{})
				if rErr != nil {
					_ = conn.Close()
					return
				}
				if !reg.routeClientIntroduction(conn, rawFrame) {
					_ = conn.Close()
				}
			}(c)
		}
	}()

	return port, reg.acceptUpgradeConn, func() { _ = ln.Close() }
}
