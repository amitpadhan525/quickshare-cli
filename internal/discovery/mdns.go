package discovery

import (
	"context"
	"fmt"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/amitpadhan525/quickshare-cli/internal/ble"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	"github.com/grandcat/zeroconf"
)

// Peer represents a discovered Quick Share endpoint on the local network.
type Peer struct {
	EndpointID string
	Name       string
	DeviceType protocol.DeviceType
	Visible    bool
	QRCodeData []byte
	IPs        []net.IP
	Port       int
	HostName   string
}

// Merge combines IPs and falls back to p.Name when other.Name is empty.
func (p Peer) Merge(other Peer) Peer {
	other.IPs = mergeIPs(p.IPs, other.IPs)
	if other.Name == "" {
		other.Name = p.Name
	}
	return other
}

// Addrs returns candidate host:port addresses ordered with IPv4 first.
func (p Peer) Addrs() []string {
	var v4, v6 []string
	seen := make(map[string]struct{})
	for _, ip := range p.IPs {
		if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
			continue
		}
		s := ip.String()
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		hp := net.JoinHostPort(s, strconv.Itoa(p.Port))
		if ip.To4() != nil {
			v4 = append(v4, hp)
		} else if !ip.IsLinkLocalUnicast() {
			v6 = append(v6, hp)
		}
	}
	return append(v4, v6...)
}

// Advertiser publishes this device's Quick Share mDNS service (and optional Linux BLE 0xFEF3).
type Advertiser struct {
	server    *zeroconf.Server
	bleCancel context.CancelFunc
	bleStop   func()
	bleErr    error
}

// BLEReceiverStatus reports whether Linux BLE 0xFEF3 receiver advertising started.
func (a *Advertiser) BLEReceiverStatus() (bool, error) {
	if a == nil {
		return false, nil
	}
	return a.bleStop != nil, a.bleErr
}

// Advertise starts mDNS (and best-effort BLE 0xFEF3) advertisement for the given endpoint and listening TCP port.
func Advertise(endpointID string, info *protocol.EndpointInfo, port int) (*Advertiser, error) {
	instanceName, err := protocol.BuildServiceInstanceName(endpointID)
	if err != nil {
		return nil, err
	}
	txtVal, err := info.EncodeTXT()
	if err != nil {
		return nil, err
	}

	ifaces := multicastInterfaces()
	ips := advertisedIPs(ifaces)
	host, _ := os.Hostname()
	host = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(host), "."), ".local")
	if host == "" {
		host = "quickshare"
	}

	var srv *zeroconf.Server
	if len(ips) > 0 {
		srv, err = zeroconf.RegisterProxy(
			instanceName,
			protocol.ServiceType,
			"local.",
			port,
			host,
			ips,
			[]string{"n=" + txtVal},
			ifaces,
		)
	} else {
		srv, err = zeroconf.Register(
			instanceName,
			protocol.ServiceType,
			"local.",
			port,
			[]string{"n=" + txtVal},
			ifaces,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("register mDNS service: %w", err)
	}

	bleCtx, bleCancel := context.WithCancel(context.Background())
	bleStop, bleErr := ble.StartReceiverAdvert(bleCtx, endpointID, info)

	return &Advertiser{
		server:    srv,
		bleCancel: bleCancel,
		bleStop:   bleStop,
		bleErr:    bleErr,
	}, nil
}

func advertisedIPs(ifaces []net.Interface) []string {
	var v4, v6 []string
	seen := make(map[string]struct{})
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok || ipNet.IP == nil {
				continue
			}
			ip := ipNet.IP
			if ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
				continue
			}
			s := ip.String()
			if _, exists := seen[s]; exists {
				continue
			}
			seen[s] = struct{}{}
			if ip.To4() != nil {
				v4 = append(v4, s)
			} else {
				v6 = append(v6, s)
			}
		}
	}
	return append(v4, v6...)
}

// Close stops advertising the mDNS and BLE services.
func (a *Advertiser) Close() {
	if a == nil {
		return
	}
	if a.bleStop != nil {
		a.bleStop()
	}
	if a.bleCancel != nil {
		a.bleCancel()
	}
	if a.server != nil {
		a.server.Shutdown()
	}
}

// Browse listens for Quick Share peers until ctx is canceled.
// On Linux with Bluetooth enabled, it also emits a 0xFE2C BLE FastInit wake-up
// broadcast so nearby phones start advertising on mDNS.
func Browse(ctx context.Context, selfEndpointID string, onPeer func(Peer)) error {
	if stopBLE, err := ble.StartFastInit(ctx); err == nil && stopBLE != nil {
		defer stopBLE()
	}

	ifaces := multicastInterfaces()
	var opts []zeroconf.ClientOption
	if len(ifaces) > 0 {
		opts = append(opts, zeroconf.SelectIfaces(ifaces))
	}
	resolver, err := zeroconf.NewResolver(opts...)
	if err != nil {
		// Fall back to IPv4-only mDNS if IPv6 multicast join fails on some adapters.
		opts4 := append(append([]zeroconf.ClientOption(nil), opts...), zeroconf.SelectIPTraffic(zeroconf.IPv4))
		resolver, err = zeroconf.NewResolver(opts4...)
		if err != nil {
			return fmt.Errorf("create mDNS resolver: %w", err)
		}
	}

	entries := make(chan *zeroconf.ServiceEntry, 32)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for entry := range entries {
			peer, ok := parseServiceEntry(entry, selfEndpointID)
			if !ok {
				continue
			}
			onPeer(peer)
		}
	}()

	err = resolver.Browse(ctx, protocol.ServiceType, "local.", entries)
	wg.Wait()
	if err != nil && ctx.Err() == nil {
		return fmt.Errorf("browse mDNS: %w", err)
	}
	return nil
}

// Discover collects unique peers found within the context deadline.
func Discover(ctx context.Context, selfEndpointID string) ([]Peer, error) {
	var mu sync.Mutex
	byID := make(map[string]Peer)

	err := Browse(ctx, selfEndpointID, func(p Peer) {
		mu.Lock()
		defer mu.Unlock()
		if existing, ok := byID[p.EndpointID]; ok {
			p = existing.Merge(p)
		}
		byID[p.EndpointID] = p
	})

	mu.Lock()
	defer mu.Unlock()
	out := make([]Peer, 0, len(byID))
	for _, p := range byID {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		ni := strings.ToLower(out[i].Name)
		nj := strings.ToLower(out[j].Name)
		if ni != nj {
			return ni < nj
		}
		return out[i].EndpointID < out[j].EndpointID
	})
	return out, err
}

func parseServiceEntry(entry *zeroconf.ServiceEntry, selfEndpointID string) (Peer, bool) {
	if entry == nil || entry.Port <= 0 {
		return Peer{}, false
	}
	endpointID, ok := protocol.ParseServiceInstanceName(entry.Instance)
	if !ok || endpointID == selfEndpointID {
		return Peer{}, false
	}

	var encodedInfo string
	for _, txt := range entry.Text {
		if strings.HasPrefix(txt, "n=") {
			encodedInfo = strings.TrimPrefix(txt, "n=")
			break
		}
	}
	if encodedInfo == "" {
		return Peer{}, false
	}

	info, err := protocol.DecodeEndpointInfoTXT(encodedInfo)
	if err != nil {
		return Peer{}, false
	}

	ips := make([]net.IP, 0, len(entry.AddrIPv4)+len(entry.AddrIPv6))
	ips = append(ips, entry.AddrIPv4...)
	ips = append(ips, entry.AddrIPv6...)
	if len(ips) == 0 {
		return Peer{}, false
	}

	name := info.Name
	if name == "" && len(info.QRCodeData) == 0 {
		host := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(entry.HostName), "."), ".local")
		if host != "" && host != endpointID {
			name = host
		} else {
			name = "Quick Share (" + endpointID + ")"
		}
	}

	return Peer{
		EndpointID: endpointID,
		Name:       name,
		DeviceType: info.DeviceType,
		Visible:    info.Visible,
		QRCodeData: info.QRCodeData,
		IPs:        ips,
		Port:       entry.Port,
		HostName:   entry.HostName,
	}, true
}

func mergeIPs(a, b []net.IP) []net.IP {
	seen := make(map[string]struct{}, len(a)+len(b))
	out := make([]net.IP, 0, len(a)+len(b))
	for _, list := range [][]net.IP{a, b} {
		for _, ip := range list {
			if ip == nil {
				continue
			}
			k := ip.String()
			if _, ok := seen[k]; ok {
				continue
			}
			seen[k] = struct{}{}
			out = append(out, ip)
		}
	}
	return out
}

func multicastInterfaces() []net.Interface {
	all, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var out []net.Interface
	for _, iface := range all {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		if iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		if iface.Flags&net.FlagMulticast == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil || len(addrs) == 0 {
			continue
		}
		out = append(out, iface)
	}
	return out
}
