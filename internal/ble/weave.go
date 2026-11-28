package ble

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"time"
)

const (
	weaveControlBit   byte   = 0x80
	weaveCmdMask      byte   = 0x0f
	weaveFirstBit     byte   = 0x08
	weaveLastBit      byte   = 0x04
	weaveCmdConnReq   byte   = 0
	weaveCmdConnConf  byte   = 1
	weaveCmdError     byte   = 2
	weaveProtoVersion uint16 = 1

	socketCtrlIntro      byte = 1
	socketCtrlDisconnect byte = 2
)

type weaveAddr string

func (a weaveAddr) Network() string { return "bluetooth" }
func (a weaveAddr) String() string  { return string(a) }

type weaveConn struct {
	net.Conn
	peerAddr weaveAddr
}

func (c *weaveConn) RemoteAddr() net.Addr {
	if c.peerAddr != "" {
		return c.peerAddr
	}
	return weaveAddr("ble-weave")
}

func (c *weaveConn) LocalAddr() net.Addr {
	return weaveAddr("local#ble-weave")
}

// buildWeaveSocketIntro returns the Nearby BleSocket INTRODUCTION SocketControlFrame.
func buildWeaveSocketIntro() []byte {
	return []byte{
		0x00, 0x00, 0x00,
		0x08, socketCtrlIntro,
		0x12, 0x07,
		0x0a, 0x03, quickShareSvcHash[0], quickShareSvcHash[1], quickShareSvcHash[2],
		0x10, 0x02,
	}
}

// buildWeaveConnConfirm encodes the Weave CONNECTION_CONFIRM control packet.
func buildWeaveConnConfirm(maxPkt uint16) []byte {
	return []byte{
		weaveControlBit | weaveCmdConnConf,
		byte(weaveProtoVersion >> 8), byte(weaveProtoVersion),
		byte(maxPkt >> 8), byte(maxPkt),
	}
}

// parseWeaveConnRequest validates a Weave CONNECTION_REQUEST packet and clamps
// the negotiated GATT notification payload size per open-quickshare.
func parseWeaveConnRequest(pkt []byte) (selected uint16, ok bool) {
	if len(pkt) == 0 || (pkt[0]&weaveControlBit) == 0 || (pkt[0]&weaveCmdMask) != weaveCmdConnReq {
		return 0, false
	}
	max := uint16(100)
	if len(pkt) >= 7 {
		max = binary.BigEndian.Uint16(pkt[5:7])
	}
	if max > 509 {
		max = 509
	}
	if max < 20 {
		max = 20
	}
	return max, true
}

// fragmentWeaveMessage splits a BLE-socket payload ([hash][data]) into Weave
// notification packets capped at maxPkt bytes (including 1-byte Weave header).
func fragmentWeaveMessage(msg []byte, maxPkt uint16, counter *uint8) [][]byte {
	maxPayload := int(maxPkt) - 1
	if maxPayload < 19 {
		maxPayload = 19
	}
	if len(msg) == 0 {
		return nil
	}
	var out [][]byte
	for off := 0; off < len(msg); {
		end := off + maxPayload
		if end > len(msg) {
			end = len(msg)
		}
		h := ((*counter) & 0x07) << 4
		if off == 0 {
			h |= weaveFirstBit
		}
		if end == len(msg) {
			h |= weaveLastBit
		}
		*counter = (*counter + 1) & 0x07

		pkt := make([]byte, 1+(end-off))
		pkt[0] = h
		copy(pkt[1:], msg[off:end])
		out = append(out, pkt)
		off = end
	}
	return out
}

// runWeaveSession drives one Nearby BLE GATT Weave session across WriteValue
// packets (rxCh) and Notify packets (notifyFn), bridging framed [u32 len][OfflineFrame]
// messages to an in-memory net.Conn handed to onConn.
func runWeaveSession(
	stopCh <-chan struct{},
	rxCh <-chan weaveIncomingPkt,
	notifyFn func([]byte) error,
	onConn func(net.Conn),
	onEnd func(peerPath string),
) {
	handshakeTimer := time.NewTimer(15 * time.Second)
	var peerPath string
	var selected uint16

handshakeLoop:
	for {
		select {
		case <-stopCh:
			handshakeTimer.Stop()
			return
		case <-handshakeTimer.C:
			handshakeTimer.Stop()
			return
		case pkt, ok := <-rxCh:
			if !ok {
				handshakeTimer.Stop()
				return
			}
			if sel, valid := parseWeaveConnRequest(pkt.data); valid {
				peerPath = pkt.peerPath
				selected = sel
				break handshakeLoop
			}
		}
	}
	handshakeTimer.Stop()
	if onEnd != nil {
		defer func() { onEnd(peerPath) }()
	}

	if err := notifyFn(buildWeaveConnConfirm(selected)); err != nil {
		return
	}

	var sendCounter uint8 = 1
	for _, wp := range fragmentWeaveMessage(buildWeaveSocketIntro(), selected, &sendCounter) {
		if err := notifyFn(wp); err != nil {
			return
		}
	}

	appSide, bridgeSide := net.Pipe()
	wrapped := &weaveConn{Conn: appSide, peerAddr: weaveAddr(peerPath)}
	var closeOnce sync.Once
	closeAll := func() {
		closeOnce.Do(func() {
			_ = appSide.Close()
			_ = bridgeSide.Close()
		})
	}
	defer closeAll()

	go onConn(wrapped)

	// Outbound writer goroutine: reads [4-byte BE len][frame] from HandleInbound,
	// prefixes [fc 9f 5e], fragments into Weave packets, and pushes GATT notifications.
	txDone := make(chan struct{})
	go func() {
		defer close(txDone)
		var lenBuf [4]byte
		for {
			if _, err := io.ReadFull(bridgeSide, lenBuf[:]); err != nil {
				return
			}
			n := binary.BigEndian.Uint32(lenBuf[:])
			if n == 0 || n > 4*1024*1024 {
				return
			}
			msg := make([]byte, 3+4+int(n))
			copy(msg[:3], quickShareSvcHash[:])
			copy(msg[3:7], lenBuf[:])
			if _, err := io.ReadFull(bridgeSide, msg[7:]); err != nil {
				return
			}
			for _, wp := range fragmentWeaveMessage(msg, selected, &sendCounter) {
				if err := notifyFn(wp); err != nil {
					return
				}
			}
		}
	}()

	// Inbound loop: reassembles Weave fragments from phone and forwards data
	// payloads ([fc 9f 5e][u32 len][frame]) to bridgeSide.
	var reasm bytes.Buffer
	idleTimer := time.NewTimer(120 * time.Second)
	defer idleTimer.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-txDone:
			return
		case <-idleTimer.C:
			return
		case pkt, ok := <-rxCh:
			if !ok {
				return
			}
			if pkt.peerPath != "" && peerPath != "" && pkt.peerPath != peerPath {
				continue
			}
			if !idleTimer.Stop() {
				select {
				case <-idleTimer.C:
				default:
				}
			}
			idleTimer.Reset(120 * time.Second)
			if len(pkt.data) == 0 {
				continue
			}
			hdr := pkt.data[0]
			if (hdr & weaveControlBit) != 0 {
				if (hdr & weaveCmdMask) == weaveCmdError {
					return
				}
				continue
			}
			if (hdr & weaveFirstBit) != 0 {
				reasm.Reset()
			}
			reasm.Write(pkt.data[1:])
			if (hdr & weaveLastBit) == 0 {
				continue
			}
			msg := append([]byte(nil), reasm.Bytes()...)
			reasm.Reset()
			if len(msg) < 3 {
				continue
			}
			if msg[0] == 0x00 && msg[1] == 0x00 && msg[2] == 0x00 {
				if len(msg) >= 5 && msg[3] == 0x08 && msg[4] == socketCtrlDisconnect {
					return
				}
				continue
			}
			if !bytes.Equal(msg[:3], quickShareSvcHash[:]) {
				continue
			}
			if _, err := bridgeSide.Write(msg[3:]); err != nil {
				return
			}
		}
	}
}

type weaveIncomingPkt struct {
	peerPath string
	data     []byte
}

var _ = errors.New
