//go:build !linux

package bt

import (
	"context"
	"errors"
	"net"
)

// DialBLEL2CAP is only supported on Linux via BlueZ/AF_BLUETOOTH.
func DialBLEL2CAP(ctx context.Context, addr [6]byte, addrType string, psm uint16) (net.Conn, error) {
	return nil, errors.New("Bluetooth LE L2CAP transport is only supported on Linux")
}

// ListenBLEL2CAP is only supported on Linux via BlueZ/AF_BLUETOOTH.
func ListenBLEL2CAP(ctx context.Context, adapterMAC [6]byte, slot0Fn func() []byte, onConn func(net.Conn)) (uint16, func(), error) {
	return 0, nil, errors.New("Bluetooth LE L2CAP server is only supported on Linux")
}
