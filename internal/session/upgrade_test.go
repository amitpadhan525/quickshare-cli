package session

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/amitpadhan525/quickshare-cli/internal/pb/connections"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	"google.golang.org/protobuf/proto"
)

func TestBandwidthUpgradeFrameWireTable(t *testing.T) {
	cases := []struct {
		name      string
		build     func() *connections.OfflineFrame
		wantEvent connections.BandwidthUpgradeNegotiationFrame_EventType
		check     func(t *testing.T, f *connections.OfflineFrame)
	}{
		{
			name: "wifi_hotspot_offer",
			build: func() *connections.OfflineFrame {
				return newWifiHotspotUpgradePathFrame("DIRECT-A1-quickshare", "secret9876", "10.42.0.1", 45333, 2437)
			},
			wantEvent: connections.BandwidthUpgradeNegotiationFrame_UPGRADE_PATH_AVAILABLE,
			check: func(t *testing.T, f *connections.OfflineFrame) {
				upi := f.GetV1().GetBandwidthUpgradeNegotiation().GetUpgradePathInfo()
				if upi.GetMedium() != connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_HOTSPOT {
					t.Fatalf("medium = %v, want WIFI_HOTSPOT", upi.GetMedium())
				}
				c := upi.GetWifiHotspotCredentials()
				if c.GetSsid() != "DIRECT-A1-quickshare" || c.GetPassword() != "secret9876" || c.GetGateway() != "10.42.0.1" || c.GetPort() != 45333 || c.GetFrequency() != 2437 {
					t.Fatalf("unexpected hotspot creds: %+v", c)
				}
			},
		},
		{
			name: "wifi_direct_offer",
			build: func() *connections.OfflineFrame {
				return newWifiDirectUpgradePathFrame("DIRECT-B2-quickshare", "pass123456", "192.168.49.1", 45334, 5180)
			},
			wantEvent: connections.BandwidthUpgradeNegotiationFrame_UPGRADE_PATH_AVAILABLE,
			check: func(t *testing.T, f *connections.OfflineFrame) {
				upi := f.GetV1().GetBandwidthUpgradeNegotiation().GetUpgradePathInfo()
				if upi.GetMedium() != connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_DIRECT {
					t.Fatalf("medium = %v, want WIFI_DIRECT", upi.GetMedium())
				}
				c := upi.GetWifiDirectCredentials()
				if c.GetSsid() != "DIRECT-B2-quickshare" || c.GetPort() != 45334 || c.GetFrequency() != 5180 {
					t.Fatalf("unexpected wifi-direct creds: %+v", c)
				}
			},
		},
		{
			name: "wifi_lan_offer",
			build: func() *connections.OfflineFrame {
				return newWifiLanUpgradePathFrame(net.ParseIP("192.168.1.44"), 45333)
			},
			wantEvent: connections.BandwidthUpgradeNegotiationFrame_UPGRADE_PATH_AVAILABLE,
			check: func(t *testing.T, f *connections.OfflineFrame) {
				s := f.GetV1().GetBandwidthUpgradeNegotiation().GetUpgradePathInfo().GetWifiLanSocket()
				if !bytes.Equal(s.GetIpAddress(), []byte{192, 168, 1, 44}) || s.GetWifiPort() != 45333 {
					t.Fatalf("unexpected WIFI_LAN socket: %+v", s)
				}
			},
		},
		{
			name: "upgrade_path_request_hotspot",
			build: func() *connections.OfflineFrame {
				return newUpgradePathRequestFrame(connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_HOTSPOT)
			},
			wantEvent: connections.BandwidthUpgradeNegotiationFrame_UPGRADE_PATH_REQUEST,
			check: func(t *testing.T, f *connections.OfflineFrame) {
				req := f.GetV1().GetBandwidthUpgradeNegotiation().GetUpgradePathInfo().GetUpgradePathRequest()
				if req == nil || len(req.GetMediums()) != 1 || req.GetMediums()[0] != connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_HOTSPOT {
					t.Fatalf("unexpected UPGRADE_PATH_REQUEST: %+v", req)
				}
			},
		},
		{
			name:      "client_introduction_disable_enc",
			build:     func() *connections.OfflineFrame { return newClientIntroductionFrame("EP99", true) },
			wantEvent: connections.BandwidthUpgradeNegotiationFrame_CLIENT_INTRODUCTION,
			check: func(t *testing.T, f *connections.OfflineFrame) {
				ci := f.GetV1().GetBandwidthUpgradeNegotiation().GetClientIntroduction()
				if ci.GetEndpointId() != "EP99" || !ci.GetSupportsDisablingEncryption() {
					t.Fatalf("unexpected CLIENT_INTRODUCTION: %+v", ci)
				}
			},
		},
		{
			name:      "client_introduction_ack",
			build:     func() *connections.OfflineFrame { return newClientIntroductionAckFrame() },
			wantEvent: connections.BandwidthUpgradeNegotiationFrame_CLIENT_INTRODUCTION_ACK,
		},
		{
			name: "last_write_and_safe_to_close",
			build: func() *connections.OfflineFrame {
				return newBandwidthUpgradeEventFrame(connections.BandwidthUpgradeNegotiationFrame_SAFE_TO_CLOSE_PRIOR_CHANNEL)
			},
			wantEvent: connections.BandwidthUpgradeNegotiationFrame_SAFE_TO_CLOSE_PRIOR_CHANNEL,
		},
		{
			name: "upgrade_failure_hotspot",
			build: func() *connections.OfflineFrame {
				return newUpgradeFailureFrame(connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_HOTSPOT)
			},
			wantEvent: connections.BandwidthUpgradeNegotiationFrame_UPGRADE_FAILURE,
			check: func(t *testing.T, f *connections.OfflineFrame) {
				if f.GetV1().GetBandwidthUpgradeNegotiation().GetUpgradePathInfo().GetMedium() != connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_HOTSPOT {
					t.Fatalf("unexpected UPGRADE_FAILURE medium")
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := proto.Marshal(tc.build())
			if err != nil {
				t.Fatalf("proto.Marshal: %v", err)
			}
			var decoded connections.OfflineFrame
			if err := proto.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("proto.Unmarshal: %v", err)
			}
			if decoded.GetV1().GetType() != connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION {
				t.Fatalf("frame type = %v, want BANDWIDTH_UPGRADE_NEGOTIATION", decoded.GetV1().GetType())
			}
			ev := decoded.GetV1().GetBandwidthUpgradeNegotiation().GetEventType()
			if ev != tc.wantEvent {
				t.Fatalf("event type = %v, want %v", ev, tc.wantEvent)
			}
			if tc.check != nil {
				tc.check(t, &decoded)
			}
		})
	}
}

func TestEndToEndFallbackToBluetoothWhenUpgradeFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	srcDir := t.TempDir()
	dstDir := t.TempDir()
	payload := bytes.Repeat([]byte("BT_FALLBACK_"), 1024) // 12 KB -> multiple 3 KB chunks
	srcPath := filepath.Join(srcDir, "fallback.bin")
	if err := os.WriteFile(srcPath, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	srvRaw, cliRaw := net.Pipe()
	defer srvRaw.Close()
	defer cliRaw.Close()

	// Disable AP auto-start on the mock receiver so only Bluetooth fallback is exercised;
	// client has AllowWifiUpgrade=false (or times out BWU cleanly) and finishes over BT.
	errCh := make(chan error, 2)
	go func() {
		errCh <- HandleInbound(ctx, NewNetConnTransport(srvRaw, MediumBLEL2CAP), InboundCallbacks{
			OutputDir:        dstDir,
			LocalEndpointID:  "BTR1",
			AllowWifiUpgrade: false,
		})
	}()
	go func() {
		errCh <- SendOutbound(ctx, NewNetConnTransport(cliRaw, MediumBLEL2CAP), OutboundRequest{
			LocalEndpointID:  "BTS1",
			LocalName:        "BTSender",
			LocalDeviceType:  protocol.DeviceLaptop,
			Files:            []string{srcPath},
			AllowWifiUpgrade: false,
		})
	}()

	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("BT fallback session error: %v", err)
		}
	}

	got, err := os.ReadFile(filepath.Join(dstDir, "fallback.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("BT fallback file mismatch (%d bytes vs %d)", len(got), len(payload))
	}
}

func TestConsentGateSkipsLocalHotspotWhenAlreadyUpgraded(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()

	wc := newWireConn(NewNetConnTransport(a, MediumBLEL2CAP))
	wc.upgradeMu.Lock()
	wc.upgraded = true
	wc.upgradeMu.Unlock()

	upg := &upgradeState{
		localID:         "LOC1",
		allowWifiAP:     true,
		consentGate:     true,
		consentAccepted: false,
	}
	upg.offerLocalHotspotUpgrade(context.Background(), wc, false)
	if !upg.deferredHotspot {
		t.Fatalf("expected initial offer before consent to defer")
	}
	upg.onConsentAccepted(context.Background(), wc)
	if upg.localAPStarted {
		t.Fatalf("expected offerLocalHotspotUpgrade not to start local AP once already upgraded")
	}
}
