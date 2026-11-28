//go:build !linux

package bt

import (
	"context"
	"errors"
	"net"
)

// DialRFCOMM is only supported on Linux via BlueZ/AF_BLUETOOTH.
func DialRFCOMM(ctx context.Context, mac [6]byte, uuidBytes [16]byte) (net.Conn, error) {
	return nil, errors.New("Bluetooth RFCOMM transport is only supported on Linux")
}

// DialRFCOMMOnce is only supported on Linux via BlueZ/AF_BLUETOOTH.
func DialRFCOMMOnce(ctx context.Context, mac [6]byte, uuidBytes [16]byte) (net.Conn, error) {
	return nil, errors.New("Bluetooth RFCOMM transport is only supported on Linux")
}

// ListenRFCOMM is only supported on Linux via BlueZ/AF_BLUETOOTH.
func ListenRFCOMM(ctx context.Context, uuidStr string, onConn func(net.Conn)) (func(), error) {
	return nil, errors.New("Bluetooth RFCOMM server is only supported on Linux")
}
