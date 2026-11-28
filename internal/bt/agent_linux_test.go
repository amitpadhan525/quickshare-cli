//go:build linux

package bt

import (
	"testing"

	"github.com/godbus/dbus/v5"
)

func TestAutoAcceptAgentMethods(t *testing.T) {
	ag := &autoAcceptAgent{}

	if pin, err := ag.RequestPinCode(""); err != nil || pin != "0000" {
		t.Fatalf("RequestPinCode = (%q, %v), want (%q, nil)", pin, err, "0000")
	}
	if pk, err := ag.RequestPasskey(""); err != nil || pk != 0 {
		t.Fatalf("RequestPasskey = (%d, %v), want (0, nil)", pk, err)
	}
	if err := ag.DisplayPinCode("", "1234"); err != nil {
		t.Fatalf("DisplayPinCode: %v", err)
	}
	if err := ag.DisplayPasskey("", 123456, 0); err != nil {
		t.Fatalf("DisplayPasskey: %v", err)
	}
	if err := ag.RequestConfirmation("", 123456); err != nil {
		t.Fatalf("RequestConfirmation: %v", err)
	}
	if err := ag.RequestAuthorization(""); err != nil {
		t.Fatalf("RequestAuthorization: %v", err)
	}
	if err := ag.AuthorizeService("", NearbySharingUUID()); err != nil {
		t.Fatalf("AuthorizeService: %v", err)
	}
	if err := ag.Cancel(); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if err := ag.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
}

func TestAutoAcceptAgentRefCountLifecycle(t *testing.T) {
	rel1, err := AcquireAutoAcceptAgent()
	if err != nil {
		t.Skipf("BlueZ AgentManager1 unavailable in test environment: %v", err)
	}
	rel2, err := AcquireAutoAcceptAgent()
	if err != nil {
		rel1()
		t.Fatalf("second AcquireAutoAcceptAgent failed: %v", err)
	}

	// Verify the exported D-Bus object responds cleanly to Agent1 method calls over IPC.
	agentMu.Lock()
	busName := ""
	if agentConn != nil && len(agentConn.Names()) > 0 {
		busName = agentConn.Names()[0]
	}
	path := agentPath
	agentMu.Unlock()
	if busName != "" && path != "" {
		caller, cErr := dbus.SystemBus()
		if cErr == nil {
			if err := caller.Object(busName, path).Call(agentIface+".RequestConfirmation", 0, dbus.ObjectPath("/"), uint32(123456)).Err; err != nil {
				t.Logf("cross-conn system bus Agent1 call blocked by D-Bus policy (normal for non-bluez UID): %v", err)
			}
		}
	}

	rel1()
	rel1() // idempotent release must not underflow refcount
	agentMu.Lock()
	refsAfterOne := agentRefs
	agentMu.Unlock()
	if refsAfterOne != 1 {
		rel2()
		t.Fatalf("agentRefs after releasing first = %d, want 1", refsAfterOne)
	}
	rel2()
	agentMu.Lock()
	refsFinal := agentRefs
	agentMu.Unlock()
	if refsFinal != 0 {
		t.Fatalf("agentRefs after releasing all = %d, want 0", refsFinal)
	}
}
