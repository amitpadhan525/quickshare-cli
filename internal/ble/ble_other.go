//go:build !linux

package ble

import (
	"context"
	"errors"

	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
)

// StartFastInit is only implemented via BlueZ D-Bus on Linux.
func StartFastInit(ctx context.Context) (func(), error) {
	return nil, errors.New("BLE FastInit wake-up is only supported on Linux")
}

// StartReceiverAdvert is only implemented via BlueZ D-Bus on Linux.
func StartReceiverAdvert(ctx context.Context, endpointID string, info *protocol.EndpointInfo) (func(), error) {
	return nil, errors.New("BLE receiver advertising is only supported on Linux")
}
