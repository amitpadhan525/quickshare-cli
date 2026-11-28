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
		args := []string{"--wait", "8", "device", "wifi", "connect", ssid}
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
		case <-time.After(600 * time.Millisecond):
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

func firstWifiDevice(ctx context.Context) string {
	out, err := exec.CommandContext(ctx, "nmcli", "-t", "-f", "DEVICE,TYPE", "device", "status").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		parts := strings.Split(strings.TrimSpace(line), ":")
		if len(parts) >= 2 && parts[1] == "wifi" && parts[0] != "" {
			return parts[0]
		}
	}
	return ""
}

func hasWifiPropertyYes(prop string) bool {
	if _, err := exec.LookPath("nmcli"); err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "nmcli", "-t", "-f", prop, "device", "show").Output()
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.EqualFold(strings.TrimSpace(line), prop+":yes") || strings.EqualFold(strings.TrimSpace(line), "yes") {
			return true
		}
	}
	return false
}

// CanHostHotspot reports whether NetworkManager exposes a SoftAP-capable Wi-Fi device.
func CanHostHotspot() bool {
	return hasWifiPropertyYes("WIFI-PROPERTIES.AP")
}

// Supports5GHz reports whether NetworkManager reports 5GHz support on a Wi-Fi device.
func Supports5GHz() bool {
	return hasWifiPropertyYes("WIFI-PROPERTIES.5GHZ")
}

// IsFirewallBlockingRandomPorts reports whether an active host firewall (e.g. ufw)
// is expected to block unsolicited ephemeral (:0) TCP listeners.
func IsFirewallBlockingRandomPorts() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "systemctl", "is-active", "ufw").Output()
	return err == nil && strings.TrimSpace(string(out)) == "active"
}

// DefaultGateway returns the active IPv4 gateway address for ifaceName via NetworkManager.
func DefaultGateway(ifaceName string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	args := []string{"-t", "-f", "IP4.GATEWAY", "device", "show"}
	if ifaceName != "" {
		args = append(args, ifaceName)
	}
	out, err := exec.CommandContext(ctx, "nmcli", args...).Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		val := strings.TrimPrefix(line, "IP4.GATEWAY:")
		val = strings.TrimSpace(val)
		if val != "" && val != "--" && val != "0.0.0.0" && net.ParseIP(val) != nil {
			return val
		}
	}
	return ""
}

func interfaceIPv4(ctx context.Context, dev string) string {
	args := []string{"-t", "-f", "IP4.ADDRESS", "device", "show"}
	if dev != "" {
		args = append(args, dev)
	}
	out, err := exec.CommandContext(ctx, "nmcli", args...).Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		val := strings.TrimPrefix(line, "IP4.ADDRESS[1]:")
		val = strings.TrimPrefix(val, "IP4.ADDRESS:")
		if idx := strings.Index(val, "/"); idx > 0 {
			val = val[:idx]
		}
		val = strings.TrimSpace(val)
		if ip := net.ParseIP(val); ip != nil && ip.To4() != nil && !ip.IsLoopback() {
			return ip.String()
		}
	}
	return ""
}

// StartHotspot brings up a temporary WPA2 SoftAP hotspot via NetworkManager and returns its gateway IP,
// interface name, and a cleanup callback that tears down the hotspot and restores any prior Wi-Fi connection.
func StartHotspot(ctx context.Context, ssid, password string) (gateway string, ifaceName string, cleanup func(), err error) {
	if _, err := exec.LookPath("nmcli"); err != nil {
		return "", "", nil, errors.New("nmcli not found; cannot host Wi-Fi Hotspot")
	}
	prevUUID, wifiDev := activeWifiConnection(ctx)
	if wifiDev == "" {
		wifiDev = firstWifiDevice(ctx)
	}
	if wifiDev == "" {
		return "", "", nil, errors.New("no Wi-Fi interface found for hotspot")
	}

	args := []string{"--wait", "10", "device", "wifi", "hotspot", "ifname", wifiDev, "ssid", ssid, "password", password}
	cmd := exec.CommandContext(ctx, "nmcli", args...)
	out, cErr := cmd.CombinedOutput()
	if cErr != nil {
		if prevUUID != "" {
			_ = exec.Command("nmcli", "connection", "up", "uuid", prevUUID).Run()
		}
		return "", "", nil, fmt.Errorf("nmcli hotspot %q: %v (%s)", ssid, cErr, strings.TrimSpace(string(out)))
	}

	hotspotUUID, newDev := activeWifiConnection(ctx)
	if newDev != "" {
		wifiDev = newDev
	}

	var gw string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		gw = interfaceIPv4(ctx, wifiDev)
		if gw != "" {
			break
		}
		select {
		case <-ctx.Done():
			break
		case <-time.After(150 * time.Millisecond):
		}
	}
	if gw == "" {
		if hotspotUUID != "" && hotspotUUID != prevUUID {
			_ = exec.Command("nmcli", "connection", "delete", "uuid", hotspotUUID).Run()
		}
		if prevUUID != "" {
			_ = exec.Command("nmcli", "connection", "up", "uuid", prevUUID).Run()
		}
		return "", "", nil, errors.New("hotspot started without an IPv4 address")
	}

	var once sync.Once
	cleanup = func() {
		once.Do(func() {
			if hotspotUUID != "" && hotspotUUID != prevUUID {
				_ = exec.Command("nmcli", "connection", "delete", "uuid", hotspotUUID).Run()
			}
			if prevUUID != "" {
				_ = exec.Command("nmcli", "connection", "up", "uuid", prevUUID).Run()
			}
		})
	}
	return gw, wifiDev, cleanup, nil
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
