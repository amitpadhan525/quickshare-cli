package session

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/amitpadhan525/quickshare-cli/internal/pb/connections"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	"github.com/amitpadhan525/quickshare-cli/internal/wifi"
	"google.golang.org/protobuf/proto"
)

type upgradeState struct {
	mu          sync.Mutex
	inFlight    bool
	cleanups    []func()
	onStatus    func(string)
	localID     string
	allowWifiAP bool
}

func (u *upgradeState) addCleanup(fn func()) {
	if fn == nil {
		return
	}
	u.mu.Lock()
	u.cleanups = append(u.cleanups, fn)
	u.mu.Unlock()
}

func (u *upgradeState) closeAll() {
	u.mu.Lock()
	list := u.cleanups
	u.cleanups = nil
	u.mu.Unlock()
	for i := len(list) - 1; i >= 0; i-- {
		list[i]()
	}
}

func (u *upgradeState) status(msg string) {
	if u != nil && u.onStatus != nil {
		u.onStatus(msg)
	}
}

func newClientIntroductionFrame(endpointID string) *connections.OfflineFrame {
	ver := connections.OfflineFrame_V1
	ft := connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION
	ev := connections.BandwidthUpgradeNegotiationFrame_CLIENT_INTRODUCTION
	disEnc := false
	return &connections.OfflineFrame{
		Version: &ver,
		V1: &connections.V1Frame{
			Type: &ft,
			BandwidthUpgradeNegotiation: &connections.BandwidthUpgradeNegotiationFrame{
				EventType: &ev,
				ClientIntroduction: &connections.BandwidthUpgradeNegotiationFrame_ClientIntroduction{
					EndpointId:                  &endpointID,
					SupportsDisablingEncryption: &disEnc,
				},
			},
		},
	}
}

func newClientIntroductionAckFrame() *connections.OfflineFrame {
	ver := connections.OfflineFrame_V1
	ft := connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION
	ev := connections.BandwidthUpgradeNegotiationFrame_CLIENT_INTRODUCTION_ACK
	return &connections.OfflineFrame{
		Version: &ver,
		V1: &connections.V1Frame{
			Type: &ft,
			BandwidthUpgradeNegotiation: &connections.BandwidthUpgradeNegotiationFrame{
				EventType:             &ev,
				ClientIntroductionAck: &connections.BandwidthUpgradeNegotiationFrame_ClientIntroductionAck{},
			},
		},
	}
}

func newBandwidthUpgradeEventFrame(ev connections.BandwidthUpgradeNegotiationFrame_EventType) *connections.OfflineFrame {
	ver := connections.OfflineFrame_V1
	ft := connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION
	return &connections.OfflineFrame{
		Version: &ver,
		V1: &connections.V1Frame{
			Type: &ft,
			BandwidthUpgradeNegotiation: &connections.BandwidthUpgradeNegotiationFrame{
				EventType: &ev,
			},
		},
	}
}

func newUpgradeFailureFrame(med connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_Medium) *connections.OfflineFrame {
	ver := connections.OfflineFrame_V1
	ft := connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION
	ev := connections.BandwidthUpgradeNegotiationFrame_UPGRADE_FAILURE
	return &connections.OfflineFrame{
		Version: &ver,
		V1: &connections.V1Frame{
			Type: &ft,
			BandwidthUpgradeNegotiation: &connections.BandwidthUpgradeNegotiationFrame{
				EventType: &ev,
				UpgradePathInfo: &connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo{
					Medium: &med,
				},
			},
		},
	}
}

func newWifiLanUpgradePathFrame(ip net.IP, port int) *connections.OfflineFrame {
	ver := connections.OfflineFrame_V1
	ft := connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION
	ev := connections.BandwidthUpgradeNegotiationFrame_UPGRADE_PATH_AVAILABLE
	med := connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_LAN
	p32 := int32(port)
	ack := true
	disEnc := false
	ipBytes := ip.To4()
	if ipBytes == nil {
		ipBytes = ip.To16()
	}
	return &connections.OfflineFrame{
		Version: &ver,
		V1: &connections.V1Frame{
			Type: &ft,
			BandwidthUpgradeNegotiation: &connections.BandwidthUpgradeNegotiationFrame{
				EventType: &ev,
				UpgradePathInfo: &connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo{
					Medium:                        &med,
					SupportsDisablingEncryption:   &disEnc,
					SupportsClientIntroductionAck: &ack,
					WifiLanSocket: &connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WifiLanSocket{
						IpAddress: ipBytes,
						WifiPort:  &p32,
					},
				},
			},
		},
	}
}

func (u *upgradeState) handleFrame(ctx context.Context, wc *wireConn, frame *connections.OfflineFrame) {
	bwu := frame.GetV1().GetBandwidthUpgradeNegotiation()
	if bwu == nil {
		return
	}
	switch bwu.GetEventType() {
	case connections.BandwidthUpgradeNegotiationFrame_UPGRADE_PATH_AVAILABLE:
		info := bwu.GetUpgradePathInfo()
		if info == nil {
			return
		}
		u.mu.Lock()
		if u.inFlight {
			u.mu.Unlock()
			return
		}
		u.inFlight = true
		u.mu.Unlock()

		go func() {
			defer func() {
				u.mu.Lock()
				u.inFlight = false
				u.mu.Unlock()
			}()
			if err := u.acceptUpgradePath(ctx, wc, info); err != nil {
				u.status(fmt.Sprintf("Wi-Fi upgrade skipped (%v), continuing over current link", err))
				_ = wc.writeOfflineFrame(newUpgradeFailureFrame(info.GetMedium()))
			}
		}()

	case connections.BandwidthUpgradeNegotiationFrame_LAST_WRITE_TO_PRIOR_CHANNEL:
		if wc.completeReaderUpgrade() {
			_ = wc.writeOfflineFrame(newBandwidthUpgradeEventFrame(connections.BandwidthUpgradeNegotiationFrame_SAFE_TO_CLOSE_PRIOR_CHANNEL))
			u.status("Upgraded transport to high-speed Wi-Fi")
		}
	}
}

func (u *upgradeState) acceptUpgradePath(ctx context.Context, wc *wireConn, info *connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo) error {
	dialCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	var newConn net.Conn
	var err error

	switch info.GetMedium() {
	case connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_LAN:
		wls := info.GetWifiLanSocket()
		if wls == nil || len(wls.GetIpAddress()) == 0 || wls.GetWifiPort() <= 0 {
			return errors.New("incomplete WIFI_LAN upgrade info")
		}
		ip := net.IP(wls.GetIpAddress())
		u.status(fmt.Sprintf("Upgrading channel to Wi-Fi LAN (%s:%d)...", ip.String(), wls.GetWifiPort()))
		newConn, err = (&net.Dialer{Timeout: 2500 * time.Millisecond}).DialContext(dialCtx, "tcp", net.JoinHostPort(ip.String(), strconv.Itoa(int(wls.GetWifiPort()))))
		if err != nil {
			return err
		}

	case connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_HOTSPOT:
		cred := info.GetWifiHotspotCredentials()
		if cred == nil || cred.GetSsid() == "" || cred.GetPort() <= 0 {
			return errors.New("incomplete WIFI_HOTSPOT upgrade info")
		}
		if !u.allowWifiAP {
			return errors.New("Wi-Fi hotspot switching disabled")
		}
		u.status(fmt.Sprintf("[BETA] Joining temporary Wi-Fi Hotspot %q...", cred.GetSsid()))
		cleanup, _, cErr := wifi.ConnectTemporary(dialCtx, cred.GetSsid(), cred.GetPassword())
		if cErr != nil {
			return cErr
		}
		gw := cred.GetGateway()
		if gw == "" || gw == "0.0.0.0" {
			gw = "192.168.43.1"
		}
		newConn, err = (&net.Dialer{Timeout: 8 * time.Second}).DialContext(dialCtx, "tcp", net.JoinHostPort(gw, strconv.Itoa(int(cred.GetPort()))))
		if err != nil {
			cleanup()
			return err
		}
		u.addCleanup(cleanup)

	case connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_DIRECT:
		cred := info.GetWifiDirectCredentials()
		if cred == nil || cred.GetPort() <= 0 {
			return errors.New("incomplete WIFI_DIRECT upgrade info")
		}
		if !u.allowWifiAP {
			return errors.New("Wi-Fi Direct switching disabled")
		}
		var cleanup func()
		var ifaceName string
		if cred.GetSsid() != "" {
			u.status(fmt.Sprintf("[BETA] Joining Wi-Fi Direct group %q...", cred.GetSsid()))
			var cErr error
			cleanup, ifaceName, cErr = wifi.ConnectTemporary(dialCtx, cred.GetSsid(), cred.GetPassword())
			if cErr != nil {
				return cErr
			}
		}
		port := int(cred.GetPort())
		if len(cred.GetIpV6Address()) == 16 {
			newConn, err = wifi.DialIPv6LinkLocal(dialCtx, cred.GetIpV6Address(), ifaceName, port)
		}
		if newConn == nil && cred.GetGateway() != "" && cred.GetGateway() != "0.0.0.0" {
			newConn, err = (&net.Dialer{Timeout: 8 * time.Second}).DialContext(dialCtx, "tcp", net.JoinHostPort(cred.GetGateway(), strconv.Itoa(port)))
		}
		if newConn == nil {
			if cleanup != nil {
				cleanup()
			}
			if err != nil {
				return err
			}
			return errors.New("no reachable Wi-Fi Direct address")
		}
		u.addCleanup(cleanup)

	default:
		return fmt.Errorf("unsupported upgrade medium %v", info.GetMedium())
	}

	// Send plaintext CLIENT_INTRODUCTION on the new socket before switching traffic.
	introBytes, err := proto.Marshal(newClientIntroductionFrame(u.localID))
	if err != nil {
		_ = newConn.Close()
		return err
	}
	if err := protocol.WriteFrame(newConn, introBytes); err != nil {
		_ = newConn.Close()
		return fmt.Errorf("write CLIENT_INTRODUCTION: %w", err)
	}
	if info.GetSupportsClientIntroductionAck() {
		_ = newConn.SetReadDeadline(time.Now().Add(6 * time.Second))
		ackRaw, err := protocol.ReadFrame(newConn)
		_ = newConn.SetReadDeadline(time.Time{})
		if err != nil {
			_ = newConn.Close()
			return fmt.Errorf("read CLIENT_INTRODUCTION_ACK: %w", err)
		}
		var ackFrame connections.OfflineFrame
		if err := proto.Unmarshal(ackRaw, &ackFrame); err != nil ||
			ackFrame.GetV1().GetBandwidthUpgradeNegotiation().GetEventType() != connections.BandwidthUpgradeNegotiationFrame_CLIENT_INTRODUCTION_ACK {
			_ = newConn.Close()
			return errors.New("invalid CLIENT_INTRODUCTION_ACK")
		}
	}

	return wc.commitWriterUpgrade(newConn)
}

func (u *upgradeState) offerLocalWifiLanUpgrade(ctx context.Context, wc *wireConn) {
	ip := primaryLocalIPv4()
	if ip == nil {
		return
	}
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		return
	}
	port := ln.Addr().(*net.TCPAddr).Port

	go func() {
		defer ln.Close()
		acceptCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
		defer cancel()
		go func() {
			<-acceptCtx.Done()
			_ = ln.Close()
		}()

		if err := wc.writeOfflineFrame(newWifiLanUpgradePathFrame(ip, port)); err != nil {
			return
		}
		newConn, err := ln.Accept()
		if err != nil {
			return
		}
		_ = newConn.SetReadDeadline(time.Now().Add(5 * time.Second))
		introRaw, err := protocol.ReadFrame(newConn)
		_ = newConn.SetReadDeadline(time.Time{})
		if err != nil {
			_ = newConn.Close()
			return
		}
		var introFrame connections.OfflineFrame
		if err := proto.Unmarshal(introRaw, &introFrame); err != nil ||
			introFrame.GetV1().GetBandwidthUpgradeNegotiation().GetEventType() != connections.BandwidthUpgradeNegotiationFrame_CLIENT_INTRODUCTION {
			_ = newConn.Close()
			return
		}
		ackRaw, err := proto.Marshal(newClientIntroductionAckFrame())
		if err != nil {
			_ = newConn.Close()
			return
		}
		if err := protocol.WriteFrame(newConn, ackRaw); err != nil {
			_ = newConn.Close()
			return
		}
		_ = wc.commitWriterUpgrade(newConn)
	}()
}

func primaryLocalIPv4() net.IP {
	conn, err := net.DialTimeout("udp4", "1.1.1.1:80", 200*time.Millisecond)
	if err != nil {
		return nil
	}
	defer conn.Close()
	if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		ip4 := addr.IP.To4()
		if ip4 != nil && !ip4.IsLoopback() {
			return ip4
		}
	}
	return nil
}
