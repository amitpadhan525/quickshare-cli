//go:build !linux

package wifi

import (
	"context"
	"errors"
	"net"
)

// CanHostHotspot reports whether this host supports SoftAP Wi-Fi hotspot mode.
func CanHostHotspot() bool {
	return false
}

// Supports5GHz reports whether the Wi-Fi hardware supports 5GHz bands.
func Supports5GHz() bool {
	return false
}

// IsFirewallBlockingRandomPorts reports whether a host firewall blocks ephemeral TCP ports.
func IsFirewallBlockingRandomPorts() bool {
	return false
}

// DefaultGateway returns the IPv4 default gateway configured on ifaceName.
func DefaultGateway(ifaceName string) string {
	return ""
}

// StartHotspot starts a temporary SoftAP hotspot and returns its gateway IP,
// interface name, and cleanup function.
func StartHotspot(ctx context.Context, ssid, password string) (gateway string, ifaceName string, cleanup func(), err error) {
	return "", "", nil, errors.New("Wi-Fi Hotspot hosting is only supported on Linux")
}

// ConnectTemporary is only implemented via NetworkManager on Linux.
func ConnectTemporary(ctx context.Context, ssid, password string) (func(), string, error) {
	return nil, "", errors.New("temporary Wi-Fi Direct/Hotspot upgrade is only supported on Linux")
}

// DialIPv6LinkLocal connects to a 16-byte IPv6 address on port.
func DialIPv6LinkLocal(ctx context.Context, ipBytes []byte, ifaceName string, port int) (net.Conn, error) {
	return nil, errors.New("IPv6 link-local Wi-Fi Direct dial is only supported on Linux")
}

// Frequency returns the default 2.4GHz Wi-Fi frequency fallback on non-Linux hosts.
func Frequency(ifaceName string) int32 {
	return 2437
}
