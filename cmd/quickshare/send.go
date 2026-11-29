package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/amitpadhan525/quickshare-cli/internal/ble"
	"github.com/amitpadhan525/quickshare-cli/internal/bt"
	"github.com/amitpadhan525/quickshare-cli/internal/config"
	"github.com/amitpadhan525/quickshare-cli/internal/discovery"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	"github.com/amitpadhan525/quickshare-cli/internal/qr"
	"github.com/amitpadhan525/quickshare-cli/internal/session"
)

func runSend(ctx context.Context, args []string, appCfg config.Config) error {
	fsFlags := flag.NewFlagSet("send", flag.ContinueOnError)
	target := fsFlags.String("to", "", "Target device name substring or 4-char endpoint ID")
	name := fsFlags.String("name", appCfg.DeviceName, "Local device name shown to recipient")
	devTypeStr := fsFlags.String("type", appCfg.DeviceType, "Local device type (laptop, phone, tablet)")
	text := fsFlags.String("text", "", "Send a text snippet instead of files")
	urlFlag := fsFlags.String("url", "", "Send a URL instead of files")
	useQR := fsFlags.Bool("qr", false, "Display a Quick Share QR code for phone/tablet pairing")
	timeout := fsFlags.Duration("timeout", 0, "Discovery timeout (default from config)")
	bleFlag := fsFlags.Bool("ble", appCfg.BetaOfflineTransport, "Enable BlueZ BLE/BT discovery, handshake, and Wi-Fi upgrades")
	bleDebug := fsFlags.Bool("ble-debug", false, "Log raw BLE 0xFEF3/0xFE2C advertisement bytes and GATT reads")
	beta := fsFlags.Bool("beta", appCfg.BetaOfflineTransport, "[BETA] Enable BLE/BT discovery & Wi-Fi Direct/Hotspot upgrade")
	if err := fsFlags.Parse(args); err != nil {
		return err
	}
	useBLE := *bleFlag || *beta
	if *bleDebug {
		ble.SetDebugLogger(func(msg string) { fmt.Fprintf(os.Stderr, "  [BLE-DEBUG] %s\n", msg) })
		defer ble.SetDebugLogger(nil)
	}

	if *text != "" && *urlFlag != "" {
		return errors.New("specify only one of --text or --url")
	}
	payloadText := *text
	isURL := false
	if *urlFlag != "" {
		payloadText = *urlFlag
		isURL = true
	}

	defaultTimeout := time.Duration(appCfg.ScanTimeoutSeconds) * time.Second
	if *useQR {
		defaultTimeout = time.Duration(appCfg.QRTimeoutSeconds) * time.Second
	}
	effTimeout := *timeout
	if effTimeout <= 0 {
		effTimeout = defaultTimeout
	}

	var files []string
	if payloadText == "" {
		files, err := collectFiles(fsFlags.Args())
		if err != nil {
			return err
		}
		if len(files) == 0 {
			return errors.New("usage: quickshare send [flags] <file1> [file2 ...]")
		}
		return executeSend(ctx, sendConfig{
			target:     *target,
			localName:  *name,
			devTypeStr: *devTypeStr,
			files:      files,
			useQR:      *useQR,
			timeout:    effTimeout,
			port:       appCfg.Port,
			beta:       useBLE,
		})
	}

	if len(fsFlags.Args()) > 0 {
		return errors.New("cannot pass file arguments together with --text or --url")
	}
	return executeSend(ctx, sendConfig{
		target:     *target,
		localName:  *name,
		devTypeStr: *devTypeStr,
		files:      files,
		text:       payloadText,
		textIsURL:  isURL,
		useQR:      *useQR,
		timeout:    effTimeout,
		port:       appCfg.Port,
		beta:       useBLE,
	})
}

type sendConfig struct {
	target     string
	localName  string
	devTypeStr string
	files      []string
	text       string
	textIsURL  bool
	useQR      bool
	timeout    time.Duration
	port       int
	beta       bool
}

func executeSend(ctx context.Context, cfg sendConfig) error {
	if _, err := protocol.ParseDeviceType(cfg.devTypeStr); err != nil {
		return err
	}
	endpointID, err := protocol.GenerateEndpointID()
	if err != nil {
		return err
	}

	var qrPairing *qr.PairingSession
	if cfg.useQR {
		qrPairing, err = qr.NewPairingSession()
		if err != nil {
			return err
		}
		art, err := qr.RenderTerminal(qrPairing.URL)
		if err != nil {
			return err
		}
		fmt.Println("Scan this QR code on your Android phone/tablet:")
		fmt.Print(art)
		fmt.Printf("URL: %s\n\n", qrPairing.URL)
	}

	waitDur := cfg.timeout
	if waitDur <= 0 {
		if cfg.useQR {
			waitDur = 2 * time.Minute
		} else {
			waitDur = 3500 * time.Millisecond
		}
	}

	peer, err := findTargetPeer(ctx, endpointID, cfg.target, qrPairing, waitDur, cfg.beta)
	if err != nil {
		return err
	}

	fmt.Printf("Connecting to %q (%s, ID: %s, via %s)...\n", peer.Name, peer.DeviceType, peer.EndpointID, peer.TransportLabel())
	return sendToPeer(ctx, endpointID, cfg, peer, qrPairing)
}

func sendToPeer(ctx context.Context, endpointID string, cfg sendConfig, peer discovery.Peer, qrPairing *qr.PairingSession) error {
	devType, err := protocol.ParseDeviceType(cfg.devTypeStr)
	if err != nil {
		return err
	}
	if cfg.beta {
		if rel, aErr := bt.AcquireAutoAcceptAgent(); aErr == nil && rel != nil {
			defer rel()
		}
	}

	// If initial offline discovery missed BT MAC / PSM, enrich from BlueZ cache or brief BLE wake-up.
	if cfg.beta && len(peer.Addrs()) == 0 && !peer.HasBTAddr && !(peer.BLEPSM > 0 && peer.HasBLEAddr) {
		peer = resolveOfflinePeer(ctx, endpointID, peer, cfg.beta)
	}

	tr, err := dialPeerWithWakeup(ctx, endpointID, peer, cfg.beta)
	if err != nil {
		return err
	}
	defer tr.Close()

	var upgPort int
	var acceptUpgFn func(string) (<-chan session.Transport, func())
	if cfg.beta && session.IsLowBandwidthMedium(tr.Medium()) {
		var stopUpg func()
		upgPort, acceptUpgFn, stopUpg = startUpgradeListener(cfg.port)
		if stopUpg != nil {
			defer stopUpg()
		}
		if upgPort > 0 && isUFWActive() {
			fmt.Printf("  [BETA] Warning: ufw is active! If peer fails to join hotspot, run: sudo ufw allow %d/tcp\n", upgPort)
		}
	}

	var progressPrinted bool
	err = session.SendOutbound(ctx, tr, session.OutboundRequest{
		LocalEndpointID:   endpointID,
		LocalName:         cfg.localName,
		LocalDeviceType:   devType,
		RemoteEndpointID:  peer.EndpointID,
		Files:             cfg.files,
		Text:              cfg.text,
		TextIsURL:         cfg.textIsURL,
		QRPairing:         qrPairing,
		AllowWifiUpgrade:  cfg.beta,
		UpgradeListenPort: upgPort,
		AcceptUpgradeConn: acceptUpgFn,
		OnStatus: func(msg string) {
			if progressPrinted {
				fmt.Println()
				progressPrinted = false
			}
			fmt.Printf("  %s\n", msg)
		},
		OnPinReady: func(pin string) {
			fmt.Printf("PIN Code: %s — confirm on %q\n", pin, peer.Name)
		},
		OnAccepted: func() {
			fmt.Println("Accepted! Transferring...")
		},
		OnProgress: func(p session.TransferProgress) {
			progressPrinted = true
			printProgress(p)
		},
	})
	if progressPrinted {
		fmt.Println()
	}
	if err != nil {
		return err
	}
	fmt.Println("Transfer complete.")
	return nil
}

func findTargetPeer(ctx context.Context, selfID, target string, qrPairing *qr.PairingSession, waitDur time.Duration, beta bool) (discovery.Peer, error) {
	scanCtx, cancel := context.WithTimeout(ctx, waitDur)
	defer cancel()

	if qrPairing != nil {
		fmt.Println("Waiting for QR-paired device to appear on LAN...")
		var matched discovery.Peer
		var once sync.Once
		browseErr := discovery.BrowseAll(scanCtx, selfID, beta, func(p discovery.Peer) {
			if ok, decName := qrPairing.MatchEndpoint(p.QRCodeData, p.Name); ok {
				if decName != "" {
					p.Name = decName
				}
				once.Do(func() {
					matched = p
					cancel()
				})
			}
		})
		if matched.EndpointID != "" {
			return matched, nil
		}
		if ctx.Err() != nil {
			return discovery.Peer{}, ctx.Err()
		}
		if browseErr != nil {
			return discovery.Peer{}, browseErr
		}
		return discovery.Peer{}, errors.New("timed out waiting for QR-paired device on LAN")
	}

	if target != "" {
		fmt.Printf("Scanning for Quick Share target %q (up to %s)...\n", target, waitDur)
		var matched discovery.Peer
		var once sync.Once
		browseErr := discovery.BrowseAll(scanCtx, selfID, beta, func(p discovery.Peer) {
			if peerMatches(p, target) {
				once.Do(func() {
					matched = p
					cancel()
				})
			}
		})
		if matched.EndpointID != "" {
			return matched, nil
		}
		if ctx.Err() != nil {
			return discovery.Peer{}, ctx.Err()
		}
		if browseErr != nil {
			return discovery.Peer{}, browseErr
		}
		return discovery.Peer{}, fmt.Errorf("no Quick Share device matching %q found", target)
	}

	fmt.Printf("Scanning for nearby Quick Share devices (%s)...\n", waitDur)
	peers, err := discovery.DiscoverAll(scanCtx, selfID, beta)
	if err != nil && ctx.Err() == nil {
		return discovery.Peer{}, err
	}
	if len(peers) == 0 {
		return discovery.Peer{}, errors.New("no Quick Share devices found (set target to Everyone on the same Wi-Fi network, or enable Bluetooth/use --qr)")
	}

	// Show Wi-Fi and freshly observed (Live) BLE peers ahead of stale/cached entries.
	for i := 0; i < len(peers); i++ {
		for j := i + 1; j < len(peers); j++ {
			score := func(p discovery.Peer) int {
				s := 0
				if p.ViaWiFi {
					s += 2
				}
				if p.Live {
					s++
				}
				return s
			}
			if score(peers[j]) > score(peers[i]) {
				peers[i], peers[j] = peers[j], peers[i]
			}
		}
	}

	fmt.Println("Found devices:")
	for i, p := range peers {
		name := p.Name
		if name == "" {
			name = "<hidden>"
		}
		liveTag := ""
		if p.Live && !p.ViaWiFi {
			liveTag = " live"
		}
		fmt.Printf("  [%d] %-24s [%s%s] (%s, ID: %s, %s)\n", i+1, name, p.TransportLabel(), liveTag, p.DeviceType, p.EndpointID, p.TargetSummary())
	}
	if len(peers) == 1 {
		ok, err := promptYesNo(ctx, fmt.Sprintf("Send to %q? [y/N]: ", peers[0].Name))
		if err != nil {
			return discovery.Peer{}, err
		}
		if !ok {
			return discovery.Peer{}, errors.New("canceled")
		}
		return peers[0], nil
	}

	line, err := promptLine(ctx, fmt.Sprintf("Select device [1-%d]: ", len(peers)))
	if err != nil {
		return discovery.Peer{}, err
	}
	idx, err := strconv.Atoi(line)
	if err != nil || idx < 1 || idx > len(peers) {
		return discovery.Peer{}, errors.New("invalid device selection")
	}
	return peers[idx-1], nil
}

func peerMatches(p discovery.Peer, target string) bool {
	t := strings.ToLower(strings.TrimSpace(target))
	if strings.EqualFold(p.EndpointID, t) {
		return true
	}
	return p.Name != "" && strings.Contains(strings.ToLower(p.Name), t)
}

func dialPeerWithWakeup(ctx context.Context, selfID string, p discovery.Peer, beta bool) (session.Transport, error) {
	if beta && len(p.Addrs()) == 0 {
		fastCtx, stopFast := context.WithCancel(ctx)
		defer stopFast()
		_, _ = ble.StartFastInit(fastCtx)

		tr, err := dialPeer(ctx, p, beta)
		if err == nil || ctx.Err() != nil {
			return tr, err
		}
		// Refresh BLE address/PSM in case the phone rotated its RPA or just woke up.
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(600 * time.Millisecond):
		}
		refreshed := resolveOfflinePeer(ctx, selfID, p, beta)
		return dialPeer(ctx, refreshed, beta)
	}
	return dialPeer(ctx, p, beta)
}

func resolveOfflinePeer(ctx context.Context, selfID string, p discovery.Peer, beta bool) discovery.Peer {
	fastCtx, stopFast := context.WithCancel(ctx)
	defer stopFast()
	_, _ = ble.StartFastInit(fastCtx)

	if p.Name != "" {
		normTarget := normalizeDeviceName(p.Name)
		for _, dev := range bt.LookupCachedBTDevices() {
			if dev.Name != "" && normalizeDeviceName(dev.Name) == normTarget {
				p.BTAddr = dev.Addr
				p.HasBTAddr = true
				p.BTAddrExplicit = true
				return p
			}
		}
	}

	rescanCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_ = discovery.BrowseAll(rescanCtx, selfID, beta, func(cand discovery.Peer) {
		if (p.EndpointID != "" && strings.EqualFold(cand.EndpointID, p.EndpointID)) ||
			(p.Name != "" && strings.EqualFold(cand.Name, p.Name)) {
			if len(cand.Addrs()) > 0 || cand.HasBTAddr || (cand.BLEPSM > 0 && cand.HasBLEAddr) {
				p = cand
				cancel()
			}
		}
	})
	return p
}

func normalizeDeviceName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func dialPeer(ctx context.Context, p discovery.Peer, beta bool) (session.Transport, error) {
	addrs := p.Addrs()
	hasL2CAP := beta && p.BLEPSM > 0 && p.HasBLEAddr
	hasRFCOMM := beta && p.HasBTAddr
	if len(addrs) == 0 && !hasRFCOMM && !hasL2CAP {
		return nil, fmt.Errorf("peer %s has no reachable IP or Bluetooth address", p.Name)
	}
	var lastErr error
	if len(addrs) > 0 {
		if conn, err := dialTCPConcurrent(ctx, addrs, 3*time.Second); err == nil {
			return session.NewNetConnTransport(conn, session.MediumWifiLAN), nil
		} else {
			lastErr = err
		}
	}
	if hasL2CAP && hasRFCOMM {
		if !p.BTAddrExplicit {
			// Skip Classic RFCOMM when BT MAC was not explicitly advertised to avoid OS pairing popups.
			fmt.Printf("  [BETA] Connecting via BLE L2CAP (%s PSM %d)...\n", bt.FormatMAC(p.BLEAddr), p.BLEPSM)
			if conn, err := bt.DialBLEL2CAP(ctx, p.BLEAddr, p.BLEAddrType, p.BLEPSM); err == nil {
				return session.NewNetConnTransport(conn, session.MediumBLEL2CAP), nil
			} else {
				lastErr = err
			}
		} else {
			fmt.Printf("  [BETA] Connecting via Bluetooth (RFCOMM %s / BLE L2CAP #%d)...\n", bt.FormatMAC(p.BTAddr), p.BLEPSM)
			if tr, err := raceBluetoothDial(ctx, p); err == nil {
				return tr, nil
			} else {
				lastErr = err
			}
		}
		return nil, fmt.Errorf("connect to %s (%v): %w", p.Name, addrs, lastErr)
	}
	if hasRFCOMM {
		fmt.Printf("  [BETA] Connecting via Bluetooth RFCOMM (%s)...\n", bt.FormatMAC(p.BTAddr))
		conn, err := bt.DialRFCOMM(ctx, p.BTAddr, bt.NearbySharingUUIDBytes())
		if err == nil {
			return session.NewNetConnTransport(conn, session.MediumBluetoothRFCOMM), nil
		}
		lastErr = err
	}
	if hasL2CAP {
		fmt.Printf("  [BETA] Connecting via BLE L2CAP (%s PSM %d)...\n", bt.FormatMAC(p.BLEAddr), p.BLEPSM)
		conn, err := bt.DialBLEL2CAP(ctx, p.BLEAddr, p.BLEAddrType, p.BLEPSM)
		if err == nil {
			return session.NewNetConnTransport(conn, session.MediumBLEL2CAP), nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("connect to %s (%v): %w", p.Name, addrs, lastErr)
}

func dialTCPConcurrent(ctx context.Context, addrs []string, timeout time.Duration) (net.Conn, error) {
	if len(addrs) == 1 {
		return (&net.Dialer{Timeout: timeout}).DialContext(ctx, "tcp", addrs[0])
	}
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	type dialRes struct {
		conn net.Conn
		err  error
	}
	ch := make(chan dialRes, len(addrs))
	for _, a := range addrs {
		go func(addr string) {
			c, err := (&net.Dialer{Timeout: timeout}).DialContext(dialCtx, "tcp", addr)
			ch <- dialRes{conn: c, err: err}
		}(a)
	}
	var lastErr error
	for received := 0; received < len(addrs); {
		r := <-ch
		received++
		if r.err == nil {
			cancel()
			if rem := len(addrs) - received; rem > 0 {
				go func() {
					for i := 0; i < rem; i++ {
						if extra := <-ch; extra.conn != nil {
							_ = extra.conn.Close()
						}
					}
				}()
			}
			return r.conn, nil
		}
		lastErr = r.err
	}
	return nil, lastErr
}

func raceBluetoothDial(ctx context.Context, p discovery.Peer) (session.Transport, error) {
	raceCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	type dialRes struct {
		tr  session.Transport
		err error
	}
	ch := make(chan dialRes, 2)
	go func() {
		c, err := bt.DialRFCOMMOnce(raceCtx, p.BTAddr, bt.NearbySharingUUIDBytes())
		ch <- dialRes{tr: session.NewNetConnTransport(c, session.MediumBluetoothRFCOMM), err: err}
	}()
	// Stagger BLE L2CAP by 1.2s so fast Classic RFCOMM wins cleanly while stalled paging triggers L2CAP immediately.
	l2Started := false
	timer := time.NewTimer(1200 * time.Millisecond)
	defer timer.Stop()

	var lastErr error
	remaining := 2
	for remaining > 0 {
		if !l2Started {
			select {
			case r := <-ch:
				if r.err == nil {
					cancel()
					return r.tr, nil
				}
				lastErr = r.err
				remaining--
				timer.Stop()
				l2Started = true
				go func() {
					c, err := bt.DialBLEL2CAP(raceCtx, p.BLEAddr, p.BLEAddrType, p.BLEPSM)
					ch <- dialRes{tr: session.NewNetConnTransport(c, session.MediumBLEL2CAP), err: err}
				}()
			case <-timer.C:
				l2Started = true
				go func() {
					c, err := bt.DialBLEL2CAP(raceCtx, p.BLEAddr, p.BLEAddrType, p.BLEPSM)
					ch <- dialRes{tr: session.NewNetConnTransport(c, session.MediumBLEL2CAP), err: err}
				}()
			}
		} else {
			r := <-ch
			remaining--
			if r.err == nil {
				cancel()
				go func(left int) {
					for range left {
						if extra := <-ch; extra.tr != nil {
							_ = extra.tr.Close()
						}
					}
				}(remaining)
				return r.tr, nil
			}
			lastErr = r.err
		}
	}
	return nil, lastErr
}

func collectFiles(inputs []string) ([]string, error) {
	var out []string
	seen := make(map[string]struct{})
	addUnique := func(path string) {
		abs, err := filepath.Abs(path)
		key := path
		if err == nil {
			key = abs
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		out = append(out, path)
	}

	for _, p := range inputs {
		st, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", p, err)
		}
		if !st.IsDir() {
			if !st.Mode().IsRegular() {
				return nil, fmt.Errorf("%s is not a regular file", p)
			}
			addUnique(p)
			continue
		}
		err = filepath.WalkDir(p, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			if d.Type().IsRegular() {
				addUnique(path)
				return nil
			}
			if d.Type()&fs.ModeSymlink != 0 {
				if targetSt, sErr := os.Stat(path); sErr == nil && targetSt.Mode().IsRegular() {
					addUnique(path)
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}
