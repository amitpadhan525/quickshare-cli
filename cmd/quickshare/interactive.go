package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/amitpadhan525/quickshare-cli/internal/config"
	"github.com/amitpadhan525/quickshare-cli/internal/discovery"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	"github.com/amitpadhan525/quickshare-cli/internal/tui"
)

func runInteractive(ctx context.Context, appCfg *config.Config, cfgPath string) error {
	for {
		choice, err := tui.SelectMenu(ctx,
			"Quick Share CLI",
			fmt.Sprintf("Device: %s (%s) | Save folder: %s", appCfg.DeviceName, appCfg.DeviceType, appCfg.DownloadDir),
			[]tui.MenuOption{
				{Key: "1", Label: "Send", Desc: "Pick files in terminal file manager, then select device", Value: "send"},
				{Key: "2", Label: "Receive", Desc: "Accept incoming files into " + appCfg.DownloadDir, Value: "receive"},
				{Key: "3", Label: "Settings", Desc: "Change download folder, device name, port, auto-accept", Value: "settings"},
				{Key: "0", Label: "Exit", Value: "exit"},
			},
			func(p string) (string, error) { return promptLine(ctx, p) },
		)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
				return nil
			}
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			continue
		}

		switch choice {
		case "send":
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
		case "receive":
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
		case "settings":
			if err := interactiveSettingsFlow(ctx, appCfg, cfgPath); err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, context.Canceled) {
					return nil
				}
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			}
		case "exit":
			return nil
		}
	}
}

func interactiveSendFlow(ctx context.Context, appCfg config.Config) (bool, error) {
	for {
		// Step 1: File / payload selection FIRST (interactive file manager on TTY).
		cfg, backToMain, exitNow, err := chooseSendPayload(ctx, appCfg)
		if err != nil {
			return false, err
		}
		if exitNow {
			return true, nil
		}
		if backToMain {
			return false, nil
		}

		// Step 2: Device selection SECOND.
		endpointID, err := protocol.GenerateEndpointID()
		if err != nil {
			return false, err
		}
		peer, qrMode, backToFiles, exitNow, err := pickSendTarget(ctx, endpointID, time.Duration(appCfg.ScanTimeoutSeconds)*time.Second)
		if err != nil {
			return false, err
		}
		if exitNow {
			return true, nil
		}
		if backToFiles {
			continue
		}

		if qrMode {
			cfg.useQR = true
			cfg.timeout = time.Duration(appCfg.QRTimeoutSeconds) * time.Second
			if err := executeSend(ctx, cfg); err != nil {
				fmt.Fprintf(os.Stderr, "Transfer failed: %v\n", err)
			}
		} else {
			fmt.Printf("Connecting to %q (%s, ID: %s)...\n", peer.Name, peer.DeviceType, peer.EndpointID)
			if err := sendToPeer(ctx, endpointID, cfg, peer, nil); err != nil {
				fmt.Fprintf(os.Stderr, "Transfer failed: %v\n", err)
			}
		}

		next, err := tui.SelectMenu(ctx,
			"Send Finished",
			"Choose what to do next",
			[]tui.MenuOption{
				{Key: "1", Label: "Send another", Value: "again"},
				{Key: "2", Label: "Main menu", Value: "main"},
				{Key: "0", Label: "Exit", Value: "exit"},
			},
			func(p string) (string, error) { return promptLine(ctx, p) },
		)
		if err != nil {
			return false, err
		}
		switch next {
		case "again":
			continue
		case "main":
			return false, nil
		default:
			return true, nil
		}
	}
}

func chooseSendPayload(ctx context.Context, appCfg config.Config) (cfg sendConfig, backToMain bool, exitNow bool, err error) {
	if !tui.IsTTY() {
		return promptSendPayload(ctx, appCfg)
	}

	startDir, wdErr := os.Getwd()
	if wdErr != nil || startDir == "" {
		startDir = appCfg.DownloadDir
	}

	for {
		res, fmErr := tui.PickFiles(ctx, startDir)
		if fmErr != nil {
			return sendConfig{}, false, false, fmErr
		}
		switch res.Action {
		case "exit":
			return sendConfig{}, false, true, nil
		case "back":
			return sendConfig{}, true, false, nil
		case "files":
			files, cErr := collectFiles(res.Files)
			if cErr != nil {
				fmt.Fprintf(os.Stderr, "Error collecting files: %v\n", cErr)
				continue
			}
			if len(files) == 0 {
				fmt.Println("No regular files found in selection.")
				continue
			}
			fmt.Printf("Selected %d file(s):\n", len(files))
			for _, f := range files {
				fmt.Printf("  - %s\n", f)
			}
			return sendConfig{
				localName:  appCfg.DeviceName,
				devTypeStr: appCfg.DeviceType,
				files:      files,
			}, false, false, nil
		case "text":
			txt, pErr := promptLine(ctx, "Enter text to send (b=back, 0=exit): ")
			if pErr != nil {
				return sendConfig{}, false, false, pErr
			}
			if txt == "0" {
				return sendConfig{}, false, true, nil
			}
			if strings.EqualFold(txt, "b") || txt == "" {
				continue
			}
			return sendConfig{
				localName:  appCfg.DeviceName,
				devTypeStr: appCfg.DeviceType,
				text:       txt,
			}, false, false, nil
		case "url":
			u, pErr := promptLine(ctx, "Enter URL to send (b=back, 0=exit): ")
			if pErr != nil {
				return sendConfig{}, false, false, pErr
			}
			if u == "0" {
				return sendConfig{}, false, true, nil
			}
			if strings.EqualFold(u, "b") || u == "" {
				continue
			}
			return sendConfig{
				localName:  appCfg.DeviceName,
				devTypeStr: appCfg.DeviceType,
				text:       u,
				textIsURL:  true,
			}, false, false, nil
		case "path":
			cfg, back, exit, pErr := promptSendPayload(ctx, appCfg)
			if pErr != nil || exit {
				return cfg, false, exit, pErr
			}
			if back {
				continue
			}
			return cfg, false, false, nil
		}
	}
}

func pickSendTarget(ctx context.Context, endpointID string, scanDur time.Duration) (peer discovery.Peer, qrMode bool, back bool, exitNow bool, err error) {
	if scanDur <= 0 {
		scanDur = 5 * time.Second
	}

	if tui.IsTTY() {
		for {
			res, pErr := tui.PickDevice(ctx, endpointID, scanDur)
			if pErr != nil {
				return discovery.Peer{}, false, false, false, pErr
			}
			switch res.Action {
			case "rescan":
				continue
			case "qr":
				return discovery.Peer{}, true, false, false, nil
			case "back":
				return discovery.Peer{}, false, true, false, nil
			case "exit":
				return discovery.Peer{}, false, false, true, nil
			case "selected":
				return res.Peer, false, false, false, nil
			}
		}
	}

	for {
		fmt.Printf("\nScanning for nearby Quick Share devices (%s)...\n", scanDur)
		scanCtx, cancel := context.WithTimeout(ctx, scanDur)
		peers, scanErr := discovery.Discover(scanCtx, endpointID)
		cancel()
		if scanErr != nil && ctx.Err() == nil {
			return discovery.Peer{}, false, false, false, scanErr
		}

		p, qr, action, sErr := selectDeviceFromList(ctx, peers)
		if sErr != nil {
			return discovery.Peer{}, false, false, false, sErr
		}
		switch action {
		case "rescan":
			continue
		case "qr":
			return discovery.Peer{}, true, false, false, nil
		case "back":
			return discovery.Peer{}, false, true, false, nil
		case "exit":
			return discovery.Peer{}, false, false, true, nil
		case "selected":
			return p, qr, false, false, nil
		}
	}
}

func selectDeviceFromList(ctx context.Context, peers []discovery.Peer) (peer discovery.Peer, qrMode bool, action string, err error) {
	for {
		if len(peers) == 0 {
			fmt.Println("No Quick Share devices found on the local network.")
			fmt.Println("  [r] Scan again  [q] QR code  [b] Back  [0] Exit")
			ans, pErr := promptLine(ctx, "Select option: ")
			if pErr != nil {
				return discovery.Peer{}, false, "", pErr
			}
			switch strings.ToLower(strings.TrimSpace(ans)) {
			case "r", "1":
				return discovery.Peer{}, false, "rescan", nil
			case "q":
				return discovery.Peer{}, true, "qr", nil
			case "b":
				return discovery.Peer{}, false, "back", nil
			case "0":
				return discovery.Peer{}, false, "exit", nil
			default:
				fmt.Println("Invalid option. Enter r, q, b, or 0.")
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
		fmt.Println("  [r] Rescan  [q] QR code  [b] Back  [0] Exit")

		sel, pErr := promptLine(ctx, fmt.Sprintf("Select device [1-%d, r/q/b/0]: ", len(peers)))
		if pErr != nil {
			return discovery.Peer{}, false, "", pErr
		}
		sel = strings.TrimSpace(sel)
		switch strings.ToLower(sel) {
		case "0":
			return discovery.Peer{}, false, "exit", nil
		case "b":
			return discovery.Peer{}, false, "back", nil
		case "r":
			return discovery.Peer{}, false, "rescan", nil
		case "q":
			return discovery.Peer{}, true, "qr", nil
		}
		idx, aErr := strconv.Atoi(sel)
		if aErr != nil || idx < 1 || idx > len(peers) {
			fmt.Printf("Invalid device %q. Enter 1-%d, r, q, b, or 0.\n", sel, len(peers))
			continue
		}
		return peers[idx-1], false, "selected", nil
	}
}

func promptSendPayload(ctx context.Context, appCfg config.Config) (cfg sendConfig, back bool, exitNow bool, err error) {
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

		cfg = sendConfig{
			localName:  appCfg.DeviceName,
			devTypeStr: appCfg.DeviceType,
			timeout:    time.Duration(appCfg.ScanTimeoutSeconds) * time.Second,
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
		next, err := tui.SelectMenu(ctx,
			"Receive Finished",
			"Choose what to do next",
			[]tui.MenuOption{
				{Key: "1", Label: "Receive another", Value: "again"},
				{Key: "2", Label: "Main menu", Value: "main"},
				{Key: "0", Label: "Exit", Value: "exit"},
			},
			func(p string) (string, error) { return promptLine(ctx, p) },
		)
		if err != nil {
			return false, err
		}
		switch next {
		case "again":
			continue
		case "main":
			return false, nil
		default:
			return true, nil
		}
	}
}

func interactiveSettingsFlow(ctx context.Context, appCfg *config.Config, cfgPath string) error {
	for {
		sel, err := tui.SelectMenu(ctx,
			"Quick Share Settings",
			"Config file: "+cfgPath,
			[]tui.MenuOption{
				{Key: "1", Label: fmt.Sprintf("download_dir         = %s", appCfg.DownloadDir), Value: "download_dir"},
				{Key: "2", Label: fmt.Sprintf("device_name          = %s", appCfg.DeviceName), Value: "device_name"},
				{Key: "3", Label: fmt.Sprintf("device_type          = %s", appCfg.DeviceType), Value: "device_type"},
				{Key: "4", Label: fmt.Sprintf("port                 = %d", appCfg.Port), Value: "port"},
				{Key: "5", Label: fmt.Sprintf("auto_accept          = %v", appCfg.AutoAccept), Value: "auto_accept"},
				{Key: "6", Label: fmt.Sprintf("scan_timeout_seconds = %d", appCfg.ScanTimeoutSeconds), Value: "scan_timeout_seconds"},
				{Key: "7", Label: fmt.Sprintf("save_received_text   = %v", appCfg.SaveReceivedText), Value: "save_received_text"},
				{Key: "8", Label: fmt.Sprintf("verbose              = %v", appCfg.Verbose), Value: "verbose"},
				{Key: "0", Label: "Back to main menu", Value: "back"},
			},
			func(p string) (string, error) { return promptLine(ctx, p) },
		)
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}
		if sel == "back" || sel == "" {
			return nil
		}

		val, err := promptLine(ctx, fmt.Sprintf("New value for %s: ", sel))
		if err != nil {
			return err
		}
		if err := appCfg.Set(sel, val); err != nil {
			fmt.Fprintf(os.Stderr, "Invalid value: %v\n", err)
			continue
		}
		if cfgPath != "" {
			if err := config.Save(cfgPath, *appCfg); err != nil {
				fmt.Fprintf(os.Stderr, "Failed to save config: %v\n", err)
				continue
			}
		}
		fmt.Printf("Saved %s.\n", sel)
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
	return config.ExpandHome(p)
}
