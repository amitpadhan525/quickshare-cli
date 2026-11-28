package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/amitpadhan525/quickshare-cli/internal/config"
	"github.com/amitpadhan525/quickshare-cli/internal/discovery"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
)

func runInteractive(ctx context.Context, appCfg *config.Config, cfgPath string) error {
	for {
		fmt.Println("Quick Share CLI")
		fmt.Println("  1. Send")
		fmt.Println("  2. Receive")
		fmt.Println("  3. Settings")
		fmt.Println("  0. Exit")

		choice, err := promptLine(ctx, "Select option: ")
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}

		switch strings.TrimSpace(choice) {
		case "1":
			done, err := interactiveSendFlow(ctx, *appCfg)
			if err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
					return nil
				}
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			}
			if done {
				return nil
			}
		case "2":
			done, err := interactiveReceiveFlow(ctx, *appCfg)
			if err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
					return nil
				}
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			}
			if done {
				return nil
			}
		case "3":
			if err := interactiveSettingsFlow(ctx, appCfg, cfgPath); err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
					return nil
				}
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			}
		case "0", "q", "exit":
			return nil
		default:
			fmt.Println("Invalid option. Choose 1, 2, 3, or 0.")
		}
		fmt.Println()
	}
}

func interactiveSendFlow(ctx context.Context, appCfg config.Config) (bool, error) {
	for {
		endpointID, err := protocol.GenerateEndpointID()
		if err != nil {
			return false, err
		}

		peer, qrMode, exitNow, err := pickSendTarget(ctx, endpointID, time.Duration(appCfg.ScanTimeoutSeconds)*time.Second)
		if err != nil || exitNow {
			return exitNow, err
		}

		cfg, backToScan, exitNow, err := promptSendPayload(ctx, appCfg, qrMode)
		if err != nil || exitNow {
			return exitNow, err
		}
		if backToScan {
			continue
		}

		if qrMode {
			if err := executeSend(ctx, cfg); err != nil {
				fmt.Fprintf(os.Stderr, "Transfer failed: %v\n", err)
			}
		} else {
			fmt.Printf("Connecting to %q (%s, ID: %s)...\n", peer.Name, peer.DeviceType, peer.EndpointID)
			if err := sendToPeer(ctx, endpointID, cfg, peer, nil); err != nil {
				fmt.Fprintf(os.Stderr, "Transfer failed: %v\n", err)
			}
		}

		fmt.Println("\n  1. Send another")
		fmt.Println("  2. Main menu")
		fmt.Println("  0. Exit")
		next, err := promptLine(ctx, "Select option: ")
		if err != nil {
			return false, err
		}
		switch strings.TrimSpace(next) {
		case "1":
			continue
		case "2":
			return false, nil
		default:
			return true, nil
		}
	}
}

func pickSendTarget(ctx context.Context, endpointID string, scanDur time.Duration) (peer discovery.Peer, qrMode bool, exitNow bool, err error) {
	if scanDur <= 0 {
		scanDur = 5 * time.Second
	}
	for {
		fmt.Printf("\nScanning for nearby Quick Share devices (%s)...\n", scanDur)
		scanCtx, cancel := context.WithTimeout(ctx, scanDur)
		peers, scanErr := discovery.Discover(scanCtx, endpointID)
		cancel()
		if scanErr != nil && ctx.Err() == nil {
			return discovery.Peer{}, false, false, scanErr
		}

		p, qr, action, sErr := selectDeviceFromList(ctx, peers)
		if sErr != nil {
			return discovery.Peer{}, false, false, sErr
		}
		switch action {
		case "rescan":
			continue
		case "qr":
			return discovery.Peer{}, true, false, nil
		case "exit":
			return discovery.Peer{}, false, true, nil
		case "selected":
			return p, qr, false, nil
		}
	}
}

func selectDeviceFromList(ctx context.Context, peers []discovery.Peer) (peer discovery.Peer, qrMode bool, action string, err error) {
	for {
		if len(peers) == 0 {
			fmt.Println("No Quick Share devices found on the local network.")
			fmt.Println("  [r] Scan again")
			fmt.Println("  [q] Pair with QR code (for Android)")
			fmt.Println("  [0] Exit")
			ans, pErr := promptLine(ctx, "Select option: ")
			if pErr != nil {
				return discovery.Peer{}, false, "", pErr
			}
			switch strings.ToLower(strings.TrimSpace(ans)) {
			case "r", "1":
				return discovery.Peer{}, false, "rescan", nil
			case "q":
				return discovery.Peer{}, true, "qr", nil
			case "0":
				return discovery.Peer{}, false, "exit", nil
			default:
				fmt.Println("Invalid option. Enter r, q, or 0.")
				continue
			}
		}

		fmt.Println("Found devices:")
		for i, p := range peers {
			name := p.Name
			if name == "" {
				name = "<hidden>"
			}
			fmt.Printf("  [%d] %-24s (%s, ID: %s, %v)\n", i+1, name, p.DeviceType, p.EndpointID, p.Addrs())
		}
		fmt.Println("  [r] Rescan  [q] QR code  [0] Exit")

		sel, pErr := promptLine(ctx, fmt.Sprintf("Select device [1-%d, r/q/0]: ", len(peers)))
		if pErr != nil {
			return discovery.Peer{}, false, "", pErr
		}
		sel = strings.TrimSpace(sel)
		switch strings.ToLower(sel) {
		case "0":
			return discovery.Peer{}, false, "exit", nil
		case "r":
			return discovery.Peer{}, false, "rescan", nil
		case "q":
			return discovery.Peer{}, true, "qr", nil
		}
		idx, aErr := strconv.Atoi(sel)
		if aErr != nil || idx < 1 || idx > len(peers) {
			fmt.Printf("Invalid device %q. Enter 1-%d, r, q, or 0.\n", sel, len(peers))
			continue
		}
		return peers[idx-1], false, "selected", nil
	}
}

func promptSendPayload(ctx context.Context, appCfg config.Config, qrMode bool) (cfg sendConfig, backToScan bool, exitNow bool, err error) {
	for {
		rawInput, pErr := promptLine(ctx, "Enter file/folder path(s) to send (or text:<msg> / url:<url>, b=back, 0=exit): ")
		if pErr != nil {
			return sendConfig{}, false, false, pErr
		}
		rawInput = strings.TrimSpace(rawInput)
		if rawInput == "0" {
			return sendConfig{}, false, true, nil
		}
		if strings.EqualFold(rawInput, "b") {
			return sendConfig{}, true, false, nil
		}
		if rawInput == "" {
			fmt.Println("Please enter a file path, text:<msg>, url:<url>, b to go back, or 0 to exit.")
			continue
		}

		timeout := time.Duration(appCfg.ScanTimeoutSeconds) * time.Second
		if qrMode {
			timeout = time.Duration(appCfg.QRTimeoutSeconds) * time.Second
		}
		cfg = sendConfig{
			localName:  appCfg.DeviceName,
			devTypeStr: appCfg.DeviceType,
			useQR:      qrMode,
			timeout:    timeout,
		}
		switch {
		case strings.HasPrefix(rawInput, "text:"):
			cfg.text = strings.TrimSpace(strings.TrimPrefix(rawInput, "text:"))
			if cfg.text == "" {
				fmt.Println("Text message cannot be empty.")
				continue
			}
		case strings.HasPrefix(rawInput, "url:"):
			cfg.text = strings.TrimSpace(strings.TrimPrefix(rawInput, "url:"))
			cfg.textIsURL = true
			if cfg.text == "" {
				fmt.Println("URL cannot be empty.")
				continue
			}
		default:
			inputs := splitInputPaths(rawInput)
			files, fErr := collectFiles(inputs)
			if fErr != nil {
				fmt.Fprintf(os.Stderr, "Invalid path: %v\n", fErr)
				continue
			}
			if len(files) == 0 {
				fmt.Println("No regular files found at that path.")
				continue
			}
			cfg.files = files
		}
		return cfg, false, false, nil
	}
}

func interactiveReceiveFlow(ctx context.Context, appCfg config.Config) (bool, error) {
	for {
		fmt.Println()
		if err := runReceive(ctx, []string{"--once"}, appCfg); err != nil {
			return false, err
		}
		fmt.Println("\n  1. Receive another")
		fmt.Println("  2. Main menu")
		fmt.Println("  0. Exit")
		next, err := promptLine(ctx, "Select option: ")
		if err != nil {
			return false, err
		}
		switch strings.TrimSpace(next) {
		case "1":
			continue
		case "2":
			return false, nil
		default:
			return true, nil
		}
	}
}

func interactiveSettingsFlow(ctx context.Context, appCfg *config.Config, cfgPath string) error {
	for {
		fmt.Printf("\nSettings (%s)\n", cfgPath)
		fmt.Printf("  1. download_dir         = %s\n", appCfg.DownloadDir)
		fmt.Printf("  2. device_name          = %s\n", appCfg.DeviceName)
		fmt.Printf("  3. device_type          = %s\n", appCfg.DeviceType)
		fmt.Printf("  4. port                 = %d\n", appCfg.Port)
		fmt.Printf("  5. auto_accept          = %v\n", appCfg.AutoAccept)
		fmt.Printf("  6. scan_timeout_seconds = %d\n", appCfg.ScanTimeoutSeconds)
		fmt.Printf("  7. save_received_text   = %v\n", appCfg.SaveReceivedText)
		fmt.Printf("  8. verbose              = %v\n", appCfg.Verbose)
		fmt.Println("  0. Back to main menu")

		sel, err := promptLine(ctx, "Select setting to edit [1-8, 0=back]: ")
		if err != nil {
			return err
		}
		keys := map[string]string{
			"1": "download_dir",
			"2": "device_name",
			"3": "device_type",
			"4": "port",
			"5": "auto_accept",
			"6": "scan_timeout_seconds",
			"7": "save_received_text",
			"8": "verbose",
		}
		if strings.TrimSpace(sel) == "0" {
			return nil
		}
		key, ok := keys[strings.TrimSpace(sel)]
		if !ok {
			fmt.Println("Invalid selection.")
			continue
		}
		val, err := promptLine(ctx, fmt.Sprintf("New value for %s: ", key))
		if err != nil {
			return err
		}
		if err := appCfg.Set(key, val); err != nil {
			fmt.Fprintf(os.Stderr, "Invalid value: %v\n", err)
			continue
		}
		if cfgPath != "" {
			if err := config.Save(cfgPath, *appCfg); err != nil {
				fmt.Fprintf(os.Stderr, "Failed to save config: %v\n", err)
				continue
			}
		}
		fmt.Printf("Saved %s.\n", key)
	}
}

// splitInputPaths parses quoted/unquoted paths or file:// URIs from an interactive prompt line and expands ~/.
func splitInputPaths(line string) []string {
	var args []string
	var cur strings.Builder
	var quote rune
	escaped := false
	allowBackslashEscape := runtime.GOOS != "windows"

	flush := func() {
		if cur.Len() > 0 {
			args = append(args, normalizeInputPath(cur.String()))
			cur.Reset()
		}
	}

	for _, r := range line {
		if escaped {
			cur.WriteRune(r)
			escaped = false
			continue
		}
		if quote != 0 {
			if r == quote {
				quote = 0
			} else if allowBackslashEscape && quote == '"' && r == '\\' {
				escaped = true
			} else {
				cur.WriteRune(r)
			}
			continue
		}
		switch {
		case r == '\'' || r == '"':
			quote = r
		case allowBackslashEscape && r == '\\':
			escaped = true
		case unicode.IsSpace(r):
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return args
}

func normalizeInputPath(p string) string {
	if strings.HasPrefix(p, "file://") {
		if u, err := url.Parse(p); err == nil && u.Scheme == "file" {
			if unescaped, err := url.PathUnescape(u.Path); err == nil && unescaped != "" {
				p = unescaped
				if runtime.GOOS == "windows" && len(p) >= 3 && p[0] == '/' && p[2] == ':' {
					p = p[1:]
				}
			}
		}
	}
	return expandHome(p)
}

func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		home, err := os.UserHomeDir()
		if err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}
