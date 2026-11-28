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

func writeU32Frame(w io.Writer, msg []byte) error {
	pkt := make([]byte, 4+len(msg))
	binary.BigEndian.PutUint32(pkt[:4], uint32(len(msg)))
	copy(pkt[4:], msg)
	_, err := w.Write(pkt)
	return err
}

func readU32Frame(r io.Reader) ([]byte, error) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(lenBuf[:])
	if n == 0 || n > 4*1024*1024 {
		return nil, fmt.Errorf("invalid BLE L2CAP frame length %d", n)
	}
	msg := make([]byte, n)
	if _, err := io.ReadFull(r, msg); err != nil {
		return nil, err
	}
	return msg, nil
}

// HandshakeBLEL2CAPClient negotiates Nearby Connections' GmsCore u32-framed
// BLE L2CAP data connection handshake (default on Android/Pixel per open-quickshare)
// with fallback support for bare C++ BleL2capPacket commands.
func HandshakeBLEL2CAPClient(c net.Conn, svcHash [3]byte) (net.Conn, error) {
	return handshakeBLEL2CAPClientU32(c, svcHash, nil)
}

func handshakeBLEL2CAPClientU32(c net.Conn, svcHash [3]byte, retryWriteFn func([]byte) error) (net.Conn, error) {
	req := make([]byte, 5)
	binary.BigEndian.PutUint32(req[:4], 1)
	req[4] = bleL2capCmdRequestDataConn

	if retryWriteFn != nil {
		if err := retryWriteFn(req); err != nil {
			return nil, fmt.Errorf("write L2CAP u32 data connection request: %w", err)
		}
	} else {
		if _, err := c.Write(req); err != nil {
			return nil, fmt.Errorf("write L2CAP u32 data connection request: %w", err)
		}
	}

	for {
		resp, err := readU32Frame(c)
		if err != nil {
			return nil, fmt.Errorf("read L2CAP u32 response: %w", err)
		}
		if len(resp) > 0 && resp[0] == bleL2capCmdRespDataConnReady {
			break
		}
		if len(resp) > 0 && resp[0] == bleL2capCmdRespDataConnFail {
			return nil, errors.New("peer rejected BLE L2CAP data connection")
		}
	}

	if err := writeU32Frame(c, encodeBleControlIntro(svcHash)); err != nil {
		return nil, fmt.Errorf("write BLE L2CAP u32 introduction: %w", err)
	}
	return newU32BLEL2CAPConn(c, svcHash, nil, false), nil
}

// handshakeBLEL2CAPClientBare speaks the non-length-prefixed C++ BleL2capPacket dialect.
func handshakeBLEL2CAPClientBare(c net.Conn, svcHash [3]byte) (net.Conn, error) {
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

// HandshakeBLEL2CAPServer sniffs the incoming L2CAP stream dialect (per open-quickshare):
//   - GmsCore u32-framed `[0,0,x,y]` packets (either `[03]->[17]` or immediate `[fc 9f 5e]`/`[00 00 00]`)
//   - Legacy raw `[u32 len][OfflineFrame]` streams
//   - Bare C++ BleL2capPacket command bytes (`0x01`/`0x03`)
func HandshakeBLEL2CAPServer(c net.Conn, svcHash [3]byte, slot0Fn func() []byte) (net.Conn, error) {
	var first [1]byte
	if _, err := io.ReadFull(c, first[:]); err != nil {
		return nil, err
	}

	if first[0] == 0x00 {
		var rest [3]byte
		if _, err := io.ReadFull(c, rest[:]); err != nil {
			return nil, err
		}
		head := [4]byte{first[0], rest[0], rest[1], rest[2]}
		if head[1] == 0x00 {
			firstLen := binary.BigEndian.Uint32(head[:])
			if firstLen == 0 || firstLen > 4*1024*1024 {
				return nil, fmt.Errorf("invalid BLE L2CAP opening length %d", firstLen)
			}
			firstMsg := make([]byte, firstLen)
			if _, err := io.ReadFull(c, firstMsg); err != nil {
				return nil, err
			}

			// Legacy raw OfflineFrame begins with protobuf field 1 tag (0x08).
			if firstMsg[0] == 0x08 {
				raw := make([]byte, 4+len(firstMsg))
				copy(raw[:4], head[:])
				copy(raw[4:], firstMsg)
				return &prefixConn{Conn: c, pending: raw}, nil
			}

			handleAdvReq := func(msg []byte) error {
				var slot0 []byte
				if slot0Fn != nil {
					slot0 = slot0Fn()
				}
				var hash []byte
				if len(msg) >= 3 {
					hash = msg[3:]
				}
				if len(hash) == len(svcHash) && bytes.Equal(hash, svcHash[:]) && len(slot0) > 0 && len(slot0) <= 65535 {
					pkt := make([]byte, 3+len(slot0))
					pkt[0] = bleL2capCmdRespAdv
					binary.BigEndian.PutUint16(pkt[1:3], uint16(len(slot0)))
					copy(pkt[3:], slot0)
					return writeU32Frame(c, pkt)
				}
				return writeU32Frame(c, []byte{bleL2capCmdRespSvcNotFound})
			}

			cur := firstMsg
			for {
				if len(cur) >= 3 && (bytes.Equal(cur[:3], bleCtrlPrefix[:]) || bytes.Equal(cur[:3], svcHash[:])) {
					sc := newU32BLEL2CAPConn(c, svcHash, cur, true)
					go sc.ensureIntroSent()
					return sc, nil
				}
				switch cur[0] {
				case bleL2capCmdRequestAdv:
					if err := handleAdvReq(cur); err != nil {
						return nil, err
					}
				case bleL2capCmdRequestAdvFinish:
				case bleL2capCmdRequestDataConn:
					if err := writeU32Frame(c, []byte{bleL2capCmdRespDataConnReady}); err != nil {
						return nil, err
					}
					sc := newU32BLEL2CAPConn(c, svcHash, nil, true)
					go sc.ensureIntroSent()
					return sc, nil
				default:
					_ = writeU32Frame(c, []byte{bleL2capCmdRespDataConnFail})
					return nil, fmt.Errorf("unexpected BLE L2CAP u32 command 0x%02x", cur[0])
				}
				var err error
				cur, err = readU32Frame(c)
				if err != nil {
					return nil, err
				}
			}
		}
		// Non-[00,00] 4-byte sequence fallback into bare command reader.
		pconn := &prefixConn{Conn: c, pending: head[:]}
		return handshakeBLEL2CAPServerBare(c, pconn, svcHash, slot0Fn)
	}

	// Single opening command byte (bare C++ BleL2capPacket command protocol).
	return handshakeBLEL2CAPServerBare(c, &prefixConn{Conn: c, pending: first[:]}, svcHash, slot0Fn)
}

func handshakeBLEL2CAPServerBare(c net.Conn, pconn net.Conn, svcHash [3]byte, slot0Fn func() []byte) (net.Conn, error) {
	for {
		var cmd [1]byte
		if _, err := io.ReadFull(pconn, cmd[:]); err != nil {
			return nil, err
		}
		switch cmd[0] {
		case bleL2capCmdRequestAdv:
			var lenBuf [2]byte
			if _, err := io.ReadFull(pconn, lenBuf[:]); err != nil {
				return nil, err
			}
			hashLen := int(binary.BigEndian.Uint16(lenBuf[:]))
			if hashLen <= 0 || hashLen > 64 {
				return nil, fmt.Errorf("invalid BLE L2CAP service hash length %d", hashLen)
			}
			reqHash := make([]byte, hashLen)
			if _, err := io.ReadFull(pconn, reqHash); err != nil {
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
			return &prefixConn{Conn: newBLEL2CAPConn(pconn, svcHash)}, nil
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

// u32BLEL2CAPConn speaks GmsCore's u32-framed BleSocket dialect (`[u32 len][00 00 00|svcHash][payload]`).
type u32BLEL2CAPConn struct {
	raw       net.Conn
	svcHash   [3]byte
	pending   []byte
	needIntro bool
	rdMu      sync.Mutex
	rdBuf     []byte
	wrMu      sync.Mutex
	wrBuf     []byte
	wrExpect  int
	ackCh     chan uint32
	closeOnce sync.Once
	closedCh  chan struct{}
}

func newU32BLEL2CAPConn(raw net.Conn, svcHash [3]byte, initial []byte, needIntro bool) *u32BLEL2CAPConn {
	c := &u32BLEL2CAPConn{
		raw:       raw,
		svcHash:   svcHash,
		pending:   initial,
		needIntro: needIntro,
		ackCh:     make(chan uint32, 32),
		closedCh:  make(chan struct{}),
	}
	go c.ackLoop()
	return c
}

func (c *u32BLEL2CAPConn) ackLoop() {
	for {
		select {
		case <-c.closedCh:
			return
		case size := <-c.ackCh:
			c.wrMu.Lock()
			_ = c.sendIntroLocked()
			err := writeU32Frame(c.raw, encodeBleControlAck(c.svcHash, size))
			c.wrMu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

func (c *u32BLEL2CAPConn) sendIntroLocked() error {
	if !c.needIntro {
		return nil
	}
	c.needIntro = false
	return writeU32Frame(c.raw, encodeBleControlIntro(c.svcHash))
}

func (c *u32BLEL2CAPConn) ensureIntroSent() {
	c.wrMu.Lock()
	_ = c.sendIntroLocked()
	c.wrMu.Unlock()
}

func (c *u32BLEL2CAPConn) LocalAddr() net.Addr                { return c.raw.LocalAddr() }
func (c *u32BLEL2CAPConn) RemoteAddr() net.Addr               { return c.raw.RemoteAddr() }
func (c *u32BLEL2CAPConn) SetDeadline(t time.Time) error      { return c.raw.SetDeadline(t) }
func (c *u32BLEL2CAPConn) SetReadDeadline(t time.Time) error  { return c.raw.SetReadDeadline(t) }
func (c *u32BLEL2CAPConn) SetWriteDeadline(t time.Time) error { return c.raw.SetWriteDeadline(t) }
func (c *u32BLEL2CAPConn) Close() error {
	c.closeOnce.Do(func() { close(c.closedCh) })
	return c.raw.Close()
}

func (c *u32BLEL2CAPConn) Read(b []byte) (int, error) {
	c.rdMu.Lock()
	defer c.rdMu.Unlock()

	for len(c.rdBuf) == 0 {
		var msg []byte
		if len(c.pending) > 0 {
			msg = c.pending
			c.pending = nil
		} else {
			var err error
			msg, err = readU32Frame(c.raw)
			if err != nil {
				return 0, err
			}
		}
		if len(msg) < 3 {
			continue
		}
		if bytes.Equal(msg[:3], bleCtrlPrefix[:]) {
			if len(msg) >= 5 && msg[3] == 0x08 && msg[4] == bleCtrlDisconnType {
				return 0, io.EOF
			}
			continue
		}
		if !bytes.Equal(msg[:3], c.svcHash[:]) {
			return 0, fmt.Errorf("unexpected BLE L2CAP service hash %x (want %x)", msg[:3], c.svcHash)
		}
		payload := msg[3:]
		select {
		case c.ackCh <- uint32(len(payload)):
		case <-c.closedCh:
		default:
		}
		c.rdBuf = payload
	}

	n := copy(b, c.rdBuf)
	c.rdBuf = c.rdBuf[n:]
	return n, nil
}

func (c *u32BLEL2CAPConn) Write(b []byte) (int, error) {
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
		if err := c.sendIntroLocked(); err != nil {
			return 0, err
		}
		if err := writeU32Frame(c.raw, pkt); err != nil {
			c.wrBuf = nil
			c.wrExpect = 0
			return 0, err
		}
		c.wrBuf = append([]byte(nil), c.wrBuf[c.wrExpect:]...)
		c.wrExpect = 0
	}
	return len(b), nil
}

// bleL2capConn wraps a connected bare C++ L2CAP socket with Nearby's BlePacket framing.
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
