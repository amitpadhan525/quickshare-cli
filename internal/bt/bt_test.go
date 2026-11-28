package bt

import (
	"encoding/binary"
	"testing"
)

func TestNearbySharingUUIDAndMAC(t *testing.T) {
	u := NearbySharingUUID()
	// MD5("NearbySharing") formatted as UUID v3
	if len(u) != 36 || u[14] != '3' {
		t.Fatalf("unexpected NearbySharingUUID %q", u)
	}

	mac, err := ParseMAC("aa:bb:cc:11:22:33")
	if err != nil {
		t.Fatalf("ParseMAC: %v", err)
	}
	if FormatMAC(mac) != "AA:BB:CC:11:22:33" {
		t.Fatalf("FormatMAC = %q", FormatMAC(mac))
	}
}

func TestSDPEncodeAndExtractRFCOMMChannel(t *testing.T) {
	req := buildSDPServiceSearchAttrReq(1, NearbySharingUUIDBytes(), nil)
	if req[0] != 0x06 {
		t.Fatalf("unexpected PDU 0x%02x", req[0])
	}

	// Build a minimal valid SDP_ServiceSearchAttributeResponse containing ProtocolDescriptorList (0x0004)
	// with RFCOMM (0x0003) channel 9.
	protoRFCOMM := []byte{0x35, 0x05, 0x19, 0x00, 0x03, 0x08, 0x09}
	protoList := append([]byte{0x35, byte(len(protoRFCOMM))}, protoRFCOMM...)
	rec := append([]byte{0x09, 0x00, 0x04}, protoList...)
	recSeq := append([]byte{0x35, byte(len(rec))}, rec...)
	attrLists := append([]byte{0x35, byte(len(recSeq))}, recSeq...)

	var pkt []byte
	pkt = append(pkt, 0x07, 0x00, 0x01)
	var pLen [2]byte
	binary.BigEndian.PutUint16(pLen[:], uint16(2+len(attrLists)+1))
	pkt = append(pkt, pLen[:]...)
	var aLen [2]byte
	binary.BigEndian.PutUint16(aLen[:], uint16(len(attrLists)))
	pkt = append(pkt, aLen[:]...)
	pkt = append(pkt, attrLists...)
	pkt = append(pkt, 0x00) // continuation=0

	attrs, cont, err := parseSDPServiceSearchAttrResp(pkt)
	if err != nil || len(cont) != 0 {
		t.Fatalf("parseSDPServiceSearchAttrResp: err=%v cont=%v", err, cont)
	}
	ch, err := extractRFCOMMChannel(attrs)
	if err != nil {
		t.Fatalf("extractRFCOMMChannel: %v", err)
	}
	if ch != 9 {
		t.Fatalf("channel = %d, want 9", ch)
	}
}
