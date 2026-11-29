package session

import (
	"encoding/binary"
	"io"
	"net"
	"strings"
	"time"
)

// Medium identifies the underlying link medium carried by a Transport.
type Medium uint8

const (
	MediumUnknown Medium = iota
	MediumWifiLAN
	MediumBluetoothRFCOMM
	MediumBLEL2CAP
	MediumBLEWeave
	MediumWifiHotspot
	MediumWifiDirect
)

// IsLowBandwidthMedium reports whether m is a low-bandwidth Bluetooth/BLE transport
// eligible for a Wi-Fi bandwidth upgrade and smaller chunk sizing.
func IsLowBandwidthMedium(m Medium) bool {
	return m == MediumBluetoothRFCOMM || m == MediumBLEL2CAP || m == MediumBLEWeave
}

// Transport decouples Quick Share framing, UKEY2 encryption, and session logic
// from concrete network or Bluetooth socket types.
type Transport interface {
	io.ReadWriteCloser
	SetDeadline(t time.Time) error
	SetReadDeadline(t time.Time) error
	SetWriteDeadline(t time.Time) error
	Medium() Medium
	RemoteLabel() string
	LocalIP() net.IP
	CloseWrite() error
}

type netConnTransport struct {
	conn   net.Conn
	medium Medium
}

// NewNetConnTransport wraps conn in a Transport. When medium is MediumUnknown,
// the medium is inferred once at this adapter boundary from conn's addresses.
func NewNetConnTransport(conn net.Conn, medium Medium) Transport {
	if conn == nil {
		return nil
	}
	if medium == MediumUnknown {
		medium = inferMediumFromNetConn(conn)
	}
	return &netConnTransport{
		conn:   conn,
		medium: medium,
	}
}

func inferMediumFromNetConn(conn net.Conn) Medium {
	ra := conn.RemoteAddr()
	if ra == nil {
		return MediumUnknown
	}
	switch ra.Network() {
	case "bluetooth":
		s := strings.ToLower(ra.String())
		switch {
		case strings.Contains(s, "#l2cap-"):
			return MediumBLEL2CAP
		case strings.Contains(s, "weave"):
			return MediumBLEWeave
		default:
			return MediumBluetoothRFCOMM
		}
	case "tcp", "tcp4", "tcp6":
		return MediumWifiLAN
	default:
		return MediumUnknown
	}
}

func (t *netConnTransport) Read(p []byte) (int, error)         { return t.conn.Read(p) }
func (t *netConnTransport) Write(p []byte) (int, error)        { return t.conn.Write(p) }
func (t *netConnTransport) Close() error                       { return t.conn.Close() }
func (t *netConnTransport) SetDeadline(d time.Time) error      { return t.conn.SetDeadline(d) }
func (t *netConnTransport) SetReadDeadline(d time.Time) error  { return t.conn.SetReadDeadline(d) }
func (t *netConnTransport) SetWriteDeadline(d time.Time) error { return t.conn.SetWriteDeadline(d) }
func (t *netConnTransport) Medium() Medium                     { return t.medium }

func (t *netConnTransport) RemoteLabel() string {
	if t.conn == nil || t.conn.RemoteAddr() == nil {
		return ""
	}
	return t.conn.RemoteAddr().String()
}

func (t *netConnTransport) LocalIP() net.IP {
	if t.conn == nil {
		return nil
	}
	tcpAddr, ok := t.conn.LocalAddr().(*net.TCPAddr)
	if !ok || tcpAddr == nil || tcpAddr.IP == nil {
		return nil
	}
	ip4 := tcpAddr.IP.To4()
	if ip4 == nil || ip4.IsLoopback() {
		return nil
	}
	out := make([]byte, 4)
	copy(out, ip4)
	return net.IP(out)
}

func (t *netConnTransport) CloseWrite() error {
	if t.conn == nil {
		return nil
	}
	if cw, ok := t.conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// NewPrefixedTransport wraps tr so Reads return an already-read framed payload
// ([4-byte BE length] + rawFrame) followed seamlessly by remaining bytes from tr.
func NewPrefixedTransport(tr Transport, rawFrame []byte) Transport {
	buf := make([]byte, 4+len(rawFrame))
	binary.BigEndian.PutUint32(buf[:4], uint32(len(rawFrame)))
	copy(buf[4:], rawFrame)
	return &prefixedTransport{Transport: tr, prefix: buf}
}

type prefixedTransport struct {
	Transport
	prefix []byte
}

func (p *prefixedTransport) Read(b []byte) (int, error) {
	if len(p.prefix) > 0 {
		n := copy(b, p.prefix)
		p.prefix = p.prefix[n:]
		return n, nil
	}
	return p.Transport.Read(b)
}
