package bt

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

const (
	bleL2capCmdRequestAdv        byte = 1
	bleL2capCmdRequestAdvFinish  byte = 2
	bleL2capCmdRequestDataConn   byte = 3
	bleL2capCmdRespAdv           byte = 21
	bleL2capCmdRespSvcNotFound   byte = 22
	bleL2capCmdRespDataConnReady byte = 23
	bleL2capCmdRespDataConnFail  byte = 24

	bleCtrlIntroType   uint8 = 1
	bleCtrlDisconnType uint8 = 2
	bleCtrlAckType     uint8 = 3
)

var (
	quickShareSvcHash = [3]byte{0xfc, 0x9f, 0x5e}
	bleCtrlPrefix     = [3]byte{0x00, 0x00, 0x00}
)

func encodeBleControlIntro(svcHash [3]byte) []byte {
	// SocketControlFrame{type: INTRODUCTION(1), introduction: {service_id_hash: svcHash, socket_version: V2(2)}}
	return []byte{
		0x00, 0x00, 0x00,
		0x08, bleCtrlIntroType, 0x12, 0x07,
		0x0a, 0x03, svcHash[0], svcHash[1], svcHash[2],
		0x10, 0x02,
	}
}

func appendUvarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

func encodeBleControlAck(svcHash [3]byte, rxSize uint32) []byte {
	sub := make([]byte, 0, 12)
	sub = append(sub, 0x0a, 0x03, svcHash[0], svcHash[1], svcHash[2])
	sub = append(sub, 0x10)
	sub = appendUvarint(sub, uint64(rxSize))

	out := make([]byte, 0, 7+len(sub))
	out = append(out, 0x00, 0x00, 0x00, 0x08, bleCtrlAckType, 0x22, byte(len(sub)))
	out = append(out, sub...)
	return out
}

// HandshakeBLEL2CAPClient negotiates Nearby Connections' BleL2capPacket data connection
// and sends the BlePacket INTRODUCTION frame over an already-connected L2CAP net.Conn.
func HandshakeBLEL2CAPClient(c net.Conn, svcHash [3]byte) (net.Conn, error) {
	if _, err := c.Write([]byte{bleL2capCmdRequestDataConn}); err != nil {
		return nil, fmt.Errorf("write L2CAP data connection request: %w", err)
	}
	var resp [1]byte
	if _, err := io.ReadFull(c, resp[:]); err != nil {
		return nil, fmt.Errorf("read L2CAP data connection response: %w", err)
	}
	if resp[0] != bleL2capCmdRespDataConnReady {
		return nil, fmt.Errorf("peer rejected BLE L2CAP data connection (code %d)", resp[0])
	}
	if _, err := c.Write(encodeBleControlIntro(svcHash)); err != nil {
		return nil, fmt.Errorf("write BLE L2CAP introduction: %w", err)
	}
	return newBLEL2CAPConn(c, svcHash), nil
}

// HandshakeBLEL2CAPServer validates an incoming BLE L2CAP CoC client. It serves optional
// Slot-0 advertisement requests, handles refactored BleL2capPacket+BlePacket framing, and
// falls back seamlessly if a legacy client immediately starts with a 4-byte OfflineFrame length.
func HandshakeBLEL2CAPServer(c net.Conn, svcHash [3]byte, slot0Fn func() []byte) (net.Conn, error) {
	for {
		var cmd [1]byte
		if _, err := io.ReadFull(c, cmd[:]); err != nil {
			return nil, err
		}
		switch cmd[0] {
		case bleL2capCmdRequestAdv:
			var lenBuf [2]byte
			if _, err := io.ReadFull(c, lenBuf[:]); err != nil {
				return nil, err
			}
			hashLen := int(binary.BigEndian.Uint16(lenBuf[:]))
			if hashLen <= 0 || hashLen > 64 {
				return nil, fmt.Errorf("invalid BLE L2CAP service hash length %d", hashLen)
			}
			reqHash := make([]byte, hashLen)
			if _, err := io.ReadFull(c, reqHash); err != nil {
				return nil, err
			}
			var slot0 []byte
			if slot0Fn != nil {
				slot0 = slot0Fn()
			}
			if len(reqHash) == len(svcHash) && bytes.Equal(reqHash, svcHash[:]) && len(slot0) > 0 && len(slot0) <= 65535 {
				pkt := make([]byte, 3+len(slot0))
				pkt[0] = bleL2capCmdRespAdv
				binary.BigEndian.PutUint16(pkt[1:3], uint16(len(slot0)))
				copy(pkt[3:], slot0)
				if _, err := c.Write(pkt); err != nil {
					return nil, err
				}
			} else {
				if _, err := c.Write([]byte{bleL2capCmdRespSvcNotFound}); err != nil {
					return nil, err
				}
			}
		case bleL2capCmdRequestAdvFinish:
			continue
		case bleL2capCmdRequestDataConn:
			if _, err := c.Write([]byte{bleL2capCmdRespDataConnReady}); err != nil {
				return nil, err
			}
			return newBLEL2CAPConn(c, svcHash), nil
		case 0x00:
			// Legacy BleL2capEndpointChannel sends raw [4-byte BE length][OfflineFrame].
			return &prefixConn{Conn: c, pending: []byte{0x00}}, nil
		default:
			_, _ = c.Write([]byte{bleL2capCmdRespDataConnFail})
			return nil, fmt.Errorf("unexpected BLE L2CAP command 0x%02x", cmd[0])
		}
	}
}

type prefixConn struct {
	net.Conn
	pending []byte
}

func (p *prefixConn) Read(b []byte) (int, error) {
	if len(p.pending) > 0 {
		n := copy(b, p.pending)
		p.pending = p.pending[n:]
		return n, nil
	}
	return p.Conn.Read(b)
}

// bleL2capConn wraps a connected L2CAP socket with Nearby's refactored BlePacket framing
// so callers read and write standard [4-byte BE length][OfflineFrame] records transparently.
type bleL2capConn struct {
	raw     net.Conn
	svcHash [3]byte

	rdMu  sync.Mutex
	rdBuf []byte

	wrMu     sync.Mutex
	wrBuf    []byte
	wrExpect int

	ackCh     chan uint32
	closedCh  chan struct{}
	closeOnce sync.Once
}

func newBLEL2CAPConn(raw net.Conn, svcHash [3]byte) *bleL2capConn {
	c := &bleL2capConn{
		raw:      raw,
		svcHash:  svcHash,
		ackCh:    make(chan uint32, 16),
		closedCh: make(chan struct{}),
	}
	go c.ackLoop()
	return c
}

func (c *bleL2capConn) ackLoop() {
	for {
		select {
		case <-c.closedCh:
			return
		case sz := <-c.ackCh:
			c.wrMu.Lock()
			_, err := c.raw.Write(encodeBleControlAck(c.svcHash, sz))
			c.wrMu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

func (c *bleL2capConn) LocalAddr() net.Addr  { return c.raw.LocalAddr() }
func (c *bleL2capConn) RemoteAddr() net.Addr { return c.raw.RemoteAddr() }
func (c *bleL2capConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		close(c.closedCh)
		err = c.raw.Close()
	})
	return err
}
func (c *bleL2capConn) SetDeadline(t time.Time) error      { return c.raw.SetDeadline(t) }
func (c *bleL2capConn) SetReadDeadline(t time.Time) error  { return c.raw.SetReadDeadline(t) }
func (c *bleL2capConn) SetWriteDeadline(t time.Time) error { return c.raw.SetWriteDeadline(t) }

func (c *bleL2capConn) Read(b []byte) (int, error) {
	c.rdMu.Lock()
	defer c.rdMu.Unlock()

	for len(c.rdBuf) == 0 {
		var hdr3 [3]byte
		if _, err := io.ReadFull(c.raw, hdr3[:]); err != nil {
			return 0, err
		}
		if hdr3 == bleCtrlPrefix {
			var block1 [4]byte
			if _, err := io.ReadFull(c.raw, block1[:]); err != nil {
				return 0, err
			}
			subLen := int(block1[3])
			if subLen > 0 && subLen < 128 {
				sub := make([]byte, subLen)
				if _, err := io.ReadFull(c.raw, sub); err != nil {
					return 0, err
				}
			}
			if block1[1] == bleCtrlDisconnType {
				return 0, io.EOF
			}
			continue
		}
		if hdr3 != c.svcHash {
			return 0, fmt.Errorf("unexpected BLE L2CAP service hash %x (want %x)", hdr3, c.svcHash)
		}
		var lenBuf [4]byte
		if _, err := io.ReadFull(c.raw, lenBuf[:]); err != nil {
			return 0, err
		}
		payloadLen := binary.BigEndian.Uint32(lenBuf[:])
		if payloadLen > 4*1024*1024 {
			return 0, fmt.Errorf("BLE L2CAP payload length %d exceeds limit", payloadLen)
		}
		frame := make([]byte, 4+int(payloadLen))
		copy(frame[:4], lenBuf[:])
		if _, err := io.ReadFull(c.raw, frame[4:]); err != nil {
			return 0, err
		}
		select {
		case c.ackCh <- payloadLen:
		default:
		}
		c.rdBuf = frame
	}

	n := copy(b, c.rdBuf)
	c.rdBuf = c.rdBuf[n:]
	return n, nil
}

func (c *bleL2capConn) Write(b []byte) (int, error) {
	c.wrMu.Lock()
	defer c.wrMu.Unlock()

	c.wrBuf = append(c.wrBuf, b...)
	for len(c.wrBuf) >= 4 {
		if c.wrExpect == 0 {
			l := int(binary.BigEndian.Uint32(c.wrBuf[:4]))
			if l < 0 || l > 4*1024*1024 {
				c.wrBuf = nil
				return 0, fmt.Errorf("invalid BLE L2CAP outgoing frame length %d", l)
			}
			c.wrExpect = 4 + l
		}
		if len(c.wrBuf) < c.wrExpect {
			break
		}
		pkt := make([]byte, 3+c.wrExpect)
		copy(pkt[:3], c.svcHash[:])
		copy(pkt[3:], c.wrBuf[:c.wrExpect])
		if _, err := c.raw.Write(pkt); err != nil {
			c.wrBuf = nil
			c.wrExpect = 0
			return 0, err
		}
		c.wrBuf = append([]byte(nil), c.wrBuf[c.wrExpect:]...)
		c.wrExpect = 0
	}
	return len(b), nil
}

var _ = errors.New
