//go:build linux

package bt

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"golang.org/x/sys/unix"
)

func leAddrTypeCode(addrType string) uint8 {
	if addrType == "random" {
		return unix.BDADDR_LE_RANDOM
	}
	return unix.BDADDR_LE_PUBLIC
}

// DialBLEL2CAP connects to a remote Quick Share device over Bluetooth LE L2CAP CoC
// using its advertised dynamic PSM and performs Nearby's L2CAP handshake (trying
// GmsCore u32-framed first, falling back to bare C++ commands if needed).
func DialBLEL2CAP(ctx context.Context, addr [6]byte, addrType string, psm uint16) (net.Conn, error) {
	if psm == 0 {
		return nil, fmt.Errorf("invalid zero BLE L2CAP PSM")
	}
	releaseAgent, _ := AcquireAutoAcceptAgent()
	if releaseAgent != nil {
		defer releaseAgent()
	}

	// Drop any cached BlueZ discovery ACL to this address and allow HCI to settle
	// so L2CAP connect() does not immediately return an unestablished ENOTCONN socket.
	disconnectBluezLEDevice(addr)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(400 * time.Millisecond):
	}

	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(500 * time.Millisecond):
			}
		}
		useBare := attempt == 4
		conn, err := dialBLEL2CAPOnce(ctx, addr, addrType, psm, useBare)
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if !isTransientBTConnectErr(err) && !errors.Is(err, unix.ENOTCONN) {
			if attempt == 0 {
				continue
			}
			break
		}
	}
	return nil, lastErr
}

func localAdapterMAC() [6]byte {
	conn, err := dbus.SystemBus()
	if err != nil {
		return [6]byte{}
	}
	var objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if err := conn.Object(bluezService, "/").Call("org.freedesktop.DBus.ObjectManager.GetManagedObjects", 0).Store(&objs); err != nil {
		return [6]byte{}
	}
	for _, ifaces := range objs {
		props, ok := ifaces["org.bluez.Adapter1"]
		if !ok {
			continue
		}
		powered, _ := props["Powered"].Value().(bool)
		if !powered {
			continue
		}
		addrStr, _ := props["Address"].Value().(string)
		if mac, err := ParseMAC(addrStr); err == nil && mac != ([6]byte{}) {
			return mac
		}
	}
	return [6]byte{}
}

func disconnectBluezLEDevice(addr [6]byte) {
	conn, err := dbus.SystemBus()
	if err != nil {
		return
	}
	macSuffix := strings.ToUpper(strings.ReplaceAll(FormatMAC(addr), ":", "_"))
	var objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if err := conn.Object(bluezService, "/").Call("org.freedesktop.DBus.ObjectManager.GetManagedObjects", 0).Store(&objs); err != nil {
		return
	}
	dCtx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	for p, ifaces := range objs {
		if _, ok := ifaces["org.bluez.Device1"]; !ok {
			continue
		}
		if strings.HasSuffix(string(p), "/dev_"+macSuffix) {
			_ = conn.Object(bluezService, p).CallWithContext(dCtx, "org.bluez.Device1.Disconnect", 0).Err
		}
	}
}

func setBTRecvMTU(fd int, mtu uint16) {
	// SOL_BLUETOOTH (274), BT_RCVMTU (13) from <bluetooth/bluetooth.h>;
	// matches open-quickshare RECV_MTU=4096 so kernel LE CoC doesn't clip >672B SDUs.
	var buf [2]byte
	buf[0] = byte(mtu)
	buf[1] = byte(mtu >> 8)
	_ = unix.SetsockoptString(fd, unix.SOL_BLUETOOTH, 13, string(buf[:]))
}

func dialBLEL2CAPOnce(ctx context.Context, addr [6]byte, addrType string, psm uint16, bare bool) (net.Conn, error) {
	fd, err := unix.Socket(unix.AF_BLUETOOTH, unix.SOCK_STREAM, unix.BTPROTO_L2CAP)
	if err != nil {
		return nil, fmt.Errorf("create BLE L2CAP socket: %w", err)
	}
	setBTSecurityLow(fd)
	setBTRecvMTU(fd, 4096)
	_ = unix.Bind(fd, &unix.SockaddrL2{
		PSM:      0,
		Addr:     reverseMAC(localAdapterMAC()),
		AddrType: unix.BDADDR_LE_PUBLIC,
	})

	dialCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	if err := connectBTNonBlocking(dialCtx, fd, &unix.SockaddrL2{
		PSM:      psm,
		Addr:     reverseMAC(addr),
		AddrType: leAddrTypeCode(addrType),
	}); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("connect BLE L2CAP %s psm %d: %w", FormatMAC(addr), psm, err)
	}

	rawConn, err := newBTConn(fd, btAddr{mac: "local"}, btAddr{mac: fmt.Sprintf("%s#l2cap-%d", FormatMAC(addr), psm)})
	if err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	_ = rawConn.SetDeadline(time.Now().Add(8 * time.Second))

	var framed net.Conn
	if bare {
		framed, err = handshakeBLEL2CAPClientBare(rawConn, quickShareSvcHash)
	} else {
		// Retry ENOTCONN on the first write when L2CAP ACL finishes establishing slightly after connect().
		retryWrite := func(data []byte) error {
			for i := 0; i < 10; i++ {
				if _, wErr := rawConn.Write(data); wErr == nil {
					return nil
				} else if !errors.Is(wErr, unix.ENOTCONN) {
					return wErr
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(250 * time.Millisecond):
				}
			}
			_, wErr := rawConn.Write(data)
			return wErr
		}
		framed, err = handshakeBLEL2CAPClientU32(rawConn, quickShareSvcHash, retryWrite)
	}
	if err != nil {
		_ = rawConn.Close()
		return nil, err
	}
	_ = rawConn.SetDeadline(time.Time{})
	return framed, nil
}

// ListenBLEL2CAP binds an unprivileged Bluetooth LE CoC L2CAP server socket on the local
// adapter, returns the dynamic PSM and cleanup callback, and hands accepted connections to onConn.
func ListenBLEL2CAP(ctx context.Context, adapterMAC [6]byte, slot0Fn func() []byte, onConn func(net.Conn)) (uint16, func(), error) {
	fd, err := unix.Socket(unix.AF_BLUETOOTH, unix.SOCK_STREAM|unix.SOCK_NONBLOCK, unix.BTPROTO_L2CAP)
	if err != nil {
		return 0, nil, fmt.Errorf("create BLE L2CAP listener socket: %w", err)
	}
	setBTSecurityLow(fd)
	setBTRecvMTU(fd, 4096)

	if adapterMAC == ([6]byte{}) {
		adapterMAC = localAdapterMAC()
	}
	sa := &unix.SockaddrL2{
		PSM:      0,
		Addr:     reverseMAC(adapterMAC),
		AddrType: unix.BDADDR_LE_PUBLIC,
	}
	if err := unix.Bind(fd, sa); err != nil {
		// Fall back to BDADDR_ANY if adapter MAC bind is rejected.
		if adapterMAC != ([6]byte{}) {
			sa.Addr = [6]byte{}
			err = unix.Bind(fd, sa)
		}
		if err != nil {
			_ = unix.Close(fd)
			return 0, nil, fmt.Errorf("bind BLE L2CAP listener: %w", err)
		}
	}
	if err := unix.Listen(fd, 8); err != nil {
		_ = unix.Close(fd)
		return 0, nil, fmt.Errorf("listen BLE L2CAP: %w", err)
	}
	bound, err := unix.Getsockname(fd)
	if err != nil {
		_ = unix.Close(fd)
		return 0, nil, fmt.Errorf("getsockname BLE L2CAP: %w", err)
	}
	l2sa, ok := bound.(*unix.SockaddrL2)
	if !ok || l2sa.PSM == 0 {
		_ = unix.Close(fd)
		return 0, nil, fmt.Errorf("unexpected BLE L2CAP bound address %T", bound)
	}
	psm := l2sa.PSM
	releaseAgent, _ := AcquireAutoAcceptAgent()

	var once sync.Once
	closedCh := make(chan struct{})
	stop := func() {
		once.Do(func() {
			close(closedCh)
			_ = unix.Shutdown(fd, unix.SHUT_RDWR)
			_ = unix.Close(fd)
			if releaseAgent != nil {
				releaseAgent()
			}
		})
	}

	go func() {
		select {
		case <-ctx.Done():
			stop()
		case <-closedCh:
		}
	}()

	go func() {
		for {
			select {
			case <-closedCh:
				return
			default:
			}
			fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
			n, pErr := unix.Poll(fds, 200)
			if pErr == unix.EINTR {
				continue
			}
			if pErr != nil || n == 0 {
				continue
			}
			if fds[0].Revents&(unix.POLLERR|unix.POLLNVAL|unix.POLLHUP) != 0 {
				return
			}
			cfd, peerSA, aErr := unix.Accept(fd)
			if aErr != nil {
				if aErr == unix.EAGAIN || aErr == unix.EWOULDBLOCK || aErr == unix.EINTR {
					continue
				}
				return
			}
			remoteStr := fmt.Sprintf("ble-l2cap#%d", psm)
			if rsa, ok := peerSA.(*unix.SockaddrL2); ok {
				remoteStr = FormatMAC(reverseMAC(rsa.Addr))
			}
			rawConn, err := newBTConn(cfd, btAddr{mac: fmt.Sprintf("local#l2cap-%d", psm)}, btAddr{mac: remoteStr})
			if err != nil {
				_ = unix.Close(cfd)
				continue
			}
			go func(rc net.Conn) {
				_ = rc.SetDeadline(time.Now().Add(8 * time.Second))
				conn, hErr := HandshakeBLEL2CAPServer(rc, quickShareSvcHash, slot0Fn)
				if hErr != nil {
					_ = rc.Close()
					return
				}
				_ = conn.SetDeadline(time.Time{})
				onConn(conn)
			}(rawConn)
		}
	}()

	return psm, stop, nil
}
