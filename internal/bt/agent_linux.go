//go:build linux

package bt

import (
	"fmt"
	"os"
	"sync"

	"github.com/godbus/dbus/v5"
)

const (
	bluezBusName      = "org.bluez"
	bluezManagerPath  = dbus.ObjectPath("/org/bluez")
	agentManagerIface = "org.bluez.AgentManager1"
	agentIface        = "org.bluez.Agent1"
)

var (
	agentMu   sync.Mutex
	agentRefs int
	agentConn *dbus.Conn
	agentPath dbus.ObjectPath
)

// AcquireAutoAcceptAgent registers a session-scoped NoInputNoOutput org.bluez.Agent1
// with BlueZ and requests it as the default agent so Bluetooth links (RFCOMM /
// BLE L2CAP) connect without desktop confirmation popups or failing on headless
// Linux installations. It is reference-counted and unregistered when the final
// release callback runs.
func AcquireAutoAcceptAgent() (func(), error) {
	agentMu.Lock()
	defer agentMu.Unlock()

	if agentRefs == 0 {
		conn, err := dbus.SystemBusPrivate()
		if err != nil {
			return nil, fmt.Errorf("agent system dbus: %w", err)
		}
		if err := conn.Auth(nil); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("agent dbus auth: %w", err)
		}
		if err := conn.Hello(); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("agent dbus hello: %w", err)
		}

		path := dbus.ObjectPath(fmt.Sprintf("/com/quickshare/agent/%d", os.Getpid()))
		ag := &autoAcceptAgent{conn: conn}
		if err := conn.Export(ag, path, agentIface); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("export bluez Agent1: %w", err)
		}

		mgr := conn.Object(bluezBusName, bluezManagerPath)
		if err := mgr.Call(agentManagerIface+".RegisterAgent", 0, path, "NoInputNoOutput").Store(); err != nil {
			_ = conn.Export(nil, path, agentIface)
			_ = conn.Close()
			return nil, fmt.Errorf("RegisterAgent: %w", err)
		}
		// Best-effort RequestDefaultAgent so our NoInputNoOutput agent overrides
		// interactive desktop agents (which cause confirmation prompts) while we run.
		_ = mgr.Call(agentManagerIface+".RequestDefaultAgent", 0, path).Store()

		agentConn = conn
		agentPath = path
	}

	agentRefs++
	var once sync.Once
	return func() {
		once.Do(releaseAutoAcceptAgent)
	}, nil
}

func releaseAutoAcceptAgent() {
	agentMu.Lock()
	defer agentMu.Unlock()

	if agentRefs <= 0 {
		return
	}
	agentRefs--
	if agentRefs > 0 || agentConn == nil {
		return
	}

	_ = agentConn.Object(bluezBusName, bluezManagerPath).
		Call(agentManagerIface+".UnregisterAgent", 0, agentPath).Store()
	_ = agentConn.Export(nil, agentPath, agentIface)
	_ = agentConn.Close()
	agentConn = nil
	agentPath = ""
}

// autoAcceptAgent implements org.bluez.Agent1 with NoInputNoOutput semantics,
// automatically authorizing incoming/outgoing Quick Share Bluetooth connections
// and Just-Works / numeric SSP requests while active.
type autoAcceptAgent struct {
	conn *dbus.Conn
}

func (a *autoAcceptAgent) trustDevice(device dbus.ObjectPath) {
	if a.conn == nil || device == "" {
		return
	}
	_ = a.conn.Object(bluezBusName, device).
		Call("org.freedesktop.DBus.Properties.Set", 0,
			"org.bluez.Device1", "Trusted", dbus.MakeVariant(true)).Store()
}

func (a *autoAcceptAgent) Release() *dbus.Error {
	return nil
}

func (a *autoAcceptAgent) RequestPinCode(device dbus.ObjectPath) (string, *dbus.Error) {
	a.trustDevice(device)
	return "0000", nil
}

func (a *autoAcceptAgent) DisplayPinCode(device dbus.ObjectPath, pincode string) *dbus.Error {
	return nil
}

func (a *autoAcceptAgent) RequestPasskey(device dbus.ObjectPath) (uint32, *dbus.Error) {
	a.trustDevice(device)
	return 0, nil
}

func (a *autoAcceptAgent) DisplayPasskey(device dbus.ObjectPath, passkey uint32, entered uint16) *dbus.Error {
	return nil
}

func (a *autoAcceptAgent) RequestConfirmation(device dbus.ObjectPath, passkey uint32) *dbus.Error {
	a.trustDevice(device)
	return nil
}

func (a *autoAcceptAgent) RequestAuthorization(device dbus.ObjectPath) *dbus.Error {
	a.trustDevice(device)
	return nil
}

func (a *autoAcceptAgent) AuthorizeService(device dbus.ObjectPath, uuid string) *dbus.Error {
	a.trustDevice(device)
	return nil
}

func (a *autoAcceptAgent) Cancel() *dbus.Error {
	return nil
}
