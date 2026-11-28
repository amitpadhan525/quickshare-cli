//go:build linux

package ble

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/prop"
)

type gattObjectManager struct {
	objects map[dbus.ObjectPath]map[string]map[string]dbus.Variant
}

func (m *gattObjectManager) GetManagedObjects() (map[dbus.ObjectPath]map[string]map[string]dbus.Variant, *dbus.Error) {
	return m.objects, nil
}

type slot0Char struct {
	data   []byte
	onRead func(devPath dbus.ObjectPath)
}

func (c *slot0Char) ReadValue(options map[string]dbus.Variant) ([]byte, *dbus.Error) {
	var offset uint16
	if v, ok := options["offset"]; ok {
		if o, ok := v.Value().(uint16); ok {
			offset = o
		}
	}
	if offset == 0 && c.onRead != nil {
		var devPath dbus.ObjectPath
		if dv, ok := options["device"]; ok {
			devPath, _ = dv.Value().(dbus.ObjectPath)
		}
		go c.onRead(devPath)
	}
	if int(offset) >= len(c.data) {
		return []byte{}, nil
	}
	out := make([]byte, len(c.data)-int(offset))
	copy(out, c.data[offset:])
	return out, nil
}

type weaveWriteChar struct {
	mu  *sync.Mutex
	cur **weaveChanState
}

func (c *weaveWriteChar) WriteValue(value []byte, options map[string]dbus.Variant) *dbus.Error {
	var devPath string
	if dv, ok := options["device"]; ok {
		if p, ok := dv.Value().(dbus.ObjectPath); ok {
			devPath = string(p)
		}
	}
	c.mu.Lock()
	ch := *c.cur
	c.mu.Unlock()
	if ch != nil {
		pkt := weaveIncomingPkt{
			peerPath: devPath,
			data:     append([]byte(nil), value...),
		}
		select {
		case ch.rxCh <- pkt:
		default:
		}
	}
	return nil
}

type weaveChanState struct {
	rxCh   chan weaveIncomingPkt
	stopCh chan struct{}
	once   sync.Once
}

func newWeaveChanState() *weaveChanState {
	return &weaveChanState{
		rxCh:   make(chan weaveIncomingPkt, 64),
		stopCh: make(chan struct{}),
	}
}

func (w *weaveChanState) close() {
	w.once.Do(func() { close(w.stopCh) })
}

type weaveNotifyChar struct {
	mu         sync.Mutex
	props      *prop.Properties
	curChan    **weaveChanState
	chanMu     *sync.Mutex
	activeDone chan struct{}
	onConn     func(net.Conn)
	onEnd      func(devPath dbus.ObjectPath)
}

func (c *weaveNotifyChar) StartNotify() *dbus.Error {
	if c.onConn == nil {
		return nil
	}
	if c.props != nil {
		c.props.SetMust(bluezGattChrIface, "Notifying", true)
	}

	// Evict any lingering session so a reconnecting phone never parks behind an old stream.
	c.chanMu.Lock()
	prev := *c.curChan
	if prev != nil {
		prev.close()
	}
	prevDone := c.activeDone
	next := newWeaveChanState()
	doneCh := make(chan struct{})
	*c.curChan = next
	c.activeDone = doneCh
	c.chanMu.Unlock()

	if prevDone != nil {
		select {
		case <-prevDone:
		case <-time.After(1500 * time.Millisecond):
		}
	}

	notifyFn := func(pkt []byte) error {
		if c.props == nil {
			return fmt.Errorf("weave notify props nil")
		}
		cp := append([]byte(nil), pkt...)
		if err := c.props.Set(bluezGattChrIface, "Value", dbus.MakeVariant(cp)); err != nil {
			return fmt.Errorf("emit weave Value notification: %v", err)
		}
		return nil
	}

	go func() {
		defer close(doneCh)
		runWeaveSession(next.stopCh, next.rxCh, notifyFn, c.onConn, func(peerPath string) {
			if c.onEnd != nil {
				c.onEnd(dbus.ObjectPath(peerPath))
			}
		})
	}()
	return nil
}

func (c *weaveNotifyChar) StopNotify() *dbus.Error {
	if c.props != nil {
		c.props.SetMust(bluezGattChrIface, "Notifying", false)
	}
	c.chanMu.Lock()
	cur := *c.curChan
	if cur != nil {
		cur.close()
		*c.curChan = nil
	}
	c.chanMu.Unlock()
	return nil
}

func exportReceiverGattApp(
	conn *dbus.Conn,
	appRoot, svcPath, chrPath dbus.ObjectPath,
	slot0Data []byte,
	onPeerDone func(dbus.ObjectPath),
	onWeaveConn func(net.Conn),
) error {
	svcUUID := strings.ToLower(QuickShareUUID)
	chrUUID := strings.ToLower(Slot0CharUUID)

	chr0 := &slot0Char{data: slot0Data, onRead: onPeerDone}
	if err := conn.Export(chr0, chrPath, bluezGattChrIface); err != nil {
		return err
	}
	chr0Props := map[string]map[string]*prop.Prop{
		bluezGattChrIface: {
			"UUID":    {Value: chrUUID, Writable: false, Emit: prop.EmitTrue},
			"Service": {Value: svcPath, Writable: false, Emit: prop.EmitTrue},
			"Flags":   {Value: []string{"read"}, Writable: false, Emit: prop.EmitTrue},
		},
	}
	if _, err := prop.Export(conn, chrPath, chr0Props); err != nil {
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

	objects := map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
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
	}

	if onWeaveConn != nil {
		wrPath := dbus.ObjectPath(fmt.Sprintf("%s/char1", svcPath))
		ntPath := dbus.ObjectPath(fmt.Sprintf("%s/char2", svcPath))

		var chanMu sync.Mutex
		var curChan *weaveChanState

		wrChr := &weaveWriteChar{mu: &chanMu, cur: &curChan}

		if err := conn.Export(wrChr, wrPath, bluezGattChrIface); err != nil {
			return err
		}
		wrProps := map[string]map[string]*prop.Prop{
			bluezGattChrIface: {
				"UUID":    {Value: strings.ToLower(WeaveToPeripheralUUID), Writable: false, Emit: prop.EmitTrue},
				"Service": {Value: svcPath, Writable: false, Emit: prop.EmitTrue},
				// Write-with-response only per open-quickshare: guarantees ordered delivery from Android.
				"Flags": {Value: []string{"write"}, Writable: false, Emit: prop.EmitTrue},
			},
		}
		if _, err := prop.Export(conn, wrPath, wrProps); err != nil {
			return err
		}

		ntChr := &weaveNotifyChar{
			curChan: &curChan,
			chanMu:  &chanMu,
			onConn:  onWeaveConn,
			onEnd:   onPeerDone,
		}
		if err := conn.Export(ntChr, ntPath, bluezGattChrIface); err != nil {
			return err
		}
		ntPropsSpec := map[string]map[string]*prop.Prop{
			bluezGattChrIface: {
				"UUID":      {Value: strings.ToLower(WeaveFromPeripheralUUID), Writable: false, Emit: prop.EmitTrue},
				"Service":   {Value: svcPath, Writable: false, Emit: prop.EmitTrue},
				"Flags":     {Value: []string{"notify", "indicate"}, Writable: false, Emit: prop.EmitTrue},
				"Notifying": {Value: false, Writable: false, Emit: prop.EmitTrue},
				"Value":     {Value: []byte{}, Writable: false, Emit: prop.EmitTrue},
			},
		}
		exportedProps, err := prop.Export(conn, ntPath, ntPropsSpec)
		if err != nil {
			return err
		}
		ntChr.props = exportedProps

		objects[wrPath] = map[string]map[string]dbus.Variant{
			bluezGattChrIface: {
				"UUID":    dbus.MakeVariant(strings.ToLower(WeaveToPeripheralUUID)),
				"Service": dbus.MakeVariant(svcPath),
				"Flags":   dbus.MakeVariant([]string{"write"}),
			},
		}
		objects[ntPath] = map[string]map[string]dbus.Variant{
			bluezGattChrIface: {
				"UUID":      dbus.MakeVariant(strings.ToLower(WeaveFromPeripheralUUID)),
				"Service":   dbus.MakeVariant(svcPath),
				"Flags":     dbus.MakeVariant([]string{"notify", "indicate"}),
				"Notifying": dbus.MakeVariant(false),
				"Value":     dbus.MakeVariant([]byte{}),
			},
		}
	}

	om := &gattObjectManager{objects: objects}
	return conn.Export(om, appRoot, dbusObjMgrIface)
}
