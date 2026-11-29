package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/amitpadhan525/quickshare-cli/internal/pb/connections"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	"github.com/amitpadhan525/quickshare-cli/internal/wifi"
	"google.golang.org/protobuf/proto"
)

const maxHotspotRetries = 2

type upgradeState struct {
	mu                sync.Mutex
	inFlight          bool
	hotspotTried      bool
	hotspotRetryCount int
	localAPStarted    bool
	lanOffered        bool
	preferLANOnce     bool
	declinedAPOnce    bool
	consentGate       bool
	consentAccepted   bool
	deferredHotspot   bool
	cleanups          []func()
	onStatus          func(string)
	localID           string
	peerID            string
	allowWifiAP       bool
	upgradePort       int
	acceptUpgradeFn   func(remoteEndpointID string) (<-chan Transport, func())
	peerMediums       []connections.ConnectionRequestFrame_Medium
	peerMeta          *connections.MediumMetadata
}

func (u *upgradeState) onConsentAccepted(ctx context.Context, wc *wireConn) {
	u.mu.Lock()
	u.consentAccepted = true
	shouldRun := u.deferredHotspot
	u.deferredHotspot = false
	u.mu.Unlock()
	if shouldRun {
		u.offerLocalHotspotUpgrade(ctx, wc, false)
	}
}

func (u *upgradeState) isInFlight() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.inFlight
}

func (u *upgradeState) hasDeclinedOnce() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.declinedAPOnce
}

func (u *upgradeState) isHostingHotspot() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.localAPStarted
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

func (u *upgradeState) setPeerContext(peerID string, mediums []connections.ConnectionRequestFrame_Medium, meta *connections.MediumMetadata) {
	u.mu.Lock()
	u.peerID = peerID
	u.peerMediums = append([]connections.ConnectionRequestFrame_Medium(nil), mediums...)
	u.peerMeta = meta
	u.mu.Unlock()
}

func (u *upgradeState) peerSupportsMedium(target connections.ConnectionRequestFrame_Medium) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, m := range u.peerMediums {
		if m == target {
			return true
		}
	}
	return false
}

func newClientIntroductionFrame(endpointID string, disEnc bool) *connections.OfflineFrame {
	ver := connections.OfflineFrame_V1
	ft := connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION
	ev := connections.BandwidthUpgradeNegotiationFrame_CLIENT_INTRODUCTION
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
						AddressCandidates: []*connections.ServiceAddress{
							{IpAddress: ipBytes, Port: &p32},
						},
					},
				},
			},
		},
	}
}

func newWifiHotspotUpgradePathFrame(ssid, password, gateway string, port int, freq int32) *connections.OfflineFrame {
	ver := connections.OfflineFrame_V1
	ft := connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION
	ev := connections.BandwidthUpgradeNegotiationFrame_UPGRADE_PATH_AVAILABLE
	med := connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_HOTSPOT
	p32 := int32(port)
	if freq <= 0 {
		freq = -1
	}
	ack := true
	disEnc := false
	creds := &connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WifiHotspotCredentials{
		Ssid:      &ssid,
		Password:  &password,
		Port:      &p32,
		Gateway:   &gateway,
		Frequency: &freq,
	}
	if gwIP := net.ParseIP(gateway); gwIP != nil {
		ipBytes := gwIP.To4()
		if ipBytes == nil {
			ipBytes = gwIP.To16()
		}
		if len(ipBytes) > 0 {
			creds.AddressCandidates = []*connections.ServiceAddress{
				{IpAddress: ipBytes, Port: &p32},
			}
		}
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
					WifiHotspotCredentials:        creds,
				},
			},
		},
	}
}

func newWifiDirectUpgradePathFrame(ssid, password, gateway string, port int, freq int32) *connections.OfflineFrame {
	ver := connections.OfflineFrame_V1
	ft := connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION
	ev := connections.BandwidthUpgradeNegotiationFrame_UPGRADE_PATH_AVAILABLE
	med := connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_DIRECT
	p32 := int32(port)
	if freq <= 0 {
		freq = 2437
	}
	ack := true
	disEnc := false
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
					WifiDirectCredentials: &connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WifiDirectCredentials{
						Ssid:      &ssid,
						Password:  &password,
						Port:      &p32,
						Frequency: &freq,
						Gateway:   &gateway,
					},
				},
			},
		},
	}
}

func newUpgradePathRequestFrame(med connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_Medium) *connections.OfflineFrame {
	ver := connections.OfflineFrame_V1
	ft := connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION
	ev := connections.BandwidthUpgradeNegotiationFrame_UPGRADE_PATH_REQUEST
	supports5G := wifi.Supports5GHz()
	hsClient := true
	hsHost := wifi.CanHostHotspot()
	wdClient := true
	return &connections.OfflineFrame{
		Version: &ver,
		V1: &connections.V1Frame{
			Type: &ft,
			BandwidthUpgradeNegotiation: &connections.BandwidthUpgradeNegotiationFrame{
				EventType: &ev,
				UpgradePathInfo: &connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo{
					Medium: &med,
					UpgradePathRequest: &connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_UpgradePathRequest{
						Mediums: []connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_Medium{med},
						MediumMetaData: &connections.MediumMetadata{
							Supports_5Ghz: &supports5G,
							MediumRole: &connections.MediumRole{
								SupportWifiHotspotClient:     &hsClient,
								SupportWifiHotspotHost:       &hsHost,
								SupportWifiDirectGroupClient: &wdClient,
							},
						},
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
		med := info.GetMedium()
		u.mu.Lock()
		if u.inFlight {
			u.mu.Unlock()
			return
		}
		// Prefer sharing existing Wi-Fi LAN over tearing down Wi-Fi for SoftAP/Direct:
		// decline the very first AP offer once if we already have an active IPv4 LAN interface.
		if u.preferLANOnce && !u.declinedAPOnce &&
			(med == connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_DIRECT ||
				med == connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_HOTSPOT) &&
			primaryLocalIPv4() != nil {
			u.declinedAPOnce = true
			u.mu.Unlock()
			u.status("Preferring Wi-Fi LAN if available; requesting LAN fallback...")
			_ = wc.writeOfflineFrame(newUpgradeFailureFrame(med))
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

	case connections.BandwidthUpgradeNegotiationFrame_UPGRADE_PATH_REQUEST:
		req := bwu.GetUpgradePathInfo().GetUpgradePathRequest()
		if !u.allowWifiAP {
			return
		}
		wantsDirect := bwu.GetUpgradePathInfo().GetMedium() == connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_DIRECT
		wantsHotspot := bwu.GetUpgradePathInfo().GetMedium() == connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_HOTSPOT
		if req != nil {
			for _, m := range req.GetMediums() {
				if m == connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_DIRECT {
					wantsDirect = true
				}
				if m == connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_HOTSPOT {
					wantsHotspot = true
				}
			}
		}
		if (wantsDirect || wantsHotspot) && wifi.CanHostHotspot() {
			u.offerLocalHotspotUpgrade(ctx, wc, wantsDirect)
		} else {
			_ = wc.writeOfflineFrame(newUpgradeFailureFrame(bwu.GetUpgradePathInfo().GetMedium()))
		}

	case connections.BandwidthUpgradeNegotiationFrame_UPGRADE_FAILURE:
		med := bwu.GetUpgradePathInfo().GetMedium()
		if med == connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_LAN {
			u.mu.Lock()
			offered := u.lanOffered
			u.mu.Unlock()
			if offered && u.allowWifiAP {
				u.startHotspotUpgrade(ctx, wc)
			}
		} else if med == connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_HOTSPOT {
			u.mu.Lock()
			alreadyStarted := u.localAPStarted
			canRetry := u.hotspotRetryCount < maxHotspotRetries
			if canRetry && !alreadyStarted {
				u.hotspotRetryCount++
			}
			u.mu.Unlock()
			if !alreadyStarted && canRetry && u.allowWifiAP && wifi.CanHostHotspot() {
				u.offerLocalHotspotUpgrade(ctx, wc, false)
			}
		}

	case connections.BandwidthUpgradeNegotiationFrame_LAST_WRITE_TO_PRIOR_CHANNEL:
		wc.handleLastWriteOnPrior()

	case connections.BandwidthUpgradeNegotiationFrame_SAFE_TO_CLOSE_PRIOR_CHANNEL:
		if wc.completeReaderUpgrade() {
			u.status("Upgraded transport to high-speed Wi-Fi")
		}
	}
}

func (u *upgradeState) acceptUpgradePath(ctx context.Context, wc *wireConn, info *connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo) error {
	dialCtx, cancel := context.WithTimeout(ctx, 14*time.Second)
	defer cancel()

	var newConn Transport
	var err error

	switch info.GetMedium() {
	case connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_LAN:
		wls := info.GetWifiLanSocket()
		if wls == nil {
			return errors.New("incomplete WIFI_LAN upgrade info")
		}
		targets := collectAddressTargets(wls.GetAddressCandidates(), wls.GetIpAddress(), int(wls.GetWifiPort()), "")
		if len(targets) == 0 {
			return errors.New("incomplete WIFI_LAN upgrade info")
		}
		u.status(fmt.Sprintf("Upgrading channel to Wi-Fi LAN (%s)...", targets[0]))
		newConn, err = dialFirstTarget(dialCtx, MediumWifiLAN, targets, 2500*time.Millisecond)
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
		cleanup, ifaceName, cErr := wifi.ConnectTemporary(dialCtx, cred.GetSsid(), cred.GetPassword())
		if cErr != nil {
			return cErr
		}
		port := int(cred.GetPort())
		targets := collectHotspotTargets(cred, ifaceName, port)
		newConn, err = dialFirstTarget(dialCtx, MediumWifiHotspot, targets, 6*time.Second)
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
			var v6c net.Conn
			v6c, err = wifi.DialIPv6LinkLocal(dialCtx, cred.GetIpV6Address(), ifaceName, port)
			if v6c != nil {
				newConn = NewNetConnTransport(v6c, MediumWifiDirect)
			}
		}
		if newConn == nil {
			var fallbackTargets []string
			addGW := func(gw string) {
				if gw != "" && gw != "0.0.0.0" {
					fallbackTargets = append(fallbackTargets, net.JoinHostPort(gw, strconv.Itoa(port)))
				}
			}
			addGW(cred.GetGateway())
			addGW(wifi.DefaultGateway(ifaceName))
			if len(fallbackTargets) == 0 {
				addGW("192.168.49.1")
			}
			if len(fallbackTargets) > 0 {
				newConn, err = dialFirstTarget(dialCtx, MediumWifiDirect, fallbackTargets, 6*time.Second)
			}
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

	// Send plaintext CLIENT_INTRODUCTION on the new socket before switching traffic,
	// echoing peer's supports_disabling_encryption setting per open-quickshare.
	disEnc := info.GetSupportsDisablingEncryption()
	introBytes, err := proto.Marshal(newClientIntroductionFrame(u.localID, disEnc))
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

	return wc.commitWriterUpgradeWithOptions(newConn, disEnc)
}

func collectAddressTargets(cands []*connections.ServiceAddress, fallbackIP []byte, fallbackPort int, ifaceName string) []string {
	var out []string
	seen := make(map[string]struct{})
	add := func(host string, port int) {
		if host == "" || port <= 0 {
			return
		}
		target := net.JoinHostPort(host, strconv.Itoa(port))
		if _, ok := seen[target]; !ok {
			seen[target] = struct{}{}
			out = append(out, target)
		}
	}
	for _, c := range cands {
		p := int(c.GetPort())
		if p <= 0 {
			p = fallbackPort
		}
		if ip := net.IP(c.GetIpAddress()); len(ip) == 4 || len(ip) == 16 {
			host := ip.String()
			if ip.To4() == nil && ip.IsLinkLocalUnicast() && ifaceName != "" {
				host = host + "%" + ifaceName
			}
			add(host, p)
		}
	}
	if len(fallbackIP) == 4 || len(fallbackIP) == 16 {
		add(net.IP(fallbackIP).String(), fallbackPort)
	}
	return out
}

func collectHotspotTargets(cred *connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WifiHotspotCredentials, ifaceName string, port int) []string {
	out := collectAddressTargets(cred.GetAddressCandidates(), nil, port, ifaceName)
	seen := make(map[string]struct{}, len(out))
	for _, t := range out {
		seen[t] = struct{}{}
	}
	addHost := func(host string) {
		if host == "" || host == "0.0.0.0" {
			return
		}
		target := net.JoinHostPort(host, strconv.Itoa(port))
		if _, ok := seen[target]; !ok {
			seen[target] = struct{}{}
			out = append(out, target)
		}
	}
	addHost(cred.GetGateway())
	if ifaceName != "" {
		addHost(wifi.DefaultGateway(ifaceName))
	}
	if len(out) == 0 {
		addHost(wifi.DefaultGateway(""))
		addHost("192.168.43.1")
	}
	return out
}

func dialFirstTarget(ctx context.Context, medium Medium, targets []string, perTargetTimeout time.Duration) (Transport, error) {
	var lastErr error
	for _, target := range targets {
		c, err := (&net.Dialer{Timeout: perTargetTimeout}).DialContext(ctx, "tcp", target)
		if err == nil {
			return NewNetConnTransport(c, medium), nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = errors.New("no upgrade target address")
	}
	return nil, lastErr
}

// startBestWifiUpgrade picks WIFI_LAN when the peer plausibly shares the local subnet,
// falling back immediately (or on UPGRADE_FAILURE / timeout) to WIFI_HOTSPOT when off-LAN.
func (u *upgradeState) startBestWifiUpgrade(ctx context.Context, wc *wireConn) {
	u.mu.Lock()
	meta := u.peerMeta
	u.mu.Unlock()

	supportsLAN := u.peerSupportsMedium(connections.ConnectionRequestFrame_WIFI_LAN)
	supportsHotspot := u.peerSupportsMedium(connections.ConnectionRequestFrame_WIFI_HOTSPOT)

	localIP := primaryLocalIPv4()
	var peerIP net.IP
	if meta != nil && len(meta.GetIpAddress()) == 4 {
		peerIP = net.IP(meta.GetIpAddress()).To4()
	}

	canTryLAN := supportsLAN && localIP != nil && (peerIP == nil || sameSubnet24(localIP, peerIP))
	if canTryLAN {
		u.mu.Lock()
		u.lanOffered = true
		u.mu.Unlock()
		u.offerLocalWifiLanUpgrade(ctx, wc, func() {
			if supportsHotspot {
				u.startHotspotUpgrade(ctx, wc)
			}
		})
		return
	}

	if supportsHotspot {
		u.startHotspotUpgrade(ctx, wc)
	}
}

func sameSubnet24(a, b net.IP) bool {
	a4, b4 := a.To4(), b.To4()
	if a4 == nil || b4 == nil {
		return false
	}
	return a4[0] == b4[0] && a4[1] == b4[1] && a4[2] == b4[2]
}

func (u *upgradeState) startHotspotUpgrade(ctx context.Context, wc *wireConn) {
	u.mu.Lock()
	if u.hotspotTried || !u.allowWifiAP {
		u.mu.Unlock()
		return
	}
	u.hotspotTried = true
	meta := u.peerMeta
	canAskPeer := meta != nil && meta.GetMediumRole().GetSupportWifiHotspotHost()
	canHost := wifi.CanHostHotspot()
	fwBlocksRandom := wifi.IsFirewallBlockingRandomPorts() && u.upgradePort == 0
	u.mu.Unlock()

	// Prefer asking the peer (Android phone) to host its hotspot when supported so our
	// outbound TCP dial bypasses host firewalls (e.g. ufw). Fall back to local SoftAP if
	// the peer cannot host, rejects the request, or does not respond within 2.5s.
	if canAskPeer && (fwBlocksRandom || !canHost || wifi.IsFirewallBlockingRandomPorts()) {
		u.status("[BETA] Requesting peer Wi-Fi Hotspot for high-speed transfer...")
		if err := wc.writeOfflineFrame(newUpgradePathRequestFrame(connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_HOTSPOT)); err == nil {
			if canHost {
				go func() {
					t := time.NewTimer(2500 * time.Millisecond)
					defer t.Stop()
					select {
					case <-ctx.Done():
						return
					case <-t.C:
						u.mu.Lock()
						busy := u.inFlight || u.localAPStarted
						u.mu.Unlock()
						if !busy {
							u.offerLocalHotspotUpgrade(ctx, wc, false)
						}
					}
				}()
			}
			return
		}
	}

	if canHost {
		u.offerLocalHotspotUpgrade(ctx, wc, false)
	}
}

func (u *upgradeState) openUpgradeEndpoint() (port int, waitFn func(ctx context.Context, waitTimeout time.Duration) (Transport, error), closeFn func()) {
	if u.upgradePort > 0 && u.acceptUpgradeFn != nil {
		ch, unreg := u.acceptUpgradeFn(u.peerID)
		return u.upgradePort, func(ctx context.Context, waitTimeout time.Duration) (Transport, error) {
			t := time.NewTimer(waitTimeout)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-t.C:
				return nil, context.DeadlineExceeded
			case tr := <-ch:
				if tr == nil {
					return nil, errors.New("upgrade waiter closed")
				}
				return tr, nil
			}
		}, unreg
	}

	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		return 0, nil, func() {}
	}
	port = ln.Addr().(*net.TCPAddr).Port
	return port, func(ctx context.Context, waitTimeout time.Duration) (Transport, error) {
		acceptCtx, cancel := context.WithTimeout(ctx, waitTimeout)
		defer cancel()
		go func() {
			<-acceptCtx.Done()
			_ = ln.Close()
		}()
		c, aErr := ln.Accept()
		if aErr != nil {
			return nil, aErr
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		introRaw, rErr := protocol.ReadFrame(c)
		_ = c.SetReadDeadline(time.Time{})
		if rErr != nil {
			_ = c.Close()
			return nil, rErr
		}
		var introFrame connections.OfflineFrame
		if uErr := proto.Unmarshal(introRaw, &introFrame); uErr != nil ||
			introFrame.GetV1().GetBandwidthUpgradeNegotiation().GetEventType() != connections.BandwidthUpgradeNegotiationFrame_CLIENT_INTRODUCTION {
			_ = c.Close()
			return nil, errors.New("expected CLIENT_INTRODUCTION")
		}
		ackRaw, mErr := proto.Marshal(newClientIntroductionAckFrame())
		if mErr != nil {
			_ = c.Close()
			return nil, mErr
		}
		if wErr := protocol.WriteFrame(c, ackRaw); wErr != nil {
			_ = c.Close()
			return nil, wErr
		}
		return NewNetConnTransport(c, MediumWifiLAN), nil
	}, func() { _ = ln.Close() }
}

// NewClientIntroductionAckBytes marshals a Nearby CLIENT_INTRODUCTION_ACK OfflineFrame.
func NewClientIntroductionAckBytes() ([]byte, error) {
	return proto.Marshal(newClientIntroductionAckFrame())
}

func (u *upgradeState) offerLocalWifiLanUpgrade(ctx context.Context, wc *wireConn, onTimeout func()) {
	ip := primaryLocalIPv4()
	if ip == nil {
		if onTimeout != nil {
			onTimeout()
		}
		return
	}
	port, waitFn, closeFn := u.openUpgradeEndpoint()
	if port == 0 || waitFn == nil {
		return
	}

	go func() {
		defer closeFn()
		if err := wc.writeOfflineFrame(newWifiLanUpgradePathFrame(ip, port)); err != nil {
			return
		}
		newConn, err := waitFn(ctx, 2500*time.Millisecond)
		if err != nil {
			if ctx.Err() == nil && onTimeout != nil {
				onTimeout()
			}
			return
		}
		_ = wc.commitWriterUpgrade(newConn)
	}()
}

func (u *upgradeState) offerLocalHotspotUpgrade(ctx context.Context, wc *wireConn, asWifiDirect bool) {
	u.mu.Lock()
	if u.consentGate && !u.consentAccepted {
		u.deferredHotspot = true
		u.mu.Unlock()
		return
	}
	if u.localAPStarted || !u.allowWifiAP || u.inFlight || wc.isUpgraded() {
		u.mu.Unlock()
		return
	}
	u.localAPStarted = true
	meta := u.peerMeta
	u.mu.Unlock()

	port, waitFn, closeFn := u.openUpgradeEndpoint()
	if port == 0 || waitFn == nil {
		return
	}

	go func() {
		defer closeFn()
		var rnd [6]byte
		_, _ = rand.Read(rnd[:])
		ssid := "DIRECT-" + strings.ToUpper(hex.EncodeToString(rnd[:1])) + "-quickshare"
		pass := hex.EncodeToString(rnd[:]) // 12 hex chars (>= 8 WPA2 min)

		u.status(fmt.Sprintf("[BETA] Starting temporary Wi-Fi Hotspot (%s) for high-speed transfer...", ssid))
		gw, ifaceName, cleanup, hErr := wifi.StartHotspot(ctx, ssid, pass)
		if hErr != nil {
			u.status(fmt.Sprintf("[BETA] Local hotspot unavailable (%v), requesting peer hotspot...", hErr))
			if meta != nil && meta.GetMediumRole().GetSupportWifiHotspotHost() {
				_ = wc.writeOfflineFrame(newUpgradePathRequestFrame(connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_HOTSPOT))
			}
			return
		}
		u.addCleanup(cleanup)

		freq := wifi.Frequency(ifaceName)
		var offerFrame *connections.OfflineFrame
		if asWifiDirect {
			offerFrame = newWifiDirectUpgradePathFrame(ssid, pass, gw, port, freq)
		} else {
			offerFrame = newWifiHotspotUpgradePathFrame(ssid, pass, gw, port, freq)
		}
		if err := wc.writeOfflineFrame(offerFrame); err != nil {
			return
		}
		newConn, err := waitFn(ctx, 45*time.Second)
		if err != nil {
			if ctx.Err() == nil && meta != nil && meta.GetMediumRole().GetSupportWifiHotspotHost() {
				u.status("[BETA] Peer could not reach local hotspot, requesting peer hotspot...")
				_ = wc.writeOfflineFrame(newUpgradePathRequestFrame(connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_HOTSPOT))
			}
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
