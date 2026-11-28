//go:build !linux

package ble

import (
	"context"
	"errors"
	"net"

	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
)

// ScannedPeer describes a Quick Share endpoint discovered via BLE 0xFEF3.
type ScannedPeer struct {
	EndpointID     string
	EndpointInfo   *protocol.EndpointInfo
	BTAddr         [6]byte
	HasBTAddr      bool
	BTAddrExplicit bool
	BLEAddr        [6]byte
	BLEAddrType    string
	HasBLEAddr     bool
	BLEPSM         uint16
	BLEPath        string
	Live           bool
}

// ReceiverAdvOptions configures BLE 0xFEF3 receiver advertising and Weave GATT socket callbacks.
type ReceiverAdvOptions struct {
	PSM          uint16
	IncludeBTMAC bool
	OnWeaveConn  func(net.Conn)
}

// StartFastInit is only implemented via BlueZ D-Bus on Linux.
func StartFastInit(ctx context.Context) (func(), error) {
	return nil, errors.New("BLE FastInit wake-up is only supported on Linux")
}

// StartReceiverAdvert is only implemented via BlueZ D-Bus on Linux.
func StartReceiverAdvert(ctx context.Context, endpointID string, info *protocol.EndpointInfo) (func(), error) {
	return nil, errors.New("BLE receiver advertising is only supported on Linux")
}

// StartReceiverAdvertWithPSM is only implemented via BlueZ D-Bus on Linux.
func StartReceiverAdvertWithPSM(ctx context.Context, endpointID string, info *protocol.EndpointInfo, psm uint16) (func(), []byte, error) {
	return nil, nil, errors.New("BLE receiver advertising is only supported on Linux")
}

// StartReceiverAdvertWithOptions is only implemented via BlueZ D-Bus on Linux.
func StartReceiverAdvertWithOptions(ctx context.Context, endpointID string, info *protocol.EndpointInfo, opts ReceiverAdvOptions) (func(), []byte, error) {
	return nil, nil, errors.New("BLE receiver advertising is only supported on Linux")
}

// ScanPeers is only implemented via BlueZ D-Bus on Linux.
func ScanPeers(ctx context.Context, selfEndpointID string, onPeer func(ScannedPeer)) error {
	return errors.New("BLE scanning is only supported on Linux")
}

// LocalAdapterMAC is only implemented via BlueZ D-Bus on Linux.
func LocalAdapterMAC() ([6]byte, bool) {
	return [6]byte{}, false
}
