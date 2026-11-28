package discovery

import (
	"net"
	"reflect"
	"testing"

	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	"github.com/grandcat/zeroconf"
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
