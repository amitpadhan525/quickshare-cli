package ble

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"
)

func TestWeaveSessionHandshakeAndStream(t *testing.T) {
	rxCh := make(chan weaveIncomingPkt, 16)
	notifyCh := make(chan []byte, 32)
	stopCh := make(chan struct{})
	defer close(stopCh)

	connCh := make(chan net.Conn, 1)
	go runWeaveSession(
		stopCh,
		rxCh,
		func(pkt []byte) error {
			notifyCh <- append([]byte(nil), pkt...)
			return nil
		},
		func(c net.Conn) {
			connCh <- c
		},
		nil,
	)

	// Phone writes Weave CONNECTION_REQUEST (ver=1..1, max_pkt=0x01fd=509)
	rxCh <- weaveIncomingPkt{
		peerPath: "/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF",
		data:     []byte{0x80, 0x00, 0x01, 0x00, 0x01, 0x01, 0xfd},
	}

	// Expect CONN_CONFIRM followed by SocketControlFrame(INTRODUCTION)
	conf := <-notifyCh
	if conf[0] != 0x81 || binary.BigEndian.Uint16(conf[3:5]) != 509 {
		t.Fatalf("unexpected CONN_CONFIRM: %x", conf)
	}
	intro := <-notifyCh
	if len(intro) < 6 || intro[0]&(weaveFirstBit|weaveLastBit) != (weaveFirstBit|weaveLastBit) ||
		!bytes.Equal(intro[1:4], []byte{0, 0, 0}) || intro[5] != socketCtrlIntro {
		t.Fatalf("unexpected intro notification: %x", intro)
	}

	appConn := <-connCh
	defer appConn.Close()
	if appConn.RemoteAddr().Network() != "bluetooth" {
		t.Fatalf("RemoteAddr network = %q, want bluetooth", appConn.RemoteAddr().Network())
	}

	// Send a multi-fragment Weave message carrying [fc 9f 5e][u32 len][hello]
	payload := []byte("hello-weave-world")
	full := make([]byte, 3+4+len(payload))
	copy(full[:3], quickShareSvcHash[:])
	binary.BigEndian.PutUint32(full[3:7], uint32(len(payload)))
	copy(full[7:], payload)

	split := len(full) / 2
	rxCh <- weaveIncomingPkt{
		peerPath: "/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF",
		data:     append([]byte{weaveFirstBit}, full[:split]...),
	}
	rxCh <- weaveIncomingPkt{
		peerPath: "/org/bluez/hci0/dev_AA_BB_CC_DD_EE_FF",
		data:     append([]byte{(1 << 4) | weaveLastBit}, full[split:]...),
	}

	_ = appConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	var lenBuf [4]byte
	if _, err := io.ReadFull(appConn, lenBuf[:]); err != nil {
		t.Fatalf("appConn read len: %v", err)
	}
	got := make([]byte, binary.BigEndian.Uint32(lenBuf[:]))
	if _, err := io.ReadFull(appConn, got); err != nil {
		t.Fatalf("appConn read payload: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("appConn payload = %q, want %q", got, payload)
	}

	// Now verify outbound reply written by appConn is fragmented with [fc 9f 5e]
	reply := []byte("ack-from-pc")
	wireReply := make([]byte, 4+len(reply))
	binary.BigEndian.PutUint32(wireReply[:4], uint32(len(reply)))
	copy(wireReply[4:], reply)
	if _, err := appConn.Write(wireReply); err != nil {
		t.Fatalf("appConn write: %v", err)
	}
	notif := <-notifyCh
	if !bytes.Equal(notif[1:4], quickShareSvcHash[:]) || !bytes.Equal(notif[8:], reply) {
		t.Fatalf("unexpected outbound Weave notification: %x", notif)
	}
}
