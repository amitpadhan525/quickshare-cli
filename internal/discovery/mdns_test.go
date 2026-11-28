package discovery

import (
	"net"
	"reflect"
	"testing"

	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	"github.com/grandcat/zeroconf"
	"github.com/miekg/dns"
)

func TestPeerAddrsAndMerge(t *testing.T) {
	p1 := Peer{
		EndpointID: "Ab12",
		Name:       "Phone",
		Port:       45333,
		IPs: []net.IP{
			net.ParseIP("127.0.0.1"),
			net.ParseIP("fe80::1"),
			net.ParseIP("2001:db8::1"),
			net.ParseIP("192.168.1.10"),
		},
	}
	want := []string{"192.168.1.10:45333", "[2001:db8::1]:45333"}
	if got := p1.Addrs(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Addrs() = %v, want %v", got, want)
	}

	p2 := Peer{
		EndpointID: "Ab12",
		Name:       "",
		Port:       45333,
		IPs:        []net.IP{net.ParseIP("192.168.1.10"), net.ParseIP("10.0.0.5")},
	}
	merged := p1.Merge(p2)
	if merged.Name != "Phone" {
		t.Fatalf("merged.Name = %q, want Phone", merged.Name)
	}
	if len(merged.IPs) != 5 {
		t.Fatalf("expected 5 merged unique IPs, got %d", len(merged.IPs))
	}

	pLive := Peer{EndpointID: "Ab12", ViaBLE: true, Live: true}
	if !p1.Merge(pLive).Live || !pLive.Merge(p1).Live {
		t.Fatalf("expected Merge to preserve Live=true in both directions")
	}
}

func TestParseServiceEntry(t *testing.T) {
	inst, err := protocol.BuildServiceInstanceName("Xy34")
	if err != nil {
		t.Fatal(err)
	}
	info := &protocol.EndpointInfo{
		Name:       "Pixel 9",
		DeviceType: protocol.DevicePhone,
		Visible:    true,
	}
	txt, err := info.EncodeTXT()
	if err != nil {
		t.Fatal(err)
	}

	entry := zeroconf.NewServiceEntry(inst, protocol.ServiceType, "local.")
	entry.Port = 45333
	entry.HostName = "pixel9.local."
	entry.Text = []string{"n=" + txt}
	entry.AddrIPv4 = []net.IP{net.ParseIP("192.168.1.50")}

	if _, ok := parseServiceEntry(entry, "Xy34"); ok {
		t.Fatalf("expected self endpoint to be ignored")
	}

	peer, ok := parseServiceEntry(entry, "Self")
	if !ok {
		t.Fatalf("expected valid peer from parseServiceEntry")
	}
	if peer.EndpointID != "Xy34" || peer.Name != "Pixel 9" || peer.DeviceType != protocol.DevicePhone {
		t.Fatalf("unexpected parsed peer: %+v", peer)
	}
}

func TestMDNSCacheAssemblesSplitPackets(t *testing.T) {
	inst, err := protocol.BuildServiceInstanceName("Sp01")
	if err != nil {
		t.Fatal(err)
	}
	info := &protocol.EndpointInfo{
		Name:       "Galaxy S24",
		DeviceType: protocol.DevicePhone,
		Visible:    true,
	}
	txt, err := info.EncodeTXT()
	if err != nil {
		t.Fatal(err)
	}

	fqdn := inst + "." + protocol.ServiceType + ".local."
	host := "galaxy.local."
	cache := newMDNSCache()

	// Packet 1: PTR + SRV + TXT without A/AAAA
	msg1 := &dns.Msg{
		Answer: []dns.RR{
			&dns.PTR{Hdr: dns.RR_Header{Name: protocol.ServiceType + ".local.", Rrtype: dns.TypePTR, Class: dns.ClassINET, Ttl: 120}, Ptr: fqdn},
			&dns.SRV{Hdr: dns.RR_Header{Name: fqdn, Rrtype: dns.TypeSRV, Class: dns.ClassINET, Ttl: 120}, Port: 45333, Target: host},
			&dns.TXT{Hdr: dns.RR_Header{Name: fqdn, Rrtype: dns.TypeTXT, Class: dns.ClassINET, Ttl: 120}, Txt: []string{"n=" + txt}},
		},
	}
	if peers := cache.ingest(msg1, "Self"); len(peers) != 0 {
		t.Fatalf("expected 0 peers before A record arrives, got %d", len(peers))
	}

	// Packet 2: A record arrives separately
	msg2 := &dns.Msg{
		Answer: []dns.RR{
			&dns.A{Hdr: dns.RR_Header{Name: host, Rrtype: dns.TypeA, Class: dns.ClassINET, Ttl: 120}, A: net.ParseIP("10.72.87.213")},
		},
	}
	peers := cache.ingest(msg2, "Self")
	if len(peers) != 1 || peers[0].Name != "Galaxy S24" || peers[0].EndpointID != "Sp01" {
		t.Fatalf("expected assembled peer Galaxy S24 (Sp01), got %+v", peers)
	}
}

func TestPeerMergeWiFiAndBLE(t *testing.T) {
	mac := [6]byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66}
	bleMAC := [6]byte{0x44, 0x55, 0x66, 0x77, 0x88, 0x99}
	blePeer := Peer{
		EndpointID:  "Mrg1",
		Name:        "Phone",
		BTAddr:      mac,
		HasBTAddr:   true,
		BLEAddr:     bleMAC,
		BLEAddrType: "random",
		HasBLEAddr:  true,
		BLEPSM:      132,
		ViaBLE:      true,
	}
	if got := blePeer.TargetSummary(); got != "BT 11:22:33:44:55:66" {
		t.Fatalf("TargetSummary = %q, want BT MAC", got)
	}
	l2Peer := Peer{
		EndpointID:  "L2P1",
		BLEAddr:     bleMAC,
		BLEAddrType: "random",
		HasBLEAddr:  true,
		BLEPSM:      132,
		ViaBLE:      true,
	}
	if got := l2Peer.TargetSummary(); got != "BLE L2CAP #132" {
		t.Fatalf("TargetSummary(L2CAP) = %q, want BLE L2CAP #132", got)
	}
	wifiPeer := Peer{
		EndpointID: "Mrg1",
		IPs:        []net.IP{net.ParseIP("192.168.1.55")},
		Port:       45333,
		ViaWiFi:    true,
	}
	merged := blePeer.Merge(wifiPeer)
	if merged.TransportLabel() != "Wi-Fi+BLE" || !merged.HasBTAddr || !merged.HasBLEAddr || merged.BLEPSM != 132 || merged.Port != 45333 || merged.Name != "Phone" {
		t.Fatalf("unexpected merged peer: %+v", merged)
	}
}
