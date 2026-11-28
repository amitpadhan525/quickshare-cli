//go:build linux

package ble

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/prop"
)

const (
	bluezService      = "org.bluez"
	bluezRootPath     = dbus.ObjectPath("/")
	dbusObjMgrIface   = "org.freedesktop.DBus.ObjectManager"
	bluezAdapterIface = "org.bluez.Adapter1"
	bluezAdvMgrIface  = "org.bluez.LEAdvertisingManager1"
	bluezAdvIface     = "org.bluez.LEAdvertisement1"
	bluezGattMgrIface = "org.bluez.GattManager1"
	bluezGattSvcIface = "org.bluez.GattService1"
	bluezGattChrIface = "org.bluez.GattCharacteristic1"
)

var advSeq atomic.Uint64

// StartFastInit broadcasts the Google/Samsung 0xFE2C FastInit BLE packet via BlueZ
// so nearby Samsung Galaxy and Android phones wake up Quick Share mDNS discovery.
func StartFastInit(ctx context.Context) (func(), error) {
	conn, adapterPath, maxLen, err := findBluezAdapter()
	if err != nil {
		return nil, err
	}
	_ = maxLen

	id := advSeq.Add(1)
	advPath := dbus.ObjectPath(fmt.Sprintf("/com/quickshare/fastinit/%d", id))
	svcData := map[string]dbus.Variant{
		FastInitUUID: dbus.MakeVariant(FastInitPayload()),
	}

	// Omit ServiceUUIDs so Flags (3B) + ServiceData (28B) stays at 31 bytes (legacy BLE ADV),
	// rather than 35 bytes which forces BLE 5.0 Extended Advertising that many phones ignore.
	adv := &leAdvertisement{
		advType:     "broadcast",
		serviceData: svcData,
	}
	if err := exportAdvertisement(conn, advPath, adv); err != nil {
		_ = conn.Close()
		return nil, err
	}

	mgr := conn.Object(bluezService, adapterPath)
	call := mgr.CallWithContext(ctx, bluezAdvMgrIface+".RegisterAdvertisement", 0, advPath, map[string]dbus.Variant{})
	if call.Err != nil {
		_ = conn.Export(nil, advPath, bluezAdvIface)
		_ = conn.Export(nil, advPath, "org.freedesktop.DBus.Properties")
		_ = conn.Close()
		return nil, fmt.Errorf("register 0xFE2C BLE advertisement: %w", call.Err)
	}

	var once sync.Once
	doneCh := make(chan struct{})
	stop := func() {
		once.Do(func() {
			close(doneCh)
			_ = mgr.Call(bluezAdvMgrIface+".UnregisterAdvertisement", 0, advPath).Err
			_ = conn.Export(nil, advPath, bluezAdvIface)
			_ = conn.Export(nil, advPath, "org.freedesktop.DBus.Properties")
			_ = conn.Close()
		})
	}
	go func() {
		select {
		case <-ctx.Done():
			stop()
		case <-doneCh:
		}
	}()
	return stop, nil
}

// StartReceiverAdvert publishes this device as a Quick Share 0xFEF3 BLE receiver
// (extended broadcast when controller supports it + GATT Slot-0 header fallback)
// so Samsung Share Sheets list this machine reliably alongside mDNS.
func StartReceiverAdvert(ctx context.Context, endpointID string, info *protocol.EndpointInfo) (func(), error) {
	conn, adapterPath, maxLen, err := findBluezAdapter()
	if err != nil {
		return nil, err
	}

	fullSD, err := ReceiverServiceData(endpointID, info)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}

	id := advSeq.Add(1)
	appRoot := dbus.ObjectPath(fmt.Sprintf("/com/quickshare/gatt/%d", id))
	svcPath := dbus.ObjectPath(fmt.Sprintf("%s/service0", appRoot))
	chrPath := dbus.ObjectPath(fmt.Sprintf("%s/service0/char0", appRoot))

	appRegistered := false
	mgr := conn.Object(bluezService, adapterPath)
	if err := exportSlot0GattApp(conn, appRoot, svcPath, chrPath, fullSD); err == nil {
		if call := mgr.CallWithContext(ctx, bluezGattMgrIface+".RegisterApplication", 0, appRoot, map[string]dbus.Variant{}); call.Err == nil {
			appRegistered = true
		}
	}

	var advPaths []dbus.ObjectPath
	registerAdv := func(suffix string, advType string, sd []byte) error {
		advPath := dbus.ObjectPath(fmt.Sprintf("/com/quickshare/rx/%d/%s", id, suffix))
		adv := &leAdvertisement{
			advType:      advType,
			serviceUUIDs: []string{QuickShareUUID},
			serviceData: map[string]dbus.Variant{
				QuickShareUUID: dbus.MakeVariant(sd),
			},
		}
		if err := exportAdvertisement(conn, advPath, adv); err != nil {
			return err
		}
		call := mgr.CallWithContext(ctx, bluezAdvMgrIface+".RegisterAdvertisement", 0, advPath, map[string]dbus.Variant{})
		if call.Err != nil {
			_ = conn.Export(nil, advPath, bluezAdvIface)
			_ = conn.Export(nil, advPath, "org.freedesktop.DBus.Properties")
			return call.Err
		}
		advPaths = append(advPaths, advPath)
		return nil
	}

	extOK := false
	if maxLen == 0 || int(maxLen) >= len(fullSD)+10 {
		if err := registerAdv("ext", "broadcast", fullSD); err == nil {
			extOK = true
		}
	}

	hdrType := "broadcast"
	if appRegistered {
		hdrType = "peripheral"
	}
	hdrSD := ReceiverHeader(fullSD, extOK)
	hdrErr := registerAdv("hdr", hdrType, hdrSD)
	if !extOK && hdrErr != nil {
		if appRegistered {
			_ = mgr.Call(bluezGattMgrIface+".UnregisterApplication", 0, appRoot).Err
		}
		_ = conn.Close()
		return nil, fmt.Errorf("register 0xFEF3 BLE receiver advertisement: %w", hdrErr)
	}

	var once sync.Once
	doneCh := make(chan struct{})
	stop := func() {
		once.Do(func() {
			close(doneCh)
			for _, ap := range advPaths {
				_ = mgr.Call(bluezAdvMgrIface+".UnregisterAdvertisement", 0, ap).Err
				_ = conn.Export(nil, ap, bluezAdvIface)
				_ = conn.Export(nil, ap, "org.freedesktop.DBus.Properties")
			}
			if appRegistered {
				_ = mgr.Call(bluezGattMgrIface+".UnregisterApplication", 0, appRoot).Err
			}
			_ = conn.Close()
		})
	}
	go func() {
		select {
		case <-ctx.Done():
			stop()
		case <-doneCh:
		}
	}()
	return stop, nil
}

func findBluezAdapter() (*dbus.Conn, dbus.ObjectPath, byte, error) {
	conn, err := dbus.SystemBusPrivate()
	if err != nil {
		return nil, "", 0, fmt.Errorf("connect system D-Bus: %w", err)
	}
	if err := conn.Auth(nil); err != nil {
		_ = conn.Close()
		return nil, "", 0, fmt.Errorf("authenticate system D-Bus: %w", err)
	}
	if err := conn.Hello(); err != nil {
		_ = conn.Close()
		return nil, "", 0, fmt.Errorf("hello system D-Bus: %w", err)
	}
	var managed map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	obj := conn.Object(bluezService, bluezRootPath)
	if err := obj.Call(dbusObjMgrIface+".GetManagedObjects", 0).Store(&managed); err != nil {
		_ = conn.Close()
		return nil, "", 0, fmt.Errorf("query BlueZ adapters: %w", err)
	}

	var paths []dbus.ObjectPath
	for p, ifaces := range managed {
		if _, ok := ifaces[bluezAdapterIface]; !ok {
			continue
		}
		if _, ok := ifaces[bluezAdvMgrIface]; !ok {
			continue
		}
		paths = append(paths, p)
	}
	if len(paths) == 0 {
		_ = conn.Close()
		return nil, "", 0, errors.New("no Bluetooth LE adapter found")
	}
	sort.Slice(paths, func(i, j int) bool { return paths[i] < paths[j] })

	for _, p := range paths {
		ifaces := managed[p]
		adapterProps := ifaces[bluezAdapterIface]
		powered, _ := adapterProps["Powered"].Value().(bool)
		if !powered {
			continue
		}
		advMgrProps := ifaces[bluezAdvMgrIface]
		var maxAdvLen byte
		if caps, ok := advMgrProps["SupportedCapabilities"].Value().(map[string]dbus.Variant); ok {
			if v, ok := caps["MaxAdvLen"].Value().(byte); ok {
				maxAdvLen = v
			}
		}
		return conn, p, maxAdvLen, nil
	}

	_ = conn.Close()
	return nil, "", 0, errors.New("Bluetooth adapter is powered off")
}

type leAdvertisement struct {
	advType      string
	serviceUUIDs []string
	serviceData  map[string]dbus.Variant
}

func (a *leAdvertisement) Release() *dbus.Error {
	return nil
}

func exportAdvertisement(conn *dbus.Conn, path dbus.ObjectPath, adv *leAdvertisement) error {
	if err := conn.Export(adv, path, bluezAdvIface); err != nil {
		return err
	}
	propsSpec := map[string]map[string]*prop.Prop{
		bluezAdvIface: {
			"Type":         {Value: adv.advType, Writable: false, Emit: prop.EmitTrue},
			"ServiceUUIDs": {Value: adv.serviceUUIDs, Writable: false, Emit: prop.EmitTrue},
			"ServiceData":  {Value: adv.serviceData, Writable: false, Emit: prop.EmitTrue},
		},
	}
	_, err := prop.Export(conn, path, propsSpec)
	return err
}

type gattObjectManager struct {
	objects map[dbus.ObjectPath]map[string]map[string]dbus.Variant
}

func (m *gattObjectManager) GetManagedObjects() (map[dbus.ObjectPath]map[string]map[string]dbus.Variant, *dbus.Error) {
	return m.objects, nil
}

type slot0Char struct {
	data []byte
}

func (c *slot0Char) ReadValue(options map[string]dbus.Variant) ([]byte, *dbus.Error) {
	var offset uint16
	if v, ok := options["offset"]; ok {
		if o, ok := v.Value().(uint16); ok {
			offset = o
		}
	}
	if int(offset) >= len(c.data) {
		return []byte{}, nil
	}
	out := make([]byte, len(c.data)-int(offset))
	copy(out, c.data[offset:])
	return out, nil
}

func exportSlot0GattApp(conn *dbus.Conn, appRoot, svcPath, chrPath dbus.ObjectPath, slot0Data []byte) error {
	svcUUID := strings.ToLower(QuickShareUUID)
	chrUUID := strings.ToLower(Slot0CharUUID)

	chr := &slot0Char{data: slot0Data}
	if err := conn.Export(chr, chrPath, bluezGattChrIface); err != nil {
		return err
	}
	chrProps := map[string]map[string]*prop.Prop{
		bluezGattChrIface: {
			"UUID":    {Value: chrUUID, Writable: false, Emit: prop.EmitTrue},
			"Service": {Value: svcPath, Writable: false, Emit: prop.EmitTrue},
			"Flags":   {Value: []string{"read"}, Writable: false, Emit: prop.EmitTrue},
		},
	}
	if _, err := prop.Export(conn, chrPath, chrProps); err != nil {
		return err
	}

	svcProps := map[string]map[string]*prop.Prop{
		bluezGattSvcIface: {
			"UUID":    {Value: svcUUID, Writable: false, Emit: prop.EmitTrue},
			"Primary": {Value: true, Writable: false, Emit: prop.EmitTrue},
		},
	}
	if _, err := prop.Export(conn, svcPath, svcProps); err != nil {
		return err
	}

	om := &gattObjectManager{
		objects: map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
			svcPath: {
				bluezGattSvcIface: {
					"UUID":    dbus.MakeVariant(svcUUID),
					"Primary": dbus.MakeVariant(true),
				},
			},
			chrPath: {
				bluezGattChrIface: {
					"UUID":    dbus.MakeVariant(chrUUID),
					"Service": dbus.MakeVariant(svcPath),
					"Flags":   dbus.MakeVariant([]string{"read"}),
				},
			},
		},
	}
	return conn.Export(om, appRoot, dbusObjMgrIface)
}
