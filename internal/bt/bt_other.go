//go:build !linux

package bt

import (
	"context"
	"errors"
	"net"
)

// CachedDevice describes a Bluetooth device known to the local Bluetooth stack.
type CachedDevice struct {
	Name  string
	Addr  [6]byte
	UUIDs []string
}

// LookupCachedBTDevices returns known Bluetooth devices (Linux BlueZ only).
func LookupCachedBTDevices() []CachedDevice {
	return nil
}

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
