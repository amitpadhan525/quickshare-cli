//go:build linux

package bt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"
)

// CachedDevice describes a Bluetooth device known to BlueZ.
type CachedDevice struct {
	Name  string
	Addr  [6]byte
	UUIDs []string
}

// LookupCachedBTDevices inspects BlueZ's ObjectManager cache for known org.bluez.Device1 objects.
func LookupCachedBTDevices() []CachedDevice {
	conn, err := dbus.SystemBus()
	if err != nil {
		return nil
	}
	var objects map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if err := conn.Object(bluezService, "/").
		Call("org.freedesktop.DBus.ObjectManager.GetManagedObjects", 0).
		Store(&objects); err != nil {
		return nil
	}
	var out []CachedDevice
	for _, ifaces := range objects {
		props, ok := ifaces["org.bluez.Device1"]
		if !ok {
			continue
		}
		addrStr, _ := props["Address"].Value().(string)
		mac, err := ParseMAC(addrStr)
		if err != nil || mac == ([6]byte{}) {
			continue
		}
		name, _ := props["Name"].Value().(string)
		if name == "" {
			name, _ = props["Alias"].Value().(string)
		}
		uuids, _ := props["UUIDs"].Value().([]string)
		out = append(out, CachedDevice{Name: name, Addr: mac, UUIDs: uuids})
	}
	return out
}

const (
	bluezService        = "org.bluez"
	bluezProfileMgrPath = dbus.ObjectPath("/org/bluez")
	bluezProfileMgrIf   = "org.bluez.ProfileManager1"
	bluezProfileIf      = "org.bluez.Profile1"

	btSecurityOpt = 4 // BT_SECURITY from <bluetooth/bluetooth.h>
	btSecurityLow = 1 // BT_SECURITY_LOW
)

var profileSeq atomic.Uint64

type btAddr struct {
	mac     string
	channel uint8
}

func (a btAddr) Network() string { return "bluetooth" }
func (a btAddr) String() string {
	if a.channel > 0 {
		return fmt.Sprintf("%s#%d", a.mac, a.channel)
	}
	return a.mac
}

// btConn wraps a connected AF_BLUETOOTH RFCOMM socket FD as a net.Conn with deadline support.
type btConn struct {
	fd         int
	localAddr  net.Addr
	remoteAddr net.Addr

	closeOnce sync.Once
	closedCh  chan struct{}

	rdMu     sync.Mutex
	readDL   time.Time
	wrMu     sync.Mutex
	writeDL  time.Time
	ioWakeMu sync.Mutex
}

func newBTConn(fd int, localAddr, remoteAddr net.Addr) (*btConn, error) {
	if err := unix.SetNonblock(fd, true); err != nil {
		return nil, err
	}
	return &btConn{
		fd:         fd,
		localAddr:  localAddr,
		remoteAddr: remoteAddr,
		closedCh:   make(chan struct{}),
	}, nil
}

func (c *btConn) LocalAddr() net.Addr  { return c.localAddr }
func (c *btConn) RemoteAddr() net.Addr { return c.remoteAddr }

func (c *btConn) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	_ = c.SetWriteDeadline(t)
	return nil
}

func (c *btConn) SetReadDeadline(t time.Time) error {
	c.rdMu.Lock()
	c.readDL = t
	c.rdMu.Unlock()
	return nil
}

func (c *btConn) SetWriteDeadline(t time.Time) error {
	c.wrMu.Lock()
	c.writeDL = t
	c.wrMu.Unlock()
	return nil
}

func (c *btConn) Close() error {
	var closeErr error
	c.closeOnce.Do(func() {
		close(c.closedCh)
		_ = unix.Shutdown(c.fd, unix.SHUT_RDWR)
		closeErr = unix.Close(c.fd)
	})
	return closeErr
}

func (c *btConn) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	for {
		select {
		case <-c.closedCh:
			return 0, net.ErrClosed
		default:
		}
		n, err := unix.Read(c.fd, b)
		if n > 0 {
			return n, nil
		}
		if n == 0 && err == nil {
			return 0, io.EOF
		}
		if err != unix.EAGAIN && err != unix.EWOULDBLOCK {
			if err == unix.ECONNRESET || err == unix.ENOTCONN || err == unix.EPIPE {
				return 0, io.EOF
			}
			return 0, err
		}
		c.rdMu.Lock()
		dl := c.readDL
		c.rdMu.Unlock()
		if err := c.waitFD(unix.POLLIN, dl); err != nil {
			return 0, err
		}
	}
}

func (c *btConn) Write(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	total := 0
	for total < len(b) {
		select {
		case <-c.closedCh:
			return total, net.ErrClosed
		default:
		}
		n, err := unix.Write(c.fd, b[total:])
		if n > 0 {
			total += n
			if total == len(b) {
				return total, nil
			}
		}
		if err != nil && err != unix.EAGAIN && err != unix.EWOULDBLOCK {
			return total, err
		}
		c.wrMu.Lock()
		dl := c.writeDL
		c.wrMu.Unlock()
		if err := c.waitFD(unix.POLLOUT, dl); err != nil {
			return total, err
		}
	}
	return total, nil
}

func (c *btConn) waitFD(events int16, deadline time.Time) error {
	for {
		select {
		case <-c.closedCh:
			return net.ErrClosed
		default:
		}
		timeoutMs := 150
		if !deadline.IsZero() {
			rem := time.Until(deadline)
			if rem <= 0 {
				return osTimeoutErr()
			}
			if int(rem.Milliseconds()) < timeoutMs {
				timeoutMs = int(rem.Milliseconds())
				if timeoutMs < 1 {
					timeoutMs = 1
				}
			}
		}
		fds := []unix.PollFd{{Fd: int32(c.fd), Events: events}}
		n, err := unix.Poll(fds, timeoutMs)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if n > 0 {
			if fds[0].Revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
				return io.EOF
			}
			if fds[0].Revents&(events|unix.POLLHUP) != 0 {
				return nil
			}
		}
	}
}

type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }
func osTimeoutErr() error            { return timeoutError{} }

func setBTSecurityLow(fd int) {
	_ = unix.SetsockoptString(fd, unix.SOL_BLUETOOTH, btSecurityOpt, string([]byte{btSecurityLow, 0}))
}

func connectBTNonBlocking(ctx context.Context, fd int, sa unix.Sockaddr) error {
	if err := unix.SetNonblock(fd, true); err != nil {
		return err
	}
	setBTSecurityLow(fd)
	err := unix.Connect(fd, sa)
	if err == nil {
		return nil
	}
	if err != unix.EINPROGRESS && err != unix.EALREADY {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		timeoutMs := 150
		if dl, ok := ctx.Deadline(); ok {
			rem := time.Until(dl)
			if rem <= 0 {
				return ctx.Err()
			}
			if int(rem.Milliseconds()) < timeoutMs {
				timeoutMs = int(rem.Milliseconds())
				if timeoutMs < 1 {
					timeoutMs = 1
				}
			}
		}
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLOUT}}
		n, pErr := unix.Poll(fds, timeoutMs)
		if pErr == unix.EINTR {
			continue
		}
		if pErr != nil {
			return pErr
		}
		if n > 0 {
			soErr, gErr := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_ERROR)
			if gErr != nil {
				return gErr
			}
			if soErr != 0 {
				return unix.Errno(soErr)
			}
			return nil
		}
	}
}

func isTransientBTConnectErr(err error) bool {
	return errors.Is(err, unix.EHOSTDOWN) ||
		errors.Is(err, unix.EAGAIN) ||
		errors.Is(err, unix.ETIMEDOUT) ||
		errors.Is(err, unix.EBUSY) ||
		errors.Is(err, unix.ECONNRESET) ||
		errors.Is(err, context.DeadlineExceeded)
}

// DialRFCOMM discovers the NearbySharing RFCOMM channel via SDP and connects over AF_BLUETOOTH.
func DialRFCOMM(ctx context.Context, mac [6]byte, uuidBytes [16]byte) (net.Conn, error) {
	return dialRFCOMMWithAttempts(ctx, mac, uuidBytes, 3)
}

// DialRFCOMMOnce attempts a fast SDP lookup + RFCOMM connect with brief transient HCI retry.
func DialRFCOMMOnce(ctx context.Context, mac [6]byte, uuidBytes [16]byte) (net.Conn, error) {
	return dialRFCOMMWithAttempts(ctx, mac, uuidBytes, 2)
}

func dialRFCOMMWithAttempts(ctx context.Context, mac [6]byte, uuidBytes [16]byte, attempts int) (net.Conn, error) {
	releaseAgent, _ := AcquireAutoAcceptAgent()
	if releaseAgent != nil {
		defer releaseAgent()
	}
	ch, err := resolveRFCOMMChannel(ctx, mac, uuidBytes, attempts)
	if err != nil {
		return nil, fmt.Errorf("resolve RFCOMM channel for %s: %w", FormatMAC(mac), err)
	}

	// Allow Bluetooth controller (especially combo Wi-Fi/BT chips) to finish tearing
	// down the SDP L2CAP ACL link before paging RFCOMM on the same peer MAC.
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(200 * time.Millisecond):
	}

	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(300 * time.Millisecond):
			}
		}

		fd, sErr := unix.Socket(unix.AF_BLUETOOTH, unix.SOCK_STREAM, unix.BTPROTO_RFCOMM)
		if sErr != nil {
			return nil, fmt.Errorf("create RFCOMM socket: %w", sErr)
		}
		setBTSecurityLow(fd)

		dialCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		cErr := connectBTNonBlocking(dialCtx, fd, &unix.SockaddrRFCOMM{
			Addr:    reverseMAC(mac),
			Channel: ch,
		})
		cancel()
		if cErr != nil {
			_ = unix.Close(fd)
			lastErr = fmt.Errorf("connect RFCOMM %s ch %d: %w", FormatMAC(mac), ch, cErr)
			if !isTransientBTConnectErr(cErr) {
				return nil, lastErr
			}
			continue
		}

		conn, nErr := newBTConn(fd, btAddr{mac: "local"}, btAddr{mac: FormatMAC(mac), channel: ch})
		if nErr != nil {
			_ = unix.Close(fd)
			return nil, nErr
		}
		return conn, nil
	}
	return nil, lastErr
}

func resolveRFCOMMChannel(ctx context.Context, mac [6]byte, uuidBytes [16]byte, attempts int) (uint8, error) {
	if attempts < 1 {
		attempts = 1
	}
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
		}
		ch, err := resolveRFCOMMChannelOnce(ctx, mac, uuidBytes)
		if err == nil {
			return ch, nil
		}
		lastErr = err
		if !isTransientBTConnectErr(err) {
			break
		}
	}
	return 0, lastErr
}

func resolveRFCOMMChannelOnce(ctx context.Context, mac [6]byte, uuidBytes [16]byte) (uint8, error) {
	sdpCtx, cancel := context.WithTimeout(ctx, 5800*time.Millisecond)
	defer cancel()

	fd, err := unix.Socket(unix.AF_BLUETOOTH, unix.SOCK_STREAM, unix.BTPROTO_L2CAP)
	if err != nil {
		return 0, fmt.Errorf("create L2CAP SDP socket: %w", err)
	}

	if err := connectBTNonBlocking(sdpCtx, fd, &unix.SockaddrL2{
		PSM:  0x0001,
		Addr: reverseMAC(mac),
	}); err != nil {
		_ = unix.Close(fd)
		return 0, fmt.Errorf("connect L2CAP SDP: %w", err)
	}

	conn, err := newBTConn(fd, btAddr{mac: "local"}, btAddr{mac: FormatMAC(mac)})
	if err != nil {
		_ = unix.Close(fd)
		return 0, err
	}
	defer conn.Close()
	if dl, ok := sdpCtx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}

	var allAttrs []byte
	var cont []byte
	var txID uint16 = 1
	buf := make([]byte, 4096)

	for {
		req := buildSDPServiceSearchAttrReq(txID, uuidBytes, cont)
		txID++
		if _, err := conn.Write(req); err != nil {
			return 0, fmt.Errorf("write SDP request: %w", err)
		}
		n, err := conn.Read(buf)
		if err != nil {
			return 0, fmt.Errorf("read SDP response: %w", err)
		}
		part, nextCont, err := parseSDPServiceSearchAttrResp(buf[:n])
		if err != nil {
			return 0, err
		}
		allAttrs = append(allAttrs, part...)
		if len(nextCont) == 0 {
			break
		}
		cont = nextCont
	}

	return extractRFCOMMChannel(allAttrs)
}

type bluezProfile struct {
	onConn func(net.Conn)
}

func (p *bluezProfile) Release() *dbus.Error {
	return nil
}

func (p *bluezProfile) NewConnection(device dbus.ObjectPath, fd dbus.UnixFD, fdProps map[string]dbus.Variant) *dbus.Error {
	_ = fdProps
	conn, err := newBTConn(int(fd), btAddr{mac: "local"}, btAddr{mac: string(device)})
	if err != nil {
		_ = unix.Close(int(fd))
		return dbus.MakeFailedError(err)
	}
	go p.onConn(conn)
	return nil
}

func (p *bluezProfile) RequestDisconnection(device dbus.ObjectPath) *dbus.Error {
	_ = device
	return nil
}

// ListenRFCOMM registers a BlueZ SDP RFCOMM profile for uuidStr and forwards incoming connections.
func ListenRFCOMM(ctx context.Context, uuidStr string, onConn func(net.Conn)) (func(), error) {
	conn, err := dbus.SystemBusPrivate()
	if err != nil {
		return nil, fmt.Errorf("connect system D-Bus: %w", err)
	}
	if err := conn.Auth(nil); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := conn.Hello(); err != nil {
		_ = conn.Close()
		return nil, err
	}

	id := profileSeq.Add(1)
	profPath := dbus.ObjectPath(fmt.Sprintf("/com/quickshare/btprofile/%d", id))
	prof := &bluezProfile{onConn: onConn}
	if err := conn.Export(prof, profPath, bluezProfileIf); err != nil {
		_ = conn.Close()
		return nil, err
	}

	opts := map[string]dbus.Variant{
		"Name":                  dbus.MakeVariant("NearbySharing"),
		"Role":                  dbus.MakeVariant("server"),
		"Channel":               dbus.MakeVariant(uint16(0)),
		"RequireAuthentication": dbus.MakeVariant(false),
		"RequireAuthorization":  dbus.MakeVariant(false),
		"AutoConnect":           dbus.MakeVariant(false),
	}
	mgr := conn.Object(bluezService, bluezProfileMgrPath)
	if call := mgr.CallWithContext(ctx, bluezProfileMgrIf+".RegisterProfile", 0, profPath, uuidStr, opts); call.Err != nil {
		_ = conn.Export(nil, profPath, bluezProfileIf)
		_ = conn.Close()
		return nil, fmt.Errorf("register BlueZ RFCOMM profile: %w", call.Err)
	}
	releaseAgent, _ := AcquireAutoAcceptAgent()

	var once sync.Once
	doneCh := make(chan struct{})
	stop := func() {
		once.Do(func() {
			close(doneCh)
			_ = mgr.Call(bluezProfileMgrIf+".UnregisterProfile", 0, profPath).Err
			_ = conn.Export(nil, profPath, bluezProfileIf)
			_ = conn.Close()
			if releaseAgent != nil {
				releaseAgent()
			}
		})
	}
	go func() {
		select {
		case <-ctx.Done():
			stop()
		case <-doneCh:
		}
	}()
	return stop, nil
}
