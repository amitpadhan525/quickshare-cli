//go:build !linux

package wifi

import (
	"context"
	"errors"
	"net"
)

// ConnectTemporary is only implemented via NetworkManager on Linux.
func ConnectTemporary(ctx context.Context, ssid, password string) (func(), string, error) {
	return nil, "", errors.New("temporary Wi-Fi Direct/Hotspot upgrade is only supported on Linux")
}

// DialIPv6LinkLocal connects to a 16-byte IPv6 address on port.
func DialIPv6LinkLocal(ctx context.Context, ipBytes []byte, ifaceName string, port int) (net.Conn, error) {
	return nil, errors.New("IPv6 link-local Wi-Fi Direct dial is only supported on Linux")
}
