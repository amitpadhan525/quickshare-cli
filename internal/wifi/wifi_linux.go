//go:build linux

package wifi

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ConnectTemporary joins a temporary Wi-Fi Direct / Hotspot SSID using NetworkManager (nmcli)
// and returns a cleanup function that removes the temporary profile and restores the prior Wi-Fi connection.
func ConnectTemporary(ctx context.Context, ssid, password string) (cleanup func(), ifaceName string, err error) {
	if _, err := exec.LookPath("nmcli"); err != nil {
		return nil, "", errors.New("nmcli not found; cannot auto-join temporary Wi-Fi Direct/Hotspot")
	}

	prevUUID, wifiDev := activeWifiConnection(ctx)

	connect := func() error {
		args := []string{"--wait", "12", "device", "wifi", "connect", ssid}
		if password != "" {
			args = append(args, "password", password)
		}
		if wifiDev != "" {
			args = append(args, "ifname", wifiDev)
		}
		cmd := exec.CommandContext(ctx, "nmcli", args...)
		out, cErr := cmd.CombinedOutput()
		if cErr != nil {
			return fmt.Errorf("%v (%s)", cErr, strings.TrimSpace(string(out)))
		}
		return nil
	}

	if cErr := connect(); cErr != nil {
		// Force a Wi-Fi rescan and retry once in case the phone's SoftAP/GO just started.
		_ = exec.CommandContext(ctx, "nmcli", "device", "wifi", "rescan").Run()
		select {
		case <-ctx.Done():
			return nil, "", ctx.Err()
		case <-time.After(1200 * time.Millisecond):
		}
		if retryErr := connect(); retryErr != nil {
			if prevUUID != "" {
				_ = exec.Command("nmcli", "connection", "up", "uuid", prevUUID).Run()
			}
			return nil, "", fmt.Errorf("nmcli connect %q: %w", ssid, retryErr)
		}
	}

	tempUUID, newDev := activeWifiConnection(ctx)
	if newDev != "" {
		ifaceName = newDev
	} else {
		ifaceName = wifiDev
	}

	var once sync.Once
	cleanup = func() {
		once.Do(func() {
			if tempUUID != "" && tempUUID != prevUUID {
				_ = exec.Command("nmcli", "connection", "delete", "uuid", tempUUID).Run()
			}
			if prevUUID != "" {
				_ = exec.Command("nmcli", "connection", "up", "uuid", prevUUID).Run()
			}
		})
	}
	return cleanup, ifaceName, nil
}

func activeWifiConnection(ctx context.Context) (uuid string, dev string) {
	out, err := exec.CommandContext(ctx, "nmcli", "-t", "-f", "UUID,TYPE,DEVICE", "connection", "show", "--active").Output()
	if err != nil {
		return "", ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		parts := strings.Split(strings.TrimSpace(line), ":")
		if len(parts) >= 3 && (parts[1] == "802-11-wireless" || parts[1] == "wifi") {
			return parts[0], parts[2]
		}
	}
	return "", ""
}

// DialIPv6LinkLocal connects to a 16-byte IPv6 link-local address scoped by ifaceName.
func DialIPv6LinkLocal(ctx context.Context, ipBytes []byte, ifaceName string, port int) (net.Conn, error) {
	if len(ipBytes) != 16 {
		return nil, fmt.Errorf("invalid IPv6 length %d", len(ipBytes))
	}
	ip := net.IP(ipBytes)
	host := ip.String()
	if ip.IsLinkLocalUnicast() && ifaceName != "" {
		host = host + "%" + ifaceName
	}
	dialer := &net.Dialer{Timeout: 6 * time.Second}
	return dialer.DialContext(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
}
