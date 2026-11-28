package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"syscall"
)

const version = "0.1.0"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	if len(os.Args) < 2 {
		err = runInteractive(ctx)
	} else {
		switch os.Args[1] {
		case "receive", "recv", "listen":
			err = runReceive(ctx, os.Args[2:])
		case "send":
			err = runSend(ctx, os.Args[2:])
		case "discover", "scan", "ls":
			err = runDiscover(ctx, os.Args[2:])
		case "version", "-v", "--version":
			fmt.Printf("quickshare %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
			return
		case "-h", "--help", "help":
			printUsage()
			return
		default:
			fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n", os.Args[1])
			printUsage()
			os.Exit(2)
		}
	}

	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`quickshare - Cross-platform Quick Share CLI (Android, Windows 11, Linux)

Usage:
  quickshare                 Start interactive mode (1. Send, 2. Receive)
  quickshare <command> [flags]

Commands:
  receive    Advertise this device on the local network and receive files/text
  send       Discover a nearby Quick Share device and send files, text, or URLs
  discover   Scan the local network for visible Quick Share devices
  version    Print version information

Run "quickshare <command> --help" for command-specific options.
`)
}
