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
	"time"

	"github.com/amitpadhan525/quickshare-cli/internal/ble"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	"github.com/grandcat/zeroconf"
	"github.com/miekg/dns"
	"golang.org/x/net/ipv4"
)

// Peer represents a discovered Quick Share endpoint on the local network or BLE.
type Peer struct {
	EndpointID     string
	Name           string
	DeviceType     protocol.DeviceType
	Visible        bool
	QRCodeData     []byte
	IPs            []net.IP
	Port           int
	HostName       string
	BTAddr         [6]byte
	HasBTAddr      bool
	BTAddrExplicit bool
	BLEAddr        [6]byte
	BLEAddrType    string
	HasBLEAddr     bool
	BLEPSM         uint16
	ViaWiFi        bool
	ViaBLE         bool
	Live           bool
}

// TransportLabel returns a human-readable transport badge for the discovered peer.
func (p Peer) TransportLabel() string {
	switch {
	case p.ViaWiFi && p.ViaBLE:
		return "Wi-Fi+BLE"
	case p.ViaBLE:
		return "BLE/BT"
	default:
		return "Wi-Fi"
	}
}

// TargetSummary returns a formatted address/transport summary for UI display.
func (p Peer) TargetSummary() string {
	addrs := p.Addrs()
	if len(addrs) > 0 {
		return fmt.Sprintf("%v", addrs)
	}
	if p.HasBTAddr {
		return fmt.Sprintf("BT %02X:%02X:%02X:%02X:%02X:%02X", p.BTAddr[0], p.BTAddr[1], p.BTAddr[2], p.BTAddr[3], p.BTAddr[4], p.BTAddr[5])
	}
	if p.HasBLEAddr && p.BLEPSM > 0 {
		return fmt.Sprintf("BLE L2CAP #%d", p.BLEPSM)
	}
	return "[]"
}

// Merge combines IPs, Bluetooth MAC, and transport flags from other into p.
func (p Peer) Merge(other Peer) Peer {
	other.IPs = mergeIPs(p.IPs, other.IPs)
	if other.Name == "" {
		other.Name = p.Name
	}
	if other.Port == 0 && p.Port > 0 {
		other.Port = p.Port
		other.HostName = p.HostName
	}
	if !other.HasBTAddr && p.HasBTAddr {
		other.BTAddr = p.BTAddr
		other.HasBTAddr = true
	}
	other.BTAddrExplicit = other.BTAddrExplicit || p.BTAddrExplicit
	if !other.HasBLEAddr && p.HasBLEAddr {
		other.BLEAddr = p.BLEAddr
		other.BLEAddrType = p.BLEAddrType
		other.HasBLEAddr = true
	}
	if other.BLEPSM == 0 && p.BLEPSM > 0 {
		other.BLEPSM = p.BLEPSM
	}
	if len(other.QRCodeData) == 0 && len(p.QRCodeData) > 0 {
		other.QRCodeData = p.QRCodeData
	}
	other.ViaWiFi = p.ViaWiFi || other.ViaWiFi
	other.ViaBLE = p.ViaBLE || other.ViaBLE
	other.Live = p.Live || other.Live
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
	bleSlot0  []byte
	advCancel context.CancelFunc
}

// BLEReceiverStatus reports whether Linux BLE 0xFEF3 receiver advertising started.
func (a *Advertiser) BLEReceiverStatus() (bool, error) {
	if a == nil {
		return false, nil
	}
	return a.bleStop != nil, a.bleErr
}

// BLESlot0 returns the Slot-0 0xFEF3 service data bytes being advertised, if any.
func (a *Advertiser) BLESlot0() []byte {
	if a == nil {
		return nil
	}
	return a.bleSlot0
}

// Advertise starts mDNS (and best-effort BLE 0xFEF3) advertisement for the given endpoint and listening TCP port.
func Advertise(endpointID string, info *protocol.EndpointInfo, port int) (*Advertiser, error) {
	return AdvertiseWithBLEPSM(endpointID, info, port, 0)
}

// AdvertiseWithBLEPSM starts mDNS and BLE 0xFEF3 advertisement, embedding an optional BLE L2CAP PSM.
func AdvertiseWithBLEPSM(endpointID string, info *protocol.EndpointInfo, port int, blePSM uint16) (*Advertiser, error) {
	return AdvertiseWithOptions(endpointID, info, port, ble.ReceiverAdvOptions{
		PSM:          blePSM,
		IncludeBTMAC: blePSM == 0,
	})
}

// AdvertiseWithOptions starts mDNS and BLE 0xFEF3 advertising with explicit BLE/Weave options.
func AdvertiseWithOptions(endpointID string, info *protocol.EndpointInfo, port int, bleOpts ble.ReceiverAdvOptions) (*Advertiser, error) {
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
	bleStop, bleSlot0, bleErr := ble.StartReceiverAdvertWithOptions(bleCtx, endpointID, info, bleOpts)

	advCtx, advCancel := context.WithCancel(context.Background())
	go reannounceMDNS(advCtx, instanceName, host, port, txtVal, ips, ifaces)

	return &Advertiser{
		server:    srv,
		bleCancel: bleCancel,
		bleStop:   bleStop,
		bleErr:    bleErr,
		bleSlot0:  bleSlot0,
		advCancel: advCancel,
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
	if a.advCancel != nil {
		a.advCancel()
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

// Browse listens for Quick Share peers over mDNS until ctx is canceled.
func Browse(ctx context.Context, selfEndpointID string, onPeer func(Peer)) error {
	return BrowseAll(ctx, selfEndpointID, false, onPeer)
}

// BrowseAll listens for Quick Share peers over mDNS and (when includeBLE is true) BLE 0xFEF3.
func BrowseAll(ctx context.Context, selfEndpointID string, includeBLE bool, onPeer func(Peer)) error {
	if stopBLE, err := ble.StartFastInit(ctx); err == nil && stopBLE != nil {
		defer stopBLE()
	}

	var bleWG sync.WaitGroup
	if includeBLE {
		bleWG.Add(1)
		go func() {
			defer bleWG.Done()
			_ = ble.ScanPeers(ctx, selfEndpointID, func(sp ble.ScannedPeer) {
				name := ""
				var devType protocol.DeviceType
				var visible bool
				var qrData []byte
				if sp.EndpointInfo != nil {
					name = sp.EndpointInfo.Name
					devType = sp.EndpointInfo.DeviceType
					visible = sp.EndpointInfo.Visible
					qrData = sp.EndpointInfo.QRCodeData
				}
				if name == "" && len(qrData) == 0 {
					name = "Quick Share (" + sp.EndpointID + ")"
				}
				onPeer(Peer{
					EndpointID:     sp.EndpointID,
					Name:           name,
					DeviceType:     devType,
					Visible:        visible,
					QRCodeData:     qrData,
					BTAddr:         sp.BTAddr,
					HasBTAddr:      sp.HasBTAddr,
					BTAddrExplicit: sp.BTAddrExplicit,
					BLEAddr:        sp.BLEAddr,
					BLEAddrType:    sp.BLEAddrType,
					HasBLEAddr:     sp.HasBLEAddr,
					BLEPSM:         sp.BLEPSM,
					ViaBLE:         true,
					Live:           sp.Live,
				})
			})
		}()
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
			bleWG.Wait()
			return fmt.Errorf("create mDNS resolver: %w", err)
		}
	}

	entries := make(chan *zeroconf.ServiceEntry, 32)
	var wg sync.WaitGroup
	wg.Add(2)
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
	go func() {
		defer wg.Done()
		browseUnicastMDNS(ctx, selfEndpointID, ifaces, onPeer)
	}()

	err = resolver.Browse(ctx, protocol.ServiceType, "local.", entries)
	wg.Wait()
	bleWG.Wait()
	if err != nil && ctx.Err() == nil {
		return fmt.Errorf("browse mDNS: %w", err)
	}
	return nil
}

// Discover collects unique mDNS peers found within the context deadline.
func Discover(ctx context.Context, selfEndpointID string) ([]Peer, error) {
	return DiscoverAll(ctx, selfEndpointID, false)
}

// DiscoverAll collects unique mDNS and (optionally) BLE peers found within the context deadline.
func DiscoverAll(ctx context.Context, selfEndpointID string, includeBLE bool) ([]Peer, error) {
	var mu sync.Mutex
	byID := make(map[string]Peer)

	err := BrowseAll(ctx, selfEndpointID, includeBLE, func(p Peer) {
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
		ViaWiFi:    true,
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

func isVirtualInterface(name string) bool {
	n := strings.ToLower(name)
	for _, prefix := range []string{"docker", "virbr", "veth", "vmnet", "vboxnet", "br-", "tun", "tap"} {
		if strings.HasPrefix(n, prefix) {
			return true
		}
	}
	return n == "br0"
}

func multicastInterfaces() []net.Interface {
	all, err := net.Interfaces()
	if err != nil {
		return nil
	}
	defaultIP := primaryOutboundIP()
	var primary, physical, virtual []net.Interface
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
		hasRoutable := false
		isPrimary := false
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok || ipNet.IP == nil {
				continue
			}
			ip := ipNet.IP
			if ip.IsLoopback() || ip.IsUnspecified() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
				continue
			}
			hasRoutable = true
			if defaultIP != nil && ip.Equal(defaultIP) {
				isPrimary = true
			}
		}
		if !hasRoutable {
			continue
		}
		if isPrimary {
			primary = append(primary, iface)
		} else if isVirtualInterface(iface.Name) {
			virtual = append(virtual, iface)
		} else {
			physical = append(physical, iface)
		}
	}
	out := append(primary, physical...)
	if len(out) == 0 {
		return virtual
	}
	return out
}

// reannounceMDNS periodically broadcasts unsolicited mDNS responses so nearby phones
// discover the receiver even when firewalls drop incoming UDP 5353 queries.
func reannounceMDNS(ctx context.Context, instance, host string, port int, txtVal string, ips []string, ifaces []net.Interface) {
	svcName := protocol.ServiceType + ".local."
	instFQDN := instance + "." + svcName
	hostFQDN := host + ".local."

	msg := new(dns.Msg)
	msg.Response = true
	msg.Authoritative = true
	msg.Answer = []dns.RR{
		&dns.PTR{
			Hdr: dns.RR_Header{Name: svcName, Rrtype: dns.TypePTR, Class: dns.ClassINET, Ttl: 120},
			Ptr: instFQDN,
		},
		&dns.SRV{
			Hdr:      dns.RR_Header{Name: instFQDN, Rrtype: dns.TypeSRV, Class: dns.ClassINET | 0x8000, Ttl: 120},
			Priority: 0,
			Weight:   0,
			Port:     uint16(port),
			Target:   hostFQDN,
		},
		&dns.TXT{
			Hdr: dns.RR_Header{Name: instFQDN, Rrtype: dns.TypeTXT, Class: dns.ClassINET | 0x8000, Ttl: 120},
			Txt: []string{"n=" + txtVal},
		},
	}
	for _, s := range ips {
		ip := net.ParseIP(s)
		if ip == nil {
			continue
		}
		if ip4 := ip.To4(); ip4 != nil {
			msg.Extra = append(msg.Extra, &dns.A{
				Hdr: dns.RR_Header{Name: hostFQDN, Rrtype: dns.TypeA, Class: dns.ClassINET | 0x8000, Ttl: 120},
				A:   ip4,
			})
		} else {
			msg.Extra = append(msg.Extra, &dns.AAAA{
				Hdr:  dns.RR_Header{Name: hostFQDN, Rrtype: dns.TypeAAAA, Class: dns.ClassINET | 0x8000, Ttl: 120},
				AAAA: ip,
			})
		}
	}
	pkt, err := msg.Pack()
	if err != nil {
		return
	}

	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return
	}
	defer udpConn.Close()
	pc := ipv4.NewPacketConn(udpConn)
	dst := &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}

	send := func() {
		if len(ifaces) == 0 {
			_, _ = udpConn.WriteToUDP(pkt, dst)
			return
		}
		for _, ifi := range ifaces {
			_, _ = pc.WriteTo(pkt, &ipv4.ControlMessage{IfIndex: ifi.Index}, dst)
		}
	}

	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	send()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			send()
		}
	}
}

func primaryOutboundIP() net.IP {
	conn, err := net.DialTimeout("udp4", "1.1.1.1:80", 200*time.Millisecond)
	if err != nil {
		return nil
	}
	defer conn.Close()
	if addr, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		return addr.IP
	}
	return nil
}

// mdnsCache assembles split mDNS PTR/SRV/TXT/A/AAAA records across multiple packets.
type mdnsCache struct {
	mu      sync.Mutex
	entries map[string]*zeroconf.ServiceEntry
	hostsV4 map[string][]net.IP
	hostsV6 map[string][]net.IP
}

func newMDNSCache() *mdnsCache {
	return &mdnsCache{
		entries: make(map[string]*zeroconf.ServiceEntry),
		hostsV4: make(map[string][]net.IP),
		hostsV6: make(map[string][]net.IP),
	}
}

func (c *mdnsCache) ingest(msg *dns.Msg, selfEndpointID string) []Peer {
	if msg == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	svcSuffix := strings.TrimSuffix(protocol.ServiceType, ".") + ".local."
	ensureEntry := func(fullName string) *zeroconf.ServiceEntry {
		if e, ok := c.entries[fullName]; ok {
			return e
		}
		inst := strings.TrimSuffix(fullName, "."+svcSuffix)
		e := zeroconf.NewServiceEntry(inst, protocol.ServiceType, "local.")
		c.entries[fullName] = e
		return e
	}

	var sections []dns.RR
	sections = append(sections, msg.Answer...)
	sections = append(sections, msg.Ns...)
	sections = append(sections, msg.Extra...)

	for _, rr := range sections {
		switch r := rr.(type) {
		case *dns.PTR:
			if strings.EqualFold(r.Hdr.Name, svcSuffix) {
				e := ensureEntry(r.Ptr)
				e.TTL = r.Hdr.Ttl
			}
		case *dns.SRV:
			if strings.HasSuffix(strings.ToLower(r.Hdr.Name), "."+strings.ToLower(svcSuffix)) {
				e := ensureEntry(r.Hdr.Name)
				e.HostName = r.Target
				e.Port = int(r.Port)
				e.TTL = r.Hdr.Ttl
			}
		case *dns.TXT:
			if strings.HasSuffix(strings.ToLower(r.Hdr.Name), "."+strings.ToLower(svcSuffix)) {
				e := ensureEntry(r.Hdr.Name)
				e.Text = r.Txt
				e.TTL = r.Hdr.Ttl
			}
		case *dns.A:
			c.hostsV4[strings.ToLower(r.Hdr.Name)] = mergeIPs(c.hostsV4[strings.ToLower(r.Hdr.Name)], []net.IP{r.A})
		case *dns.AAAA:
			c.hostsV6[strings.ToLower(r.Hdr.Name)] = mergeIPs(c.hostsV6[strings.ToLower(r.Hdr.Name)], []net.IP{r.AAAA})
		}
	}

	var peers []Peer
	for _, e := range c.entries {
		if e.HostName != "" {
			hk := strings.ToLower(e.HostName)
			if v4 := c.hostsV4[hk]; len(v4) > 0 {
				e.AddrIPv4 = mergeIPs(e.AddrIPv4, v4)
			}
			if v6 := c.hostsV6[hk]; len(v6) > 0 {
				e.AddrIPv6 = mergeIPs(e.AddrIPv6, v6)
			}
		}
		if p, ok := parseServiceEntry(e, selfEndpointID); ok {
			peers = append(peers, p)
		}
	}
	return peers
}

// browseUnicastMDNS sends QU (unicast-response) mDNS PTR queries from an ephemeral UDP socket
// so responses arrive even through firewalls blocking unsolicited multicast, and assembles split records.
func browseUnicastMDNS(ctx context.Context, selfEndpointID string, ifaces []net.Interface, onPeer func(Peer)) {
	udpConn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: 0})
	if err != nil {
		return
	}
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = udpConn.Close()
		case <-done:
		}
	}()

	pc := ipv4.NewPacketConn(udpConn)
	m := new(dns.Msg)
	m.Question = []dns.Question{
		{Name: protocol.ServiceType + ".local.", Qtype: dns.TypePTR, Qclass: dns.ClassINET | 0x8000},
	}
	queryBuf, err := m.Pack()
	if err != nil {
		return
	}
	dst := &net.UDPAddr{IP: net.IPv4(224, 0, 0, 251), Port: 5353}

	sendQueries := func() {
		if len(ifaces) == 0 {
			_, _ = udpConn.WriteToUDP(queryBuf, dst)
			return
		}
		for _, ifi := range ifaces {
			_, _ = pc.WriteTo(queryBuf, &ipv4.ControlMessage{IfIndex: ifi.Index}, dst)
		}
	}

	go func() {
		sendQueries()
		ticker := time.NewTicker(1500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				sendQueries()
			}
		}
	}()

	cache := newMDNSCache()
	buf := make([]byte, 65536)
	for {
		n, _, err := udpConn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		var msg dns.Msg
		if err := msg.Unpack(buf[:n]); err != nil {
			continue
		}
		for _, p := range cache.ingest(&msg, selfEndpointID) {
			onPeer(p)
		}
	}
}
