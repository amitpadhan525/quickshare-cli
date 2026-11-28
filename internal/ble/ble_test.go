package ble

import (
	"bytes"
	"testing"

	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
)

func TestFastInitPayload(t *testing.T) {
	p := FastInitPayload()
	if len(p) != 24 {
		t.Fatalf("len(FastInitPayload) = %d, want 24", len(p))
	}
	wantPrefix := []byte{0xfc, 0x12, 0x8e, 0x01, 0x42, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	if !bytes.Equal(p[:14], wantPrefix) {
		t.Fatalf("prefix = %x, want %x", p[:14], wantPrefix)
	}
}

func TestReceiverServiceDataAndHeader(t *testing.T) {
	info := &protocol.EndpointInfo{
		Name:       "ArchLaptop",
		DeviceType: protocol.DeviceLaptop,
		Visible:    true,
	}
	sd, err := ReceiverServiceData("ABCD", info)
	if err != nil {
		t.Fatalf("ReceiverServiceData: %v", err)
	}
	if len(sd) < 40 {
		t.Fatalf("expected full service data >= 40 bytes, got %d", len(sd))
	}
	if sd[0] != 0x48 {
		t.Fatalf("sd[0] = 0x%02x, want 0x48", sd[0])
	}
	if !bytes.Equal(sd[1:4], []byte{0xfc, 0x9f, 0x5e}) {
		t.Fatalf("service hash = %x, want fc9f5e", sd[1:4])
	}
	if string(sd[12:16]) != "ABCD" {
		t.Fatalf("endpoint ID = %q, want ABCD", string(sd[12:16]))
	}

	hdr := ReceiverHeader(sd, true)
	if len(hdr) != 15 {
		t.Fatalf("len(ReceiverHeader) = %d, want 15", len(hdr))
	}
	if hdr[0] != 0x51 {
		t.Fatalf("extended hdr[0] = 0x%02x, want 0x51", hdr[0])
	}
	hdrNoExt := ReceiverHeader(sd, false)
	if hdrNoExt[0] != 0x41 {
		t.Fatalf("non-extended hdr[0] = 0x%02x, want 0x41", hdrNoExt[0])
	}
}
