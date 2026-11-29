package ble

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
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

func TestPSMHeaderAndExtraFieldsAndFastAdvBitmask(t *testing.T) {
	info := &protocol.EndpointInfo{
		Name:       "Moto G54",
		DeviceType: protocol.DevicePhone,
		Visible:    true,
	}
	const wantPSM uint16 = 0x0085
	sd, err := ReceiverServiceDataWithPSM("MG54", info, [6]byte{}, wantPSM)
	if err != nil {
		t.Fatalf("ReceiverServiceDataWithPSM: %v", err)
	}
	parsed, err := ParseReceiverServiceData(sd)
	if err != nil {
		t.Fatalf("ParseReceiverServiceData: %v", err)
	}
	if parsed.BLEPSM != wantPSM {
		t.Fatalf("BLEPSM = %d, want %d", parsed.BLEPSM, wantPSM)
	}
	if parsed.HasBTAddr {
		t.Fatalf("expected HasBTAddr=false for zero MAC")
	}

	hdr17 := ReceiverHeaderWithPSM(sd, false, wantPSM)
	if len(hdr17) != 17 {
		t.Fatalf("len(hdr17) = %d, want 17", len(hdr17))
	}
	gotPSM, ok := ParseHeaderPSM(hdr17)
	if !ok || gotPSM != wantPSM {
		t.Fatalf("ParseHeaderPSM(17B) = (%d, %v), want (%d, true)", gotPSM, ok, wantPSM)
	}
	b64Hdr := []byte(base64.StdEncoding.EncodeToString(hdr17))
	gotPSM, ok = ParseHeaderPSM(b64Hdr)
	if !ok || gotPSM != wantPSM {
		t.Fatalf("ParseHeaderPSM(base64) = (%d, %v), want (%d, true)", gotPSM, ok, wantPSM)
	}

	// Fast advertisement with Version=2, SocketVersion=1, fast=true -> 0x46
	einfo, _ := info.Marshal()
	inner := append([]byte{protocol.PCP, 0xfc, 0x9f, 0x5e, 'F', 'A', 'S', 'T', byte(len(einfo))}, einfo...)
	fastSD := append([]byte{0x46, byte(len(inner))}, inner...)
	fastParsed, err := ParseReceiverServiceData(fastSD)
	if err != nil {
		t.Fatalf("ParseReceiverServiceData(fast 0x46): %v", err)
	}
	if fastParsed.EndpointID != "FAST" || fastParsed.EndpointInfo.Name != "Moto G54" {
		t.Fatalf("unexpected fast parsed: %+v", fastParsed)
	}
}

func TestParseReceiverServiceDataTable(t *testing.T) {
	cases := []struct {
		name    string
		raw     []byte
		wantErr bool
		wantID  string
	}{
		{name: "empty", raw: nil, wantErr: true},
		{name: "too_short", raw: []byte{0x48, 0xfc, 0x9f, 0x5e}, wantErr: true},
		{name: "wrong_service_hash", raw: []byte{0x48, 0x01, 0x02, 0x03, 0, 0, 0, 5, 1, 2, 3, 4, 5}, wantErr: true},
		{name: "truncated_inner_len", raw: []byte{0x48, 0xfc, 0x9f, 0x5e, 0, 0, 0, 99, 0x23, 0xfc, 0x9f, 0x5e}, wantErr: true},
		{
			name: "raw_pcp_inner_sample",
			raw: func() []byte {
				einfo, _ := (&protocol.EndpointInfo{Name: "Sample", DeviceType: protocol.DevicePhone, Visible: true}).Marshal()
				b := []byte{protocol.PCP, 0xfc, 0x9f, 0x5e, 'R', 'A', 'W', '1', byte(len(einfo))}
				b = append(b, einfo...)
				return b
			}(),
			wantID: "RAW1",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseReceiverServiceData(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if got.EndpointID != tc.wantID {
				t.Fatalf("EndpointID = %q, want %q", got.EndpointID, tc.wantID)
			}
		})
	}
}

func TestSetDebugLogger(t *testing.T) {
	var logs []string
	SetDebugLogger(func(s string) { logs = append(logs, s) })
	defer SetDebugLogger(nil)
	debugLogf("test-%s-%d", "hex", 42)
	if len(logs) != 1 || logs[0] != "test-hex-42" {
		t.Fatalf("unexpected debug logs: %v", logs)
	}
}

func TestParseFastAdvWithoutServiceHashAndTrailingNonPSM(t *testing.T) {
	// Live Android 0xFEF3 0x4a fast advertisement (no 3-byte service_id_hash inside inner frame),
	// followed by token and extra TLV bytes whose bit 0 happens to be 1 (must not fabricate a PSM).
	raw, err := hex.DecodeString("4a17234b4f544a1132e61e5d609d79c17bd6e6a735808e7ecee8820227a1178faea1a90b3336b05b61660fe64bc313406135c0301aa939bf48841a4789216a831501ffff")
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseReceiverServiceData(raw)
	if err != nil {
		t.Fatalf("ParseReceiverServiceData(0x4a fast): %v", err)
	}
	if parsed.EndpointID != "KOTJ" {
		t.Fatalf("EndpointID = %q, want KOTJ", parsed.EndpointID)
	}
	if parsed.EndpointInfo.DeviceType != protocol.DevicePhone {
		t.Fatalf("DeviceType = %v, want %v", parsed.EndpointInfo.DeviceType, protocol.DevicePhone)
	}
	if parsed.BLEPSM != 0 {
		t.Fatalf("BLEPSM = %d, want 0 for fast advertisement", parsed.BLEPSM)
	}
}
