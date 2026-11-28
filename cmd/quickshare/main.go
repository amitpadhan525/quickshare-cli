package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"

	"github.com/amitpadhan525/quickshare-cli/internal/config"
)

var version = "0.2.0-beta.1"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfgPathOverride, args, helpRequested, parseErr := parseGlobalFlags(os.Args[1:])
	if parseErr != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n\n", parseErr)
		printUsage()
		os.Exit(2)
	}
	if helpRequested {
		printUsage()
		return
	}

	appCfg, cfgPath, err := config.LoadOrCreate(cfgPathOverride)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Config warning: %v (using defaults)\n", err)
		appCfg = config.Default()
	}

	if len(args) == 0 {
		err = runInteractive(ctx, &appCfg, cfgPath)
	} else {
		switch args[0] {
		case "receive", "recv", "listen":
			err = runReceive(ctx, args[1:], appCfg)
		case "send":
			err = runSend(ctx, args[1:], appCfg)
		case "discover", "scan", "ls":
			err = runDiscover(ctx, args[1:], appCfg)
		case "config", "cfg", "settings":
			err = runConfigCmd(args[1:], cfgPathOverride)
		case "version", "-v", "--version":
			fmt.Printf("quickshare %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
			return
		case "-h", "--help", "help":
			printUsage()
			return
		default:
			fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n", args[0])
			printUsage()
			os.Exit(2)
		}
	}

	if err != nil && !errors.Is(err, context.Canceled) {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func parseGlobalFlags(args []string) (cfgPath string, rest []string, showHelp bool, err error) {
	i := 0
	for i < len(args) {
		arg := args[i]
		switch {
		case arg == "-h" || arg == "--help" || arg == "help":
			if i == 0 {
				return cfgPath, nil, true, nil
			}
			return cfgPath, args[i:], false, nil
		case arg == "--config":
			if i+1 >= len(args) {
				return "", nil, false, errors.New("--config requires a file path")
			}
			cfgPath = args[i+1]
			i += 2
		case strings.HasPrefix(arg, "--config="):
			cfgPath = strings.TrimPrefix(arg, "--config=")
			i++
		default:
			return cfgPath, args[i:], false, nil
		}
	}
	return cfgPath, nil, false, nil
}

func printUsage() {
	cfgPath, err := config.DefaultPath()
	if err != nil {
		cfgPath = "~/.config/quickshare/config.json"
	}
	dlDir := config.DefaultDownloadDir()

	fmt.Printf(`quickshare %s - Cross-platform Quick Share CLI (Android, Windows 11, Linux)

USAGE
  quickshare [--config <path>]
      Launch interactive mode:
        1. Send      Scan local Wi-Fi/LAN devices (or QR pair) and send files/text/URLs
        2. Receive   Advertise this device and accept incoming transfers
        3. Settings  View or update persistent configuration
        0. Exit

  quickshare [--config <path>] <command> [flags]

COMMANDS
  receive (recv, listen)
      Advertise this device over mDNS and accept incoming Quick Share transfers.
      Flags:
        --dir <path>      Directory to save received files (default: %s)
        --name <name>     Device name shown to nearby senders (default: hostname)
        --type <type>     Device icon type: laptop | phone | tablet (default: laptop)
        --port <port>     TCP listen port; 0 = automatic (default: 45333)
        --auto-accept     Accept incoming transfers without confirmation prompt
        --once            Exit after completing one transfer
        --beta            [BETA] Enable BLE + Bluetooth RFCOMM + Wi-Fi Direct/Hotspot (default: %v)
        --verbose         Print detailed connection logs

  send
      Discover a nearby Quick Share device and send files, folders, text, or URLs.
      Flags:
        --to <target>     Match peer by device name substring or 4-char endpoint ID
        --name <name>     Sender device name shown to recipient
        --type <type>     Local device type: laptop | phone | tablet
        --text <string>   Send a plain-text snippet instead of files
        --url <url>       Send a URL instead of files
        --qr              Show a Quick Share QR code in terminal for Android pairing
        --timeout <dur>   Discovery timeout (default: 5s, or 2m with --qr)
        --beta            [BETA] Enable BLE + Bluetooth RFCOMM + Wi-Fi Direct/Hotspot

  discover (scan, ls)
      Scan the local network (and BLE in BETA mode) for visible Quick Share devices.
      Flags:
        --timeout <dur>   Scan duration (default: 5s)
        --beta            [BETA] Also scan BLE 0xFEF3 advertisements

  config (cfg, settings)
      View or manage persistent configuration (%s).
      Subcommands:
        config show                Show config path and current values (default)
        config path                Print config file path
        config init                Reset config file to defaults
        config set <key> <value>   Update a setting persistently

      Config keys:
        download_dir            Where received files are saved (default: %s)
        device_name             Advertised device name
        device_type             laptop | phone | tablet (default: laptop)
        port                    Receiver TCP port, 0 = auto (default: 45333)
        auto_accept             true | false (default: false)
        scan_timeout_seconds    Default scan duration in seconds (default: 5)
        qr_timeout_seconds      QR pairing wait timeout in seconds (default: 120)
        save_received_text      Save received text snippets to .txt files (default: false)
        beta_offline_transport  [BETA] Enable BLE/BT + Wi-Fi Direct/Hotspot upgrade (default: true)
        verbose                 Verbose receiver connection logs (default: false)

  version                 Print version and OS/arch
  help                    Show this help message

EXAMPLES
  # Interactive menu
  quickshare

  # Receive files into ~/quickshare (default)
  quickshare receive

  # Send files or an entire folder
  quickshare send photo.jpg document.pdf
  quickshare send --to "Pixel" ./vacation-photos/

  # Pair with an Android phone via QR code (no BLE needed)
  quickshare send --qr photo.jpg

  # Send text or a URL
  quickshare send --to "Win11" --text "Meet at 5pm"
  quickshare send --url "https://github.com/amitpadhan525/quickshare-cli"

  # Change storage location or enable auto-accept permanently
  quickshare config set download_dir ~/Downloads/quickshare
  quickshare config set auto_accept true

NETWORK & FIREWALL NOTES
  - Both devices must be on the same Wi-Fi/LAN (mDNS UDP 5353 + TCP port 45333).
  - Set Android / Windows 11 Quick Share visibility to "Everyone" (or use --qr).
  - On Linux with ufw enabled: sudo ufw allow 45333/tcp
`, version, dlDir, true, cfgPath, dlDir)
}
