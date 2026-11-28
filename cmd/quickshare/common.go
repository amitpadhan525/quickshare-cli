package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/amitpadhan525/quickshare-cli/internal/session"
)

type stdinLine struct {
	text string
	err  error
}

var stdinLines = startStdinReader()

func startStdinReader() <-chan stdinLine {
	ch := make(chan stdinLine)
	go func() {
		reader := bufio.NewReader(os.Stdin)
		for {
			line, err := reader.ReadString('\n')
			if err == io.EOF && len(line) > 0 {
				ch <- stdinLine{text: strings.TrimSpace(line), err: nil}
				ch <- stdinLine{err: io.EOF}
				return
			}
			ch <- stdinLine{text: strings.TrimSpace(line), err: err}
			if err != nil {
				return
			}
		}
	}()
	return ch
}

func defaultDeviceName() string {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		return "QuickShare-CLI"
	}
	host = strings.TrimSuffix(host, ".local")
	return host
}

func defaultDownloadsDir() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "."
	}
	dl := filepath.Join(home, "Downloads")
	if info, err := os.Stat(dl); err == nil && info.IsDir() {
		return dl
	}
	return home
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func promptLine(ctx context.Context, prompt string) (string, error) {
	fmt.Print(prompt)
	select {
	case <-ctx.Done():
		fmt.Println()
		return "", ctx.Err()
	case res, ok := <-stdinLines:
		if !ok {
			return "", io.EOF
		}
		return res.text, res.err
	}
}

func promptYesNo(ctx context.Context, prompt string) (bool, error) {
	line, err := promptLine(ctx, prompt)
	if err != nil {
		return false, err
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes", nil
}

func printProgress(p session.TransferProgress) {
	if p.TotalBytes <= 0 {
		fmt.Printf("\r  %-32s 100%% (%s)", truncateName(p.FileName, 32), humanBytes(p.BytesTransferred))
		return
	}
	pct := float64(p.BytesTransferred) * 100 / float64(p.TotalBytes)
	if pct > 100 {
		pct = 100
	}
	const barWidth = 24
	filled := int(pct / 100 * barWidth)
	if filled > barWidth {
		filled = barWidth
	}
	bar := strings.Repeat("=", filled) + strings.Repeat(" ", barWidth-filled)
	fmt.Printf("\r  %-24s [%s] %5.1f%% (%s / %s)",
		truncateName(p.FileName, 24), bar, pct,
		humanBytes(p.BytesTransferred), humanBytes(p.TotalBytes))
}

func truncateName(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	if max <= 3 {
		return string(r[:max])
	}
	return string(r[:max-3]) + "..."
}
