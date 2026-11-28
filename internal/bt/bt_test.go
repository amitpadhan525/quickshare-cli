package bt

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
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

func TestBLEL2CAPHandshakeAndFraming(t *testing.T) {
	clientRaw, serverRaw := net.Pipe()
	defer clientRaw.Close()
	defer serverRaw.Close()

	msg := []byte{0x00, 0x00, 0x00, 0x05, 'h', 'e', 'l', 'l', 'o'}
	reply := []byte{0x00, 0x00, 0x00, 0x02, 'o', 'k'}

	srvErrCh := make(chan error, 1)
	srvGotCh := make(chan []byte, 1)
	go func() {
		sc, err := HandshakeBLEL2CAPServer(serverRaw, quickShareSvcHash, func() []byte {
			return []byte("slot0-test")
		})
		if err != nil {
			srvErrCh <- err
			return
		}
		got := make([]byte, len(msg))
		for n := 0; n < len(got); {
			m, rErr := sc.Read(got[n:])
			if rErr != nil {
				srvErrCh <- rErr
				return
			}
			n += m
		}
		srvGotCh <- got
		_, wErr := sc.Write(reply)
		srvErrCh <- wErr
	}()

	cc, err := HandshakeBLEL2CAPClient(clientRaw, quickShareSvcHash)
	if err != nil {
		t.Fatalf("HandshakeBLEL2CAPClient: %v", err)
	}
	if _, err := cc.Write(msg); err != nil {
		t.Fatalf("client Write: %v", err)
	}

	gotReply := make([]byte, len(reply))
	for n := 0; n < len(gotReply); {
		m, rErr := cc.Read(gotReply[n:])
		if rErr != nil {
			t.Fatalf("client Read: %v", rErr)
		}
		n += m
	}
	if err := <-srvErrCh; err != nil {
		t.Fatalf("server error: %v", err)
	}
	if got := <-srvGotCh; !bytes.Equal(got, msg) {
		t.Fatalf("server read %x, want %x", got, msg)
	}
	if !bytes.Equal(gotReply, reply) {
		t.Fatalf("client read %x, want %x", gotReply, reply)
	}
}

func TestBLEL2CAPLegacyFallback(t *testing.T) {
	clientRaw, serverRaw := net.Pipe()
	defer clientRaw.Close()
	defer serverRaw.Close()

	srvConnCh := make(chan net.Conn, 1)
	srvErrCh := make(chan error, 1)
	go func() {
		sc, err := HandshakeBLEL2CAPServer(serverRaw, quickShareSvcHash, nil)
		srvErrCh <- err
		srvConnCh <- sc
	}()

	legacy := []byte{0x00, 0x00, 0x00, 0x03, 0x08, 'a', 'b'}
	go func() {
		_, _ = clientRaw.Write(legacy)
	}()

	if err := <-srvErrCh; err != nil {
		t.Fatalf("HandshakeBLEL2CAPServer legacy: %v", err)
	}
	sc := <-srvConnCh
	buf := make([]byte, len(legacy))
	n, err := sc.Read(buf)
	if err != nil {
		t.Fatalf("legacy Read: %v", err)
	}
	for n < len(legacy) {
		m, rErr := sc.Read(buf[n:])
		if rErr != nil {
			t.Fatalf("legacy Read tail: %v", rErr)
		}
		n += m
	}
	if !bytes.Equal(buf, legacy) {
		t.Fatalf("legacy got %x, want %x", buf, legacy)
	}
}

func TestBLEL2CAPBareFallbackClient(t *testing.T) {
	clientRaw, serverRaw := net.Pipe()
	defer clientRaw.Close()
	defer serverRaw.Close()

	go func() {
		sc, err := HandshakeBLEL2CAPServer(serverRaw, quickShareSvcHash, nil)
		if err != nil {
			return
		}
		defer sc.Close()
		var buf [4 + 4]byte
		_, _ = io.ReadFull(sc, buf[:])
		_, _ = sc.Write([]byte{0x00, 0x00, 0x00, 0x02, 'o', 'k'})
	}()

	cc, err := handshakeBLEL2CAPClientBare(clientRaw, quickShareSvcHash)
	if err != nil {
		t.Fatalf("handshakeBLEL2CAPClientBare: %v", err)
	}
	if _, err := cc.Write([]byte{0x00, 0x00, 0x00, 0x04, 'p', 'i', 'n', 'g'}); err != nil {
		t.Fatalf("client Write: %v", err)
	}
	var got [6]byte
	if _, err := io.ReadFull(cc, got[:]); err != nil {
		t.Fatalf("client Read: %v", err)
	}
	if string(got[4:]) != "ok" {
		t.Fatalf("client got %q, want ok", got[4:])
	}
}
