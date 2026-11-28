package ble

import (
	"bytes"
	"strings"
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

func TestReceiverServiceDataClampsLongName(t *testing.T) {
	info := &protocol.EndpointInfo{
		Name:       strings.Repeat("A", 250),
		DeviceType: protocol.DeviceLaptop,
		Visible:    true,
	}
	sd, err := ReceiverServiceData("WXYZ", info)
	if err != nil {
		t.Fatalf("ReceiverServiceData failed on long name: %v", err)
	}
	// sd[16] is the 1-byte einfo length field inside the inner frame.
	if sd[16] == 0 {
		t.Fatalf("expected non-zero clamped einfo length")
	}
}

func TestParseReceiverServiceDataAndHeaderBloom(t *testing.T) {
	info := &protocol.EndpointInfo{
		Name:       "Pixel 9 Pro",
		DeviceType: protocol.DevicePhone,
		Visible:    true,
	}
	mac := [6]byte{0xAA, 0xBB, 0xCC, 0x11, 0x22, 0x33}
	sd, err := ReceiverServiceDataWithMAC("Px99", info, mac)
	if err != nil {
		t.Fatalf("ReceiverServiceDataWithMAC: %v", err)
	}
	parsed, err := ParseReceiverServiceData(sd)
	if err != nil {
		t.Fatalf("ParseReceiverServiceData: %v", err)
	}
	if parsed.EndpointID != "Px99" {
		t.Fatalf("EndpointID = %q, want Px99", parsed.EndpointID)
	}
	if parsed.EndpointInfo.Name != "Pixel 9 Pro" || parsed.EndpointInfo.DeviceType != protocol.DevicePhone {
		t.Fatalf("unexpected EndpointInfo: %+v", parsed.EndpointInfo)
	}
	if !parsed.HasBTAddr || parsed.BTAddr != mac {
		t.Fatalf("BTAddr = %x (has=%v), want %x", parsed.BTAddr, parsed.HasBTAddr, mac)
	}

	hdr := ReceiverHeader(sd, false)
	if !MatchesHeaderBloom(hdr) {
		t.Fatalf("expected MatchesHeaderBloom to match NearbySharing header")
	}
	for i := 1; i < 11; i++ {
		hdr[i] = 0 // corrupt bloom filter
	}
	if MatchesHeaderBloom(hdr) {
		t.Fatalf("expected corrupted bloom filter not to match")
	}
}
