//go:build linux

package ble

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/prop"
)

const (
	bluezService      = "org.bluez"
	bluezRootPath     = dbus.ObjectPath("/")
	dbusObjMgrIface   = "org.freedesktop.DBus.ObjectManager"
	dbusPropsIface    = "org.freedesktop.DBus.Properties"
	bluezAdapterIface = "org.bluez.Adapter1"
	bluezDeviceIface  = "org.bluez.Device1"
	bluezAdvMgrIface  = "org.bluez.LEAdvertisingManager1"
	bluezAdvIface     = "org.bluez.LEAdvertisement1"
	bluezGattMgrIface = "org.bluez.GattManager1"
	bluezGattSvcIface = "org.bluez.GattService1"
	bluezGattChrIface = "org.bluez.GattCharacteristic1"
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
}

type slot0CacheEntry struct {
	slot0   []byte
	pubMAC  [6]byte
	expires time.Time
}

var (
	advSeq     atomic.Uint64
	slot0Mu    sync.Mutex
	slot0Cache = make(map[string]slot0CacheEntry)
)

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
	stop, _, err := StartReceiverAdvertWithPSM(ctx, endpointID, info, 0)
	return stop, err
}

// StartReceiverAdvertWithPSM publishes this device as a Quick Share 0xFEF3 BLE receiver
// optionally advertising an LE CoC L2CAP PSM for offline connections, returning the cleanup
// function and raw Slot-0 advertisement bytes.
func StartReceiverAdvertWithPSM(ctx context.Context, endpointID string, info *protocol.EndpointInfo, psm uint16) (func(), []byte, error) {
	conn, adapterPath, maxLen, err := findBluezAdapter()
	if err != nil {
		return nil, nil, err
	}

	btMAC, _ := LocalAdapterMAC()
	fullSD, err := ReceiverServiceDataWithPSM(endpointID, info, btMAC, psm)
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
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
	// Keep extended=false (0x41) on the connectable peripheral header so Android/Samsung phones
	// read Slot-0 GATT directly on this RPA MAC rather than waiting for an extended packet on a separate MAC.
	hdrSD := ReceiverHeaderWithPSM(fullSD, false, psm)
	hdrErr := registerAdv("hdr", hdrType, hdrSD)
	if !extOK && hdrErr != nil {
		if appRegistered {
			_ = mgr.Call(bluezGattMgrIface+".UnregisterApplication", 0, appRoot).Err
		}
		_ = conn.Close()
		return nil, nil, fmt.Errorf("register 0xFEF3 BLE receiver advertisement: %w", hdrErr)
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
	return stop, fullSD, nil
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

// LocalAdapterMAC returns the powered BlueZ adapter's BR/EDR MAC address.
func LocalAdapterMAC() ([6]byte, bool) {
	conn, adapterPath, _, err := findBluezAdapter()
	if err != nil {
		return [6]byte{}, false
	}
	defer conn.Close()
	v, err := conn.Object(bluezService, adapterPath).GetProperty(bluezAdapterIface + ".Address")
	if err != nil {
		return [6]byte{}, false
	}
	s, _ := v.Value().(string)
	mac, ok := parseMACString(s)
	return mac, ok
}

func parseMACString(s string) ([6]byte, bool) {
	parts := strings.Split(strings.TrimSpace(s), ":")
	if len(parts) != 6 {
		return [6]byte{}, false
	}
	var out [6]byte
	for i, p := range parts {
		b, err := strconv.ParseUint(p, 16, 8)
		if err != nil {
			return [6]byte{}, false
		}
		out[i] = byte(b)
	}
	return out, out != ([6]byte{})
}

// ScanPeers scans via BlueZ LE discovery for nearby Quick Share 0xFEF3 devices
// (decoding full advertisements or fetching Slot-0 over GATT for 15-byte headers).
func ScanPeers(ctx context.Context, selfEndpointID string, onPeer func(ScannedPeer)) error {
	conn, adapterPath, _, err := findBluezAdapter()
	if err != nil {
		return err
	}
	defer conn.Close()

	sigCh := make(chan *dbus.Signal, 64)
	conn.Signal(sigCh)
	_ = conn.AddMatchSignal(dbus.WithMatchInterface(dbusObjMgrIface), dbus.WithMatchMember("InterfacesAdded"))
	_ = conn.AddMatchSignal(dbus.WithMatchInterface(dbusPropsIface), dbus.WithMatchMember("PropertiesChanged"), dbus.WithMatchArg(0, bluezDeviceIface))

	adapter := conn.Object(bluezService, adapterPath)
	filter := map[string]dbus.Variant{
		"Transport":     dbus.MakeVariant("le"),
		"DuplicateData": dbus.MakeVariant(true),
	}
	if call := adapter.CallWithContext(ctx, bluezAdapterIface+".SetDiscoveryFilter", 0, filter); call.Err != nil {
		_ = adapter.CallWithContext(ctx, bluezAdapterIface+".SetDiscoveryFilter", 0, map[string]dbus.Variant{
			"Transport": dbus.MakeVariant("le"),
		})
	}
	if call := adapter.CallWithContext(ctx, bluezAdapterIface+".StartDiscovery", 0); call.Err != nil {
		return fmt.Errorf("start BLE discovery: %w", call.Err)
	}
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
		defer cancel()
		_ = adapter.CallWithContext(stopCtx, bluezAdapterIface+".StopDiscovery", 0).Err
	}()

	var mu sync.Mutex
	var gattWG sync.WaitGroup
	gattBusy := make(map[dbus.ObjectPath]bool)
	emittedHash := make(map[dbus.ObjectPath]string)
	defer func() {
		done := make(chan struct{})
		go func() {
			gattWG.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(500 * time.Millisecond):
		}
	}()

	handleServiceData := func(devPath dbus.ObjectPath, svcData map[string]dbus.Variant, addrStr, addrType string) {
		rawVar, ok := svcData[QuickShareUUID]
		if !ok {
			rawVar, ok = svcData[strings.ToUpper(QuickShareUUID)]
		}
		if !ok {
			return
		}
		raw, ok := rawVar.Value().([]byte)
		if !ok || len(raw) == 0 {
			return
		}
		sigKey := fmt.Sprintf("%x", raw)
		mu.Lock()
		prev := emittedHash[devPath]
		if prev == sigKey {
			mu.Unlock()
			return
		}
		emittedHash[devPath] = sigKey
		mu.Unlock()

		bleMAC, hasBLEMAC := parseMACString(addrStr)
		if len(raw) >= 24 {
			if parsed, err := ParseReceiverServiceData(raw); err == nil && parsed.EndpointID != selfEndpointID {
				sp := ScannedPeer{
					EndpointID:     parsed.EndpointID,
					EndpointInfo:   parsed.EndpointInfo,
					BTAddr:         parsed.BTAddr,
					HasBTAddr:      parsed.HasBTAddr,
					BTAddrExplicit: parsed.HasBTAddr,
					BLEAddr:        bleMAC,
					BLEAddrType:    addrType,
					HasBLEAddr:     hasBLEMAC,
					BLEPSM:         parsed.BLEPSM,
					BLEPath:        string(devPath),
				}
				if !sp.HasBTAddr && addrType == "public" && hasBLEMAC {
					sp.BTAddr = bleMAC
					sp.HasBTAddr = true
				}
				onPeer(sp)
				return
			}
		}

		if hdrPSM, ok := ParseHeaderPSM(raw); ok {
			cacheKey := string(devPath) + ":" + sigKey
			slot0Mu.Lock()
			cached, hit := slot0Cache[cacheKey]
			if hit && time.Now().After(cached.expires) {
				delete(slot0Cache, cacheKey)
				hit = false
			}
			slot0Mu.Unlock()
			if hit {
				if parsed, err := ParseReceiverServiceData(cached.slot0); err == nil && parsed.EndpointID != selfEndpointID {
					psm := parsed.BLEPSM
					if psm == 0 {
						psm = hdrPSM
					}
					sp := ScannedPeer{
						EndpointID:     parsed.EndpointID,
						EndpointInfo:   parsed.EndpointInfo,
						BTAddr:         parsed.BTAddr,
						HasBTAddr:      parsed.HasBTAddr,
						BTAddrExplicit: parsed.HasBTAddr,
						BLEAddr:        bleMAC,
						BLEAddrType:    addrType,
						HasBLEAddr:     hasBLEMAC,
						BLEPSM:         psm,
						BLEPath:        string(devPath),
					}
					if !sp.HasBTAddr && cached.pubMAC != ([6]byte{}) {
						sp.BTAddr = cached.pubMAC
						sp.HasBTAddr = true
					}
					onPeer(sp)
					return
				}
			}

			mu.Lock()
			if gattBusy[devPath] {
				mu.Unlock()
				return
			}
			gattBusy[devPath] = true
			mu.Unlock()

			gattWG.Add(1)
			go func() {
				defer gattWG.Done()
				defer func() {
					mu.Lock()
					delete(gattBusy, devPath)
					mu.Unlock()
				}()
				slot0, pubMAC, err := readSlot0OverGATT(ctx, conn, devPath)
				if err != nil {
					return
				}
				slot0Mu.Lock()
				slot0Cache[cacheKey] = slot0CacheEntry{
					slot0:   append([]byte(nil), slot0...),
					pubMAC:  pubMAC,
					expires: time.Now().Add(20 * time.Second),
				}
				slot0Mu.Unlock()
				parsed, err := ParseReceiverServiceData(slot0)
				if err != nil || parsed.EndpointID == selfEndpointID {
					return
				}
				psm := parsed.BLEPSM
				if psm == 0 {
					psm = hdrPSM
				}
				sp := ScannedPeer{
					EndpointID:     parsed.EndpointID,
					EndpointInfo:   parsed.EndpointInfo,
					BTAddr:         parsed.BTAddr,
					HasBTAddr:      parsed.HasBTAddr,
					BTAddrExplicit: parsed.HasBTAddr,
					BLEAddr:        bleMAC,
					BLEAddrType:    addrType,
					HasBLEAddr:     hasBLEMAC,
					BLEPSM:         psm,
					BLEPath:        string(devPath),
				}
				if !sp.HasBTAddr && pubMAC != ([6]byte{}) {
					sp.BTAddr = pubMAC
					sp.HasBTAddr = true
				}
				onPeer(sp)
			}()
		}
	}

	// Inspect already-cached BlueZ Device1 objects.
	var managed map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if err := conn.Object(bluezService, bluezRootPath).CallWithContext(ctx, dbusObjMgrIface+".GetManagedObjects", 0).Store(&managed); err == nil {
		for p, ifaces := range managed {
			if props, ok := ifaces[bluezDeviceIface]; ok {
				if sd, ok := props["ServiceData"].Value().(map[string]dbus.Variant); ok {
					addrStr, _ := props["Address"].Value().(string)
					addrType, _ := props["AddressType"].Value().(string)
					handleServiceData(p, sd, addrStr, addrType)
				}
			}
		}
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case sig, ok := <-sigCh:
			if !ok || sig == nil {
				return nil
			}
			switch sig.Name {
			case dbusObjMgrIface + ".InterfacesAdded":
				if len(sig.Body) >= 2 {
					devPath, _ := sig.Body[0].(dbus.ObjectPath)
					ifaces, _ := sig.Body[1].(map[string]map[string]dbus.Variant)
					if props, ok := ifaces[bluezDeviceIface]; ok {
						if sd, ok := props["ServiceData"].Value().(map[string]dbus.Variant); ok {
							addrStr, _ := props["Address"].Value().(string)
							addrType, _ := props["AddressType"].Value().(string)
							handleServiceData(devPath, sd, addrStr, addrType)
						}
					}
				}
			case dbusPropsIface + ".PropertiesChanged":
				if len(sig.Body) >= 2 {
					ifaceName, _ := sig.Body[0].(string)
					if ifaceName != bluezDeviceIface {
						continue
					}
					changed, _ := sig.Body[1].(map[string]dbus.Variant)
					if sdVar, ok := changed["ServiceData"]; ok {
						if sd, ok := sdVar.Value().(map[string]dbus.Variant); ok {
							dev := conn.Object(bluezService, sig.Path)
							addrStr := ""
							addrType := ""
							if v, err := dev.GetProperty(bluezDeviceIface + ".Address"); err == nil {
								addrStr, _ = v.Value().(string)
							}
							if v, err := dev.GetProperty(bluezDeviceIface + ".AddressType"); err == nil {
								addrType, _ = v.Value().(string)
							}
							handleServiceData(sig.Path, sd, addrStr, addrType)
						}
					}
				}
			}
		}
	}
}

func readSlot0OverGATT(parentCtx context.Context, conn *dbus.Conn, devPath dbus.ObjectPath) ([]byte, [6]byte, error) {
	ctx, cancel := context.WithTimeout(parentCtx, 3*time.Second)
	defer cancel()

	// Watch PropertiesChanged on devPath so ServicesResolved wakes us immediately instead of 150ms polling.
	propConn, pErr := dbus.SystemBusPrivate()
	var propCh chan *dbus.Signal
	if pErr == nil {
		if propConn.Auth(nil) == nil && propConn.Hello() == nil {
			propCh = make(chan *dbus.Signal, 16)
			propConn.Signal(propCh)
			_ = propConn.AddMatchSignal(
				dbus.WithMatchInterface(dbusPropsIface),
				dbus.WithMatchMember("PropertiesChanged"),
				dbus.WithMatchObjectPath(devPath),
				dbus.WithMatchArg(0, bluezDeviceIface),
			)
		} else {
			_ = propConn.Close()
			propConn = nil
		}
	}
	if propConn != nil {
		defer propConn.Close()
	}

	dev := conn.Object(bluezService, devPath)
	if call := dev.CallWithContext(ctx, bluezDeviceIface+".Connect", 0); call.Err != nil {
		return nil, [6]byte{}, call.Err
	}
	defer func() {
		dCtx, dCancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		defer dCancel()
		_ = dev.CallWithContext(dCtx, bluezDeviceIface+".Disconnect", 0).Err
	}()

	var pubMAC [6]byte
	if v, err := dev.GetProperty(bluezDeviceIface + ".AddressType"); err == nil {
		if at, _ := v.Value().(string); at == "public" {
			if av, err := dev.GetProperty(bluezDeviceIface + ".Address"); err == nil {
				if s, ok := av.Value().(string); ok {
					pubMAC, _ = parseMACString(s)
				}
			}
		}
	}

	resolved := false
	if v, err := dev.GetProperty(bluezDeviceIface + ".ServicesResolved"); err == nil {
		resolved, _ = v.Value().(bool)
	}
	if !resolved {
		tick := time.NewTicker(120 * time.Millisecond)
		defer tick.Stop()
		for !resolved {
			select {
			case <-ctx.Done():
				return nil, pubMAC, ctx.Err()
			case sig, ok := <-propCh:
				if ok && sig != nil && len(sig.Body) >= 2 {
					if changed, ok := sig.Body[1].(map[string]dbus.Variant); ok {
						if v, ok := changed["ServicesResolved"]; ok {
							if r, _ := v.Value().(bool); r {
								resolved = true
							}
						}
					}
				}
			case <-tick.C:
				if v, err := dev.GetProperty(bluezDeviceIface + ".ServicesResolved"); err == nil {
					if r, _ := v.Value().(bool); r {
						resolved = true
					}
				}
			}
		}
	}

	var managed map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if err := conn.Object(bluezService, bluezRootPath).CallWithContext(ctx, dbusObjMgrIface+".GetManagedObjects", 0).Store(&managed); err != nil {
		return nil, pubMAC, err
	}
	prefix := string(devPath) + "/"
	for p, ifaces := range managed {
		if !strings.HasPrefix(string(p), prefix) {
			continue
		}
		chrProps, ok := ifaces[bluezGattChrIface]
		if !ok {
			continue
		}
		uuid, _ := chrProps["UUID"].Value().(string)
		if !strings.EqualFold(uuid, Slot0CharUUID) {
			continue
		}
		var out []byte
		if err := conn.Object(bluezService, p).CallWithContext(ctx, bluezGattChrIface+".ReadValue", 0, map[string]dbus.Variant{}).Store(&out); err != nil {
			return nil, pubMAC, err
		}
		return out, pubMAC, nil
	}
	return nil, pubMAC, errors.New("Slot-0 GATT characteristic not found")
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
