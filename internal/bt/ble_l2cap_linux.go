//go:build linux

package bt

import (
	"context"
	"fmt"
	"net"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

func leAddrTypeCode(addrType string) uint8 {
	if addrType == "random" {
		return unix.BDADDR_LE_RANDOM
	}
	return unix.BDADDR_LE_PUBLIC
}

// DialBLEL2CAP connects to a remote Quick Share device over Bluetooth LE L2CAP CoC
// using its advertised dynamic PSM and performs Nearby's L2CAP validation + BlePacket handshake.
func DialBLEL2CAP(ctx context.Context, addr [6]byte, addrType string, psm uint16) (net.Conn, error) {
	if psm == 0 {
		return nil, fmt.Errorf("invalid zero BLE L2CAP PSM")
	}
	releaseAgent, _ := AcquireAutoAcceptAgent()
	if releaseAgent != nil {
		defer releaseAgent()
	}
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(350 * time.Millisecond):
			}
		}
		conn, err := dialBLEL2CAPOnce(ctx, addr, addrType, psm)
		if err == nil {
			return conn, nil
		}
		lastErr = err
		if !isTransientBTConnectErr(err) {
			break
		}
	}
	return nil, lastErr
}

func dialBLEL2CAPOnce(ctx context.Context, addr [6]byte, addrType string, psm uint16) (net.Conn, error) {
	fd, err := unix.Socket(unix.AF_BLUETOOTH, unix.SOCK_STREAM, unix.BTPROTO_L2CAP)
	if err != nil {
		return nil, fmt.Errorf("create BLE L2CAP socket: %w", err)
	}
	setBTSecurityLow(fd)

	dialCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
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
	framed, err := HandshakeBLEL2CAPClient(rawConn, quickShareSvcHash)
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
