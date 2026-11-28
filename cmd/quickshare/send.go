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
	beta := fsFlags.Bool("beta", appCfg.BetaOfflineTransport, "[BETA] Enable BLE/BT discovery & Wi-Fi Direct/Hotspot upgrade")
	if err := fsFlags.Parse(args); err != nil {
		return err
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
			beta:       *beta,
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
		beta:       *beta,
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
			waitDur = 5 * time.Second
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
	conn, err := dialPeer(ctx, peer, cfg.beta)
	if err != nil {
		return err
	}
	defer conn.Close()

	var progressPrinted bool
	err = session.SendOutbound(ctx, conn, session.OutboundRequest{
		LocalEndpointID:  endpointID,
		LocalName:        cfg.localName,
		LocalDeviceType:  devType,
		Files:            cfg.files,
		Text:             cfg.text,
		TextIsURL:        cfg.textIsURL,
		QRPairing:        qrPairing,
		AllowWifiUpgrade: cfg.beta,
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

	fmt.Println("Found devices:")
	for i, p := range peers {
		name := p.Name
		if name == "" {
			name = "<hidden>"
		}
		fmt.Printf("  [%d] %-24s [%s] (%s, ID: %s, %s)\n", i+1, name, p.TransportLabel(), p.DeviceType, p.EndpointID, p.TargetSummary())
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

func dialPeer(ctx context.Context, p discovery.Peer, beta bool) (net.Conn, error) {
	addrs := p.Addrs()
	hasL2CAP := beta && p.BLEPSM > 0 && p.HasBLEAddr
	hasRFCOMM := beta && p.HasBTAddr
	if len(addrs) == 0 && !hasRFCOMM && !hasL2CAP {
		return nil, fmt.Errorf("peer %s has no reachable IP or Bluetooth address", p.Name)
	}
	dialer := &net.Dialer{Timeout: 8 * time.Second}
	var lastErr error
	for _, addr := range addrs {
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if hasRFCOMM {
		fmt.Printf("  [BETA] Connecting via Bluetooth RFCOMM (%s)...\n", bt.FormatMAC(p.BTAddr))
		conn, err := bt.DialRFCOMM(ctx, p.BTAddr, bt.NearbySharingUUIDBytes())
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if hasL2CAP {
		fmt.Printf("  [BETA] Connecting via BLE L2CAP (%s PSM %d)...\n", bt.FormatMAC(p.BLEAddr), p.BLEPSM)
		conn, err := bt.DialBLEL2CAP(ctx, p.BLEAddr, p.BLEAddrType, p.BLEPSM)
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("connect to %s (%v): %w", p.Name, addrs, lastErr)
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
