package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/amitpadhan525/quickshare-cli/internal/session"
)

type stdinLine struct {
	text string
	err  error
}

var (
	stdinOnce       sync.Once
	stdinLines      <-chan stdinLine
	progressMu      sync.Mutex
	lastProgressLen int
)

func getStdinLines() <-chan stdinLine {
	stdinOnce.Do(func() {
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
		stdinLines = ch
	})
	return stdinLines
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

// promptLine reads a line in non-TTY / piped fallback mode.
func promptLine(ctx context.Context, prompt string) (string, error) {
	fmt.Print(prompt)
	ch := getStdinLines()
	select {
	case <-ctx.Done():
		fmt.Println()
		return "", ctx.Err()
	case res, ok := <-ch:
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
	var line string
	if p.TotalBytes <= 0 {
		line = fmt.Sprintf("  %-32s 100%% (%s)", truncateName(p.FileName, 32), humanBytes(p.BytesTransferred))
	} else {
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
		line = fmt.Sprintf("  %-24s [%s] %5.1f%% (%s / %s)",
			truncateName(p.FileName, 24), bar, pct,
			humanBytes(p.BytesTransferred), humanBytes(p.TotalBytes))
	}

	progressMu.Lock()
	pad := ""
	if len(line) < lastProgressLen {
		pad = strings.Repeat(" ", lastProgressLen-len(line))
	}
	lastProgressLen = len(line)
	progressMu.Unlock()

	fmt.Printf("\r%s%s", line, pad)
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
