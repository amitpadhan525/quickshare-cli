package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/amitpadhan525/quickshare-cli/internal/discovery"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
)

func runInteractive(ctx context.Context) error {
	for {
		fmt.Println("Quick Share CLI")
		fmt.Println("  1. Send")
		fmt.Println("  2. Receive")
		fmt.Println("  0. Exit")

		choice, err := promptLine(ctx, "Select option: ")
		if err != nil {
			return err
		}

		switch strings.TrimSpace(choice) {
		case "1":
			done, err := interactiveSendFlow(ctx)
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return nil
				}
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			}
			if done {
				return nil
			}
		case "2":
			done, err := interactiveReceiveFlow(ctx)
			if err != nil {
				if errors.Is(err, context.Canceled) {
					return nil
				}
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			}
			if done {
				return nil
			}
		case "0", "q", "exit":
			return nil
		default:
			fmt.Println("Invalid option. Choose 1, 2, or 0.")
		}
		fmt.Println()
	}
}

func interactiveSendFlow(ctx context.Context) (bool, error) {
	for {
		endpointID, err := protocol.GenerateEndpointID()
		if err != nil {
			return false, err
		}

		const scanDur = 5 * time.Second
		fmt.Printf("\nScanning for nearby Quick Share devices (%s)...\n", scanDur)
		scanCtx, cancel := context.WithTimeout(ctx, scanDur)
		peers, err := discovery.Discover(scanCtx, endpointID)
		cancel()
		if err != nil && ctx.Err() == nil {
			return false, err
		}

		if len(peers) == 0 {
			fmt.Println("No Quick Share devices found on the local network.")
			fmt.Println("  1. Scan again")
			fmt.Println("  0. Exit")
			ans, err := promptLine(ctx, "Select option: ")
			if err != nil {
				return false, err
			}
			switch strings.TrimSpace(ans) {
			case "1":
				continue
			case "0":
				return true, nil
			default:
				return false, nil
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
		fmt.Println("  [0] Exit")

		sel, err := promptLine(ctx, fmt.Sprintf("Select device [1-%d, 0 to exit]: ", len(peers)))
		if err != nil {
			return false, err
		}
		sel = strings.TrimSpace(sel)
		if sel == "0" {
			return true, nil
		}
		idx, err := strconv.Atoi(sel)
		if err != nil || idx < 1 || idx > len(peers) {
			fmt.Println("Invalid device selection.")
			continue
		}
		peer := peers[idx-1]

		rawInput, err := promptLine(ctx, "Enter file/folder path(s) to send (or text:<msg> / url:<url>, 0 to exit): ")
		if err != nil {
			return false, err
		}
		rawInput = strings.TrimSpace(rawInput)
		if rawInput == "0" {
			return true, nil
		}
		if rawInput == "" {
			fmt.Println("No file or text entered.")
			continue
		}

		cfg := sendConfig{
			localName:  defaultDeviceName(),
			devTypeStr: "laptop",
		}
		switch {
		case strings.HasPrefix(rawInput, "text:"):
			cfg.text = strings.TrimSpace(strings.TrimPrefix(rawInput, "text:"))
		case strings.HasPrefix(rawInput, "url:"):
			cfg.text = strings.TrimSpace(strings.TrimPrefix(rawInput, "url:"))
			cfg.textIsURL = true
		default:
			inputs := splitInputPaths(rawInput)
			files, err := collectFiles(inputs)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				continue
			}
			if len(files) == 0 {
				fmt.Println("No files found.")
				continue
			}
			cfg.files = files
		}

		fmt.Printf("Connecting to %q (%s, ID: %s)...\n", peer.Name, peer.DeviceType, peer.EndpointID)
		if err := sendToPeer(ctx, endpointID, cfg, peer, nil); err != nil {
			fmt.Fprintf(os.Stderr, "Transfer failed: %v\n", err)
		}

		fmt.Println("\n  1. Send another")
		fmt.Println("  0. Exit")
		next, err := promptLine(ctx, "Select option: ")
		if err != nil {
			return false, err
		}
		if strings.TrimSpace(next) != "1" {
			return true, nil
		}
	}
}

func interactiveReceiveFlow(ctx context.Context) (bool, error) {
	for {
		fmt.Println()
		if err := runReceive(ctx, []string{"--once"}); err != nil {
			return false, err
		}
		fmt.Println("\n  1. Receive another")
		fmt.Println("  0. Exit")
		next, err := promptLine(ctx, "Select option: ")
		if err != nil {
			return false, err
		}
		if strings.TrimSpace(next) != "1" {
			return true, nil
		}
	}
}

// splitInputPaths parses quoted or unquoted paths from an interactive prompt line and expands ~/.
func splitInputPaths(line string) []string {
	var args []string
	var cur strings.Builder
	var quote rune
	escaped := false
	allowBackslashEscape := runtime.GOOS != "windows"

	flush := func() {
		if cur.Len() > 0 {
			args = append(args, expandHome(cur.String()))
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
