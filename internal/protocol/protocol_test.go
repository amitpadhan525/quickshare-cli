package protocol

import (
	"bytes"
	"testing"
)

func TestServiceInstanceNameRoundTrip(t *testing.T) {
	id, err := GenerateEndpointID()
	if err != nil {
		t.Fatalf("GenerateEndpointID: %v", err)
	}
	if len(id) != 4 {
		t.Fatalf("expected length 4, got %d", len(id))
	}

	name, err := BuildServiceInstanceName(id)
	if err != nil {
		t.Fatalf("BuildServiceInstanceName: %v", err)
	}

	parsed, ok := ParseServiceInstanceName(name)
	if !ok {
		t.Fatalf("ParseServiceInstanceName(%q) failed", name)
	}
	if parsed != id {
		t.Fatalf("parsed ID = %q, want %q", parsed, id)
	}
}

func TestEndpointInfoRoundTrip(t *testing.T) {
	qrToken := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	vendor := byte(1)
	in := &EndpointInfo{
		Name:       "My Linux Laptop",
		DeviceType: DeviceLaptop,
		Visible:    true,
		QRCodeData: qrToken,
		VendorID:   &vendor,
	}
	txt, err := in.EncodeTXT()
	if err != nil {
		t.Fatalf("EncodeTXT: %v", err)
	}
	out, err := DecodeEndpointInfoTXT(txt)
	if err != nil {
		t.Fatalf("DecodeEndpointInfoTXT: %v", err)
	}
	if out.Name != in.Name {
		t.Fatalf("Name = %q, want %q", out.Name, in.Name)
	}
	if out.DeviceType != in.DeviceType {
		t.Fatalf("DeviceType = %v, want %v", out.DeviceType, in.DeviceType)
	}
	if !out.Visible {
		t.Fatalf("Visible = false, want true")
	}
	if !bytes.Equal(out.QRCodeData, qrToken) {
		t.Fatalf("QRCodeData = %x, want %x", out.QRCodeData, qrToken)
	}
	if out.VendorID == nil || *out.VendorID != 1 {
		t.Fatalf("VendorID = %v, want 1", out.VendorID)
	}
}

func TestFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	want := []byte("hello quickshare wire protocol")
	if err := WriteFrame(&buf, want); err != nil {
		t.Fatalf("WriteFrame: %v", err)
	}
	got, err := ReadFrame(&buf)
	if err != nil {
		t.Fatalf("ReadFrame: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("ReadFrame = %q, want %q", got, want)
	}
}

func TestParseEndpointInfoBare17Bytes(t *testing.T) {
	// Samsung/Android endpoints can emit a bare 17-byte header without name bytes.
	raw := make([]byte, 17)
	raw[0] = byte(DevicePhone) << 1 // visible bit clear, phone type, 17 bytes total
	for i := 1; i < 17; i++ {
		raw[i] = byte(i)
	}
	info, err := ParseEndpointInfo(raw)
	if err != nil {
		t.Fatalf("ParseEndpointInfo(17 bytes) failed: %v", err)
	}
	if info.DeviceType != DevicePhone {
		t.Fatalf("DeviceType = %v, want %v", info.DeviceType, DevicePhone)
	}
	if info.Name != "" {
		t.Fatalf("expected empty Name for 17-byte header, got %q", info.Name)
	}
}

func TestEndpointInfoStableIdentity(t *testing.T) {
	ep := &EndpointInfo{Name: "SameHost", DeviceType: DeviceLaptop, Visible: true}
	a, err := ep.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	b, err := ep.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a[1:17], b[1:17]) {
		t.Fatalf("expected process-stable 16-byte identity across Marshal calls")
	}
}
