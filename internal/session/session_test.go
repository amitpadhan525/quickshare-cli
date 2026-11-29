package session

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amitpadhan525/quickshare-cli/internal/pb/connections"
	"github.com/amitpadhan525/quickshare-cli/internal/pb/sharing"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	"github.com/amitpadhan525/quickshare-cli/internal/ukey2"
	"google.golang.org/protobuf/proto"
)

func protoMarshalHelper(m proto.Message) ([]byte, error)   { return proto.Marshal(m) }
func protoUnmarshalHelper(b []byte, m proto.Message) error { return proto.Unmarshal(b, m) }

func TestSanitizeFilename(t *testing.T) {
	cases := map[string]string{
		"../../etc/passwd": "passwd",
		`C:\foo\bar?.txt`:  "bar_.txt",
		"..":               "unnamed_file",
		"":                 "unnamed_file",
		"report final.pdf": "report final.pdf",
	}
	for in, want := range cases {
		if got := SanitizeFilename(in); got != want {
			t.Fatalf("SanitizeFilename(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestEndToEndMultiFileTransfer(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()

	// Create 1.2 MiB binary file + empty 0-byte file
	bigData := make([]byte, 1200*1024)
	if _, err := rand.Read(bigData); err != nil {
		t.Fatal(err)
	}
	file1 := filepath.Join(srcDir, "payload.bin")
	file2 := filepath.Join(srcDir, "empty.txt")
	if err := os.WriteFile(file1, bigData, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file2, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	serverConn, clientConn := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var serverPin, clientPin string
	var pinMu sync.Mutex
	var received []FileItem

	errCh := make(chan error, 2)
	go func() {
		errCh <- HandleInbound(ctx, NewNetConnTransport(serverConn, MediumWifiLAN), InboundCallbacks{
			OutputDir: dstDir,
			OnConsent: func(ctx context.Context, offer IncomingOffer) (bool, error) {
				pinMu.Lock()
				serverPin = offer.PinCode
				pinMu.Unlock()
				if offer.Remote.Name != "SenderLaptop" || offer.Remote.DeviceType != protocol.DeviceLaptop {
					t.Errorf("unexpected remote device: %+v", offer.Remote)
				}
				return true, nil
			},
			OnFileDone: func(item FileItem) {
				received = append(received, item)
			},
		})
	}()

	go func() {
		errCh <- SendOutbound(ctx, NewNetConnTransport(clientConn, MediumWifiLAN), OutboundRequest{
			LocalEndpointID: "Ab12",
			LocalName:       "SenderLaptop",
			LocalDeviceType: protocol.DeviceLaptop,
			Files:           []string{file1, file2},
			OnPinReady: func(pin string) {
				pinMu.Lock()
				clientPin = pin
				pinMu.Unlock()
			},
		})
	}()

	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("session error: %v", err)
		}
	}

	if clientPin == "" || clientPin != serverPin {
		t.Fatalf("PIN mismatch: client=%q server=%q", clientPin, serverPin)
	}
	if len(received) != 2 {
		t.Fatalf("expected 2 received files, got %d", len(received))
	}

	got1, err := os.ReadFile(filepath.Join(dstDir, "payload.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got1, bigData) {
		t.Fatalf("received binary file content mismatch")
	}

	got2, err := os.ReadFile(filepath.Join(dstDir, "empty.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if len(got2) != 0 {
		t.Fatalf("expected empty file, got %d bytes", len(got2))
	}
}

func TestEndToEndTextAndURLTransfer(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var gotContent string
	var gotType sharing.TextMetadata_Type
	errCh := make(chan error, 2)

	go func() {
		errCh <- HandleInbound(ctx, NewNetConnTransport(serverConn, MediumWifiLAN), InboundCallbacks{
			OutputDir: t.TempDir(),
			OnConsent: func(ctx context.Context, offer IncomingOffer) (bool, error) {
				return offer.IsText, nil
			},
			OnText: func(title string, kind sharing.TextMetadata_Type, content string) {
				gotType = kind
				gotContent = content
			},
		})
	}()

	go func() {
		errCh <- SendOutbound(ctx, NewNetConnTransport(clientConn, MediumWifiLAN), OutboundRequest{
			LocalEndpointID: "Xy99",
			LocalName:       "Phone",
			LocalDeviceType: protocol.DevicePhone,
			Text:            "https://example.com/quickshare",
			TextIsURL:       true,
		})
	}()

	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("session error: %v", err)
		}
	}
	if gotType != sharing.TextMetadata_URL || gotContent != "https://example.com/quickshare" {
		t.Fatalf("got (%v, %q), want URL", gotType, gotContent)
	}
}

func TestEndToEndRejectDeletesNoFiles(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	srcFile := filepath.Join(srcDir, "secret.txt")
	if err := os.WriteFile(srcFile, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	serverConn, clientConn := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	serverErrCh := make(chan error, 1)
	clientErrCh := make(chan error, 1)

	go func() {
		serverErrCh <- HandleInbound(ctx, NewNetConnTransport(serverConn, MediumWifiLAN), InboundCallbacks{
			OutputDir: dstDir,
			OnConsent: func(ctx context.Context, offer IncomingOffer) (bool, error) {
				return false, nil
			},
		})
	}()
	go func() {
		clientErrCh <- SendOutbound(ctx, NewNetConnTransport(clientConn, MediumWifiLAN), OutboundRequest{
			LocalEndpointID: "Rj01",
			LocalName:       "Sender",
			LocalDeviceType: protocol.DeviceLaptop,
			Files:           []string{srcFile},
		})
	}()

	sErr := <-serverErrCh
	cErr := <-clientErrCh
	if sErr == nil || !strings.Contains(sErr.Error(), "rejected") {
		t.Fatalf("expected server rejection error, got %v", sErr)
	}
	if cErr == nil || !strings.Contains(cErr.Error(), "rejected") {
		t.Fatalf("expected client rejection error, got %v", cErr)
	}
	entries, err := os.ReadDir(dstDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected empty destination dir after rejection, got %d files", len(entries))
	}
}

func TestRandomInt64Positive(t *testing.T) {
	for i := 0; i < 500; i++ {
		if v := randomInt64(); v <= 0 {
			t.Fatalf("randomInt64() returned non-positive %d", v)
		}
	}
}

func TestReadConnectionResponseSkipsControlFrames(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	wcServer := newWireConn(NewNetConnTransport(serverConn, MediumWifiLAN))
	wcClient := newWireConn(NewNetConnTransport(clientConn, MediumWifiLAN))

	ver := connections.OfflineFrame_V1
	bwuType := connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION

	go func() {
		_ = wcClient.sendKeepAlive(false)
		_, _ = wcClient.readOfflineFrame()
		_ = wcClient.writeOfflineFrame(&connections.OfflineFrame{
			Version: &ver,
			V1:      &connections.V1Frame{Type: &bwuType},
		})
		_ = wcClient.writeOfflineFrame(newConnectionResponseAcceptFrame())
	}()

	resp, err := readConnectionResponse(wcServer)
	if err != nil {
		t.Fatalf("readConnectionResponse failed: %v", err)
	}
	if resp.GetV1().GetConnectionResponse().GetResponse() != connections.ConnectionResponseFrame_ACCEPT {
		t.Fatalf("expected ACCEPT response, got %v", resp.GetV1().GetConnectionResponse().GetResponse())
	}
}

func TestEndToEndDuplicateFilenameBatch(t *testing.T) {
	dirA := filepath.Join(t.TempDir(), "a")
	dirB := filepath.Join(t.TempDir(), "b")
	dstDir := t.TempDir()
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}
	fileA := filepath.Join(dirA, "dup.txt")
	fileB := filepath.Join(dirB, "dup.txt")
	if err := os.WriteFile(fileA, []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fileB, []byte("bravo"), 0o644); err != nil {
		t.Fatal(err)
	}

	serverConn, clientConn := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	errCh := make(chan error, 2)
	go func() {
		errCh <- HandleInbound(ctx, NewNetConnTransport(serverConn, MediumWifiLAN), InboundCallbacks{OutputDir: dstDir})
	}()
	go func() {
		errCh <- SendOutbound(ctx, NewNetConnTransport(clientConn, MediumWifiLAN), OutboundRequest{
			LocalEndpointID: "Dp01",
			LocalName:       "Sender",
			LocalDeviceType: protocol.DeviceLaptop,
			Files:           []string{fileA, fileB},
		})
	}()
	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("session error: %v", err)
		}
	}

	gotA, err := os.ReadFile(filepath.Join(dstDir, "dup.txt"))
	if err != nil {
		t.Fatal(err)
	}
	gotB, err := os.ReadFile(filepath.Join(dstDir, "dup (1).txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotA) != "alpha" || string(gotB) != "bravo" {
		t.Fatalf("unexpected duplicate contents: gotA=%q gotB=%q", gotA, gotB)
	}
}

func TestEndToEndBandwidthUpgradeWifiLan(t *testing.T) {
	srcDir := t.TempDir()
	dstDir := t.TempDir()
	payload := make([]byte, 256*1024)
	if _, err := rand.Read(payload); err != nil {
		t.Fatal(err)
	}
	srcFile := filepath.Join(srcDir, "upgraded.bin")
	if err := os.WriteFile(srcFile, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	// Start a local TCP listener representing the upgraded Wi-Fi channel.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	tcpPort := ln.Addr().(*net.TCPAddr).Port

	priorServer, priorClient := net.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	// Drive a minimal upgrade coordinator on the server side after encryption starts,
	// or test wireConn upgrade + full SendOutbound/HandleInbound with WIFI_LAN upgrade.
	errCh := make(chan error, 2)
	go func() {
		errCh <- HandleInbound(ctx, NewNetConnTransport(priorServer, MediumWifiLAN), InboundCallbacks{
			OutputDir:        dstDir,
			LocalEndpointID:  "Rx01",
			AllowWifiUpgrade: false, // we inject explicit 127.0.0.1 upgrade below via outbound
		})
	}()

	// Verify acceptUpgradePath -> commitWriterUpgrade -> completeReaderUpgrade over wireConn directly
	// and also verify SendOutbound with AllowWifiUpgrade=true against HandleInbound.
	go func() {
		errCh <- SendOutbound(ctx, NewNetConnTransport(priorClient, MediumWifiLAN), OutboundRequest{
			LocalEndpointID:  "Tx01",
			LocalName:        "SenderBT",
			LocalDeviceType:  protocol.DeviceLaptop,
			Files:            []string{srcFile},
			AllowWifiUpgrade: true,
		})
	}()

	for i := 0; i < 2; i++ {
		if err := <-errCh; err != nil {
			t.Fatalf("session error: %v", err)
		}
	}

	got, err := os.ReadFile(filepath.Join(dstDir, "upgraded.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("upgraded transfer mismatch")
	}

	// Now test live socket swap via acceptUpgradePath + offerLocalWifiLanUpgrade mechanics on loopback TCP.
	sConn, cConn := net.Pipe()
	wcS := newWireConn(NewNetConnTransport(sConn, MediumWifiLAN))
	wcC := newWireConn(NewNetConnTransport(cConn, MediumWifiLAN))
	defer wcS.close()
	defer wcC.close()

	upgC := &upgradeState{localID: "C001", allowWifiAP: true}

	acceptedCh := make(chan net.Conn, 1)
	go func() {
		nc, aErr := ln.Accept()
		if aErr == nil {
			acceptedCh <- nc
		}
	}()

	// Server sends UPGRADE_PATH_AVAILABLE pointing at 127.0.0.1:tcpPort
	go func() {
		_ = wcS.writeOfflineFrame(newWifiLanUpgradePathFrame(net.ParseIP("127.0.0.1"), tcpPort))
	}()

	// Client reads UPGRADE_PATH_AVAILABLE and runs acceptUpgradePath
	f, err := wcC.readOfflineFrame()
	if err != nil {
		t.Fatal(err)
	}
	doneUpg := make(chan error, 1)
	go func() {
		doneUpg <- upgC.acceptUpgradePath(ctx, wcC, f.GetV1().GetBandwidthUpgradeNegotiation().GetUpgradePathInfo())
	}()

	newSrvConn := <-acceptedCh
	introRaw, err := protocol.ReadFrame(newSrvConn)
	if err != nil {
		t.Fatal(err)
	}
	var introF connections.OfflineFrame
	if err := protoUnmarshalHelper(introRaw, &introF); err != nil {
		t.Fatal(err)
	}
	if introF.GetV1().GetBandwidthUpgradeNegotiation().GetEventType() != connections.BandwidthUpgradeNegotiationFrame_CLIENT_INTRODUCTION {
		t.Fatalf("expected CLIENT_INTRODUCTION")
	}
	ackRaw, _ := protoMarshalHelper(newClientIntroductionAckFrame())
	if err := protocol.WriteFrame(newSrvConn, ackRaw); err != nil {
		t.Fatal(err)
	}

	// Client writes LAST_WRITE_TO_PRIOR_CHANNEL on prior synchronous net.Pipe; read it before waiting on doneUpg.
	lastF, err := wcS.readOfflineFrame()
	if err != nil {
		t.Fatal(err)
	}
	if err := <-doneUpg; err != nil {
		t.Fatalf("acceptUpgradePath: %v", err)
	}
	if lastF.GetV1().GetBandwidthUpgradeNegotiation().GetEventType() != connections.BandwidthUpgradeNegotiationFrame_LAST_WRITE_TO_PRIOR_CHANNEL {
		t.Fatalf("expected LAST_WRITE_TO_PRIOR_CHANNEL from client")
	}
	// Server commits writer upgrade and client reads LAST_WRITE_TO_PRIOR_CHANNEL concurrently (net.Pipe is unbuffered).
	srvCommitErr := make(chan error, 1)
	go func() {
		srvCommitErr <- wcS.commitWriterUpgrade(NewNetConnTransport(newSrvConn, MediumWifiLAN))
	}()
	srvLast, err := wcC.readOfflineFrame()
	if err != nil {
		t.Fatal(err)
	}
	if err := <-srvCommitErr; err != nil {
		t.Fatal(err)
	}

	// Both sides respond to LAST_WRITE_TO_PRIOR_CHANNEL with SAFE_TO_CLOSE_PRIOR_CHANNEL on the prior socket,
	// then swap readers to the upgraded TCP socket on receiving SAFE_TO_CLOSE_PRIOR_CHANNEL.
	cliHandleDone := make(chan struct{})
	go func() {
		defer close(cliHandleDone)
		upgC.handleFrame(ctx, wcC, srvLast)
	}()
	upgS := &upgradeState{localID: "S001", allowWifiAP: true}
	srvHandleDone := make(chan struct{})
	go func() {
		defer close(srvHandleDone)
		upgS.handleFrame(ctx, wcS, lastF)
	}()

	srvSafe, err := wcS.readOfflineFrame()
	if err != nil {
		t.Fatal(err)
	}
	cliSafe, err := wcC.readOfflineFrame()
	if err != nil {
		t.Fatal(err)
	}
	<-cliHandleDone
	<-srvHandleDone

	if srvSafe.GetV1().GetBandwidthUpgradeNegotiation().GetEventType() != connections.BandwidthUpgradeNegotiationFrame_SAFE_TO_CLOSE_PRIOR_CHANNEL {
		t.Fatalf("expected SAFE_TO_CLOSE_PRIOR_CHANNEL on server prior channel")
	}
	if cliSafe.GetV1().GetBandwidthUpgradeNegotiation().GetEventType() != connections.BandwidthUpgradeNegotiationFrame_SAFE_TO_CLOSE_PRIOR_CHANNEL {
		t.Fatalf("expected SAFE_TO_CLOSE_PRIOR_CHANNEL on client prior channel")
	}

	upgS.handleFrame(ctx, wcS, srvSafe)
	upgC.handleFrame(ctx, wcC, cliSafe)

	// Verify subsequent frames flow cleanly over the upgraded high-speed TCP socket.
	// Also simulate Android BwuManager writing a teardown DISCONNECTION(false,false) on the
	// old socket right after SAFE_TO_CLOSE_PRIOR_CHANNEL — readOfflineFrame must not abort!
	if err := wcC.sendKeepAlive(false); err != nil {
		t.Fatalf("client write on upgraded TCP socket: %v", err)
	}
	kaFrame, err := wcS.readOfflineFrame()
	if err != nil {
		t.Fatalf("server read from upgraded TCP socket: %v", err)
	}
	if kaFrame.GetV1().GetType() != connections.V1Frame_KEEP_ALIVE {
		t.Fatalf("expected KEEP_ALIVE on upgraded socket, got %v", kaFrame.GetV1().GetType())
	}

	// Test NewPrefixedTransport preserves pre-read frame bytes followed by remainder.
	p1, p2 := net.Pipe()
	defer p1.Close()
	defer p2.Close()
	go func() {
		_ = protocol.WriteFrame(p1, []byte("second"))
	}()
	pref := NewPrefixedTransport(NewNetConnTransport(p2, MediumWifiLAN), []byte("first"))
	got1, err := protocol.ReadFrame(pref)
	if err != nil || string(got1) != "first" {
		t.Fatalf("prefixed first frame = (%q, %v), want %q", got1, err, "first")
	}
	got2, err := protocol.ReadFrame(pref)
	if err != nil || string(got2) != "second" {
		t.Fatalf("prefixed second frame = (%q, %v), want %q", got2, err, "second")
	}
}

func TestHotspotUpgradeTargetsAndFrames(t *testing.T) {
	// 1. AddressCandidates take precedence, plus explicit fallback gateway & 0.0.0.0 replacement.
	p32 := int32(43210)
	ssid := "QS-TestAP"
	pass := "secret123456"
	gwZero := "0.0.0.0"
	creds := &connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WifiHotspotCredentials{
		Ssid:     &ssid,
		Password: &pass,
		Port:     &p32,
		Gateway:  &gwZero,
		AddressCandidates: []*connections.ServiceAddress{
			{IpAddress: []byte{192, 168, 49, 1}, Port: &p32},
		},
	}
	targets := collectHotspotTargets(creds, "", 43210)
	if len(targets) != 1 || targets[0] != "192.168.49.1:43210" {
		t.Fatalf("unexpected hotspot targets: %v", targets)
	}

	// Empty candidates + 0.0.0.0 includes fallback hotspot gateway (and any live NM gateway).
	credsEmpty := &connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WifiHotspotCredentials{
		Ssid:     &ssid,
		Password: &pass,
		Port:     &p32,
		Gateway:  &gwZero,
	}
	targetsFallback := collectHotspotTargets(credsEmpty, "qs-test-none", 43210)
	if len(targetsFallback) == 0 || targetsFallback[len(targetsFallback)-1] != "192.168.43.1:43210" {
		t.Fatalf("expected fallback hotspot gateway 192.168.43.1:43210, got %v", targetsFallback)
	}

	// 2. WifiHotspot upgrade path frame encodes gateway/port/frequency and address_candidates.
	hsFrame := newWifiHotspotUpgradePathFrame(ssid, pass, "10.42.0.1", 5555, 2437)
	hsCred := hsFrame.GetV1().GetBandwidthUpgradeNegotiation().GetUpgradePathInfo().GetWifiHotspotCredentials()
	if hsCred.GetGateway() != "10.42.0.1" || hsCred.GetPort() != 5555 || hsCred.GetFrequency() != 2437 || len(hsCred.GetAddressCandidates()) != 1 {
		t.Fatalf("unexpected hotspot frame creds: %+v", hsCred)
	}

	// 3. UpgradePathRequest requests WIFI_HOTSPOT with client capability metadata.
	reqFrame := newUpgradePathRequestFrame(connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_HOTSPOT)
	req := reqFrame.GetV1().GetBandwidthUpgradeNegotiation().GetUpgradePathInfo().GetUpgradePathRequest()
	if len(req.GetMediums()) != 1 || !req.GetMediumMetaData().GetMediumRole().GetSupportWifiHotspotClient() {
		t.Fatalf("unexpected UPGRADE_PATH_REQUEST frame: %+v", req)
	}

	// 4. Subnet heuristic correctly distinguishes same-LAN vs off-LAN IPs.
	if !sameSubnet24(net.ParseIP("192.168.1.25"), net.ParseIP("192.168.1.99")) {
		t.Fatalf("expected same /24 subnet to return true")
	}
	if sameSubnet24(net.ParseIP("10.119.208.31"), net.ParseIP("192.168.43.10")) {
		t.Fatalf("expected different /24 subnets to return false")
	}

	// 5. WifiDirect upgrade path frame and OS_WINDOWS response frame.
	wdFrame := newWifiDirectUpgradePathFrame("DIRECT-AB-quickshare", "pass12345678", "10.42.0.1", 45333, 2437)
	wdUpi := wdFrame.GetV1().GetBandwidthUpgradeNegotiation().GetUpgradePathInfo()
	if wdUpi.GetMedium() != connections.BandwidthUpgradeNegotiationFrame_UpgradePathInfo_WIFI_DIRECT ||
		wdUpi.GetWifiDirectCredentials().GetSsid() != "DIRECT-AB-quickshare" ||
		wdUpi.GetWifiDirectCredentials().GetPort() != 45333 {
		t.Fatalf("unexpected WIFI_DIRECT upgrade frame: %+v", wdUpi)
	}
	winResp := newConnectionResponseAcceptWithOS(connections.OsInfo_WINDOWS)
	if winResp.GetV1().GetConnectionResponse().GetOsInfo().GetType() != connections.OsInfo_WINDOWS {
		t.Fatalf("expected WINDOWS OS info in response")
	}

	// 6. Consent gate defers hotspot upgrade until onConsentAccepted runs.
	uGate := &upgradeState{localID: "RX01", allowWifiAP: true, consentGate: true}
	uGate.offerLocalHotspotUpgrade(context.Background(), newWireConn(nil), false)
	if !uGate.deferredHotspot || uGate.localAPStarted {
		t.Fatalf("expected hotspot to be deferred while consentGate=true and consentAccepted=false")
	}
}

type mockBTAddr string

func (m mockBTAddr) Network() string { return "bluetooth" }
func (m mockBTAddr) String() string  { return string(m) }

type mockBTConn struct {
	net.Conn
}

func (c mockBTConn) LocalAddr() net.Addr  { return mockBTAddr("00:00:00:00:00:01") }
func (c mockBTConn) RemoteAddr() net.Addr { return mockBTAddr("00:00:00:00:00:02") }

func TestDisableEncryptionOnPriorAndUpgradedChannel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Complete real UKEY2 handshake so prior-channel frames require valid UKEY2 encryption.
	priorS, priorC := net.Pipe()
	defer priorS.Close()
	defer priorC.Close()

	wcS := newWireConn(NewNetConnTransport(priorS, MediumWifiLAN))
	wcC := newWireConn(NewNetConnTransport(mockBTConn{Conn: priorC}, MediumUnknown))
	defer wcS.close()
	defer wcC.close()

	if !wcC.isLowBandwidth() {
		t.Fatalf("expected bluetooth conn to report isLowBandwidth=true before upgrade")
	}

	hsDone := make(chan error, 1)
	go func() {
		srvHS := ukey2.NewServerHandshake()
		ci, err := protocol.ReadFrame(priorS)
		if err != nil {
			hsDone <- err
			return
		}
		si, err := srvHS.HandleClientInit(ci)
		if err != nil {
			hsDone <- err
			return
		}
		if err := protocol.WriteFrame(priorS, si); err != nil {
			hsDone <- err
			return
		}
		cf, err := protocol.ReadFrame(priorS)
		if err != nil {
			hsDone <- err
			return
		}
		sess, err := srvHS.HandleClientFinish(cf)
		if err != nil {
			hsDone <- err
			return
		}
		wcS.enableEncryption(sess)
		hsDone <- nil
	}()

	cliHS, ciRaw, err := ukey2.NewClientHandshake()
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.WriteFrame(priorC, ciRaw); err != nil {
		t.Fatal(err)
	}
	siRaw, err := protocol.ReadFrame(priorC)
	if err != nil {
		t.Fatal(err)
	}
	cfRaw, cliSess, err := cliHS.HandleServerInit(siRaw)
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.WriteFrame(priorC, cfRaw); err != nil {
		t.Fatal(err)
	}
	if err := <-hsDone; err != nil {
		t.Fatal(err)
	}
	wcC.enableEncryption(cliSess)

	// Simulated WPA2 upgraded channel where supports_disabling_encryption == true.
	upgS, upgC := net.Pipe()
	defer upgS.Close()
	defer upgC.Close()

	// Drain LAST_WRITE_TO_PRIOR_CHANNEL from client on priorS while commit runs.
	lastCh := make(chan *connections.OfflineFrame, 1)
	go func() {
		f, _ := wcS.readOfflineFrame()
		lastCh <- f
	}()
	if err := wcC.commitWriterUpgradeWithOptions(NewNetConnTransport(upgC, MediumWifiHotspot), true); err != nil {
		t.Fatalf("commitWriterUpgradeWithOptions: %v", err)
	}
	lastF := <-lastCh
	if lastF.GetV1().GetBandwidthUpgradeNegotiation().GetEventType() != connections.BandwidthUpgradeNegotiationFrame_LAST_WRITE_TO_PRIOR_CHANNEL {
		t.Fatalf("expected LAST_WRITE_TO_PRIOR_CHANNEL")
	}

	// Simulate server replying LAST_WRITE + SAFE_TO_CLOSE (STILL UKEY2 encrypted on prior).
	safeAckCh := make(chan *connections.OfflineFrame, 1)
	go func() {
		// Server reads client's SAFE_TO_CLOSE_PRIOR_CHANNEL (still UKEY2-encrypted!), then best-effort plaintext DISCONNECTION.
		f, _ := wcS.readOfflineFrame()
		safeAckCh <- f
		// Read plaintext DISCONNECTION written on prior by completeReaderUpgrade.
		rawDisc, rErr := protocol.ReadFrame(priorS)
		if rErr == nil {
			var df connections.OfflineFrame
			if protoUnmarshalHelper(rawDisc, &df) == nil && df.GetV1().GetType() != connections.V1Frame_DISCONNECTION {
				t.Errorf("expected plaintext DISCONNECTION on closed prior socket, got %v", df.GetV1().GetType())
			}
		}
	}()

	srvLast := newBandwidthUpgradeEventFrame(connections.BandwidthUpgradeNegotiationFrame_LAST_WRITE_TO_PRIOR_CHANNEL)
	upgStateC := &upgradeState{localID: "C001", allowWifiAP: true}
	upgStateC.handleFrame(ctx, wcC, srvLast)

	gotSafe := <-safeAckCh
	if gotSafe.GetV1().GetBandwidthUpgradeNegotiation().GetEventType() != connections.BandwidthUpgradeNegotiationFrame_SAFE_TO_CLOSE_PRIOR_CHANNEL {
		t.Fatalf("expected encrypted SAFE_TO_CLOSE_PRIOR_CHANNEL on prior, got %+v", gotSafe)
	}

	// Server sends encrypted SAFE_TO_CLOSE_PRIOR_CHANNEL to trigger reader upgrade & encryption disable.
	go func() {
		_ = wcS.writeOfflineFrame(newBandwidthUpgradeEventFrame(connections.BandwidthUpgradeNegotiationFrame_SAFE_TO_CLOSE_PRIOR_CHANNEL))
	}()
	sf, err := wcC.readOfflineFrame()
	if err != nil {
		t.Fatal(err)
	}
	upgStateC.handleFrame(ctx, wcC, sf)

	if wcC.isLowBandwidth() {
		t.Fatalf("expected isLowBandwidth=false after upgrade completion")
	}

	// Verify next write on upgC is PLAINTEXT (raw protobuf, readable directly via protocol.ReadFrame).
	readPlainCh := make(chan []byte, 1)
	go func() {
		b, _ := protocol.ReadFrame(upgS)
		readPlainCh <- b
	}()
	if err := wcC.sendKeepAlive(true); err != nil {
		t.Fatalf("sendKeepAlive on unencrypted upgraded socket: %v", err)
	}
	rawPlain := <-readPlainCh
	var ka connections.OfflineFrame
	if err := protoUnmarshalHelper(rawPlain, &ka); err != nil {
		t.Fatalf("expected plaintext OfflineFrame after disableEncryption, got unmarshal err %v", err)
	}
	if ka.GetV1().GetType() != connections.V1Frame_KEEP_ALIVE {
		t.Fatalf("expected KEEP_ALIVE, got %v", ka.GetV1().GetType())
	}
}

func TestSendOutboundBluetoothChunkLimitAndMetadata(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tmpFile := filepath.Join(t.TempDir(), "ble-test.bin")
	payloadData := bytes.Repeat([]byte("Q"), 10*1024)
	if err := os.WriteFile(tmpFile, payloadData, 0o600); err != nil {
		t.Fatal(err)
	}

	srvRaw, cliRaw := net.Pipe()
	defer srvRaw.Close()
	defer cliRaw.Close()

	srvConn := mockBTConn{Conn: srvRaw}
	cliConn := mockBTConn{Conn: cliRaw}

	var sawReqMeta *connections.MediumMetadata
	var maxChunk int
	recvDone := make(chan error, 1)

	go func() {
		defer close(recvDone)
		wc := newWireConn(NewNetConnTransport(srvConn, MediumUnknown))
		defer wc.close()

		reqF, err := wc.readOfflineFrame()
		if err != nil {
			recvDone <- err
			return
		}
		sawReqMeta = reqF.GetV1().GetConnectionRequest().GetMediumMetadata()

		ci, err := wc.readFrame()
		if err != nil {
			recvDone <- err
			return
		}
		srvHS := ukey2.NewServerHandshake()
		si, err := srvHS.HandleClientInit(ci)
		if err != nil {
			recvDone <- err
			return
		}
		if err := wc.writeRaw(si); err != nil {
			recvDone <- err
			return
		}
		cf, err := wc.readFrame()
		if err != nil {
			recvDone <- err
			return
		}
		sess, err := srvHS.HandleClientFinish(cf)
		if err != nil {
			recvDone <- err
			return
		}

		if _, err := wc.readOfflineFrame(); err != nil {
			recvDone <- err
			return
		}
		if err := wc.writeOfflineFrame(newConnectionResponseAcceptFrame()); err != nil {
			recvDone <- err
			return
		}
		wc.enableEncryption(sess)

		bytesBufs := make(map[int64][]byte)
		readSharing := func() (*sharing.Frame, error) {
			for {
				f, err := wc.readOfflineFrame()
				if err != nil {
					return nil, err
				}
				if f.GetV1().GetType() != connections.V1Frame_PAYLOAD_TRANSFER {
					continue
				}
				pt := f.GetV1().GetPayloadTransfer()
				if done, b, err := appendBytesChunk(bytesBufs, pt); err != nil {
					return nil, err
				} else if done {
					var sf sharing.Frame
					if err := protoUnmarshalHelper(b, &sf); err != nil {
						return nil, err
					}
					return &sf, nil
				}
			}
		}

		if _, err := readSharing(); err != nil {
			recvDone <- err
			return
		}
		pke, _ := newPairedKeyEncryptionFrame(nil)
		if err := wc.sendSharingFrame(pke); err != nil {
			recvDone <- err
			return
		}
		if _, err := readSharing(); err != nil {
			recvDone <- err
			return
		}
		if err := wc.sendSharingFrame(newPairedKeyResultUnableFrame()); err != nil {
			recvDone <- err
			return
		}
		if _, err := readSharing(); err != nil {
			recvDone <- err
			return
		}
		if _, err := readSharing(); err != nil {
			recvDone <- err
			return
		}
		if err := wc.sendSharingFrame(newSharingResponseFrame(sharing.ConnectionResponseFrame_ACCEPT)); err != nil {
			recvDone <- err
			return
		}

		var assembled []byte
		for {
			f, err := wc.readOfflineFrame()
			if err != nil {
				recvDone <- err
				return
			}
			if f.GetV1().GetType() != connections.V1Frame_PAYLOAD_TRANSFER {
				continue
			}
			pt := f.GetV1().GetPayloadTransfer()
			if pt.GetPayloadHeader().GetType() != connections.PayloadTransferFrame_PayloadHeader_FILE {
				continue
			}
			chunk := pt.GetPayloadChunk().GetBody()
			if len(chunk) > maxChunk {
				maxChunk = len(chunk)
			}
			assembled = append(assembled, chunk...)
			if pt.GetPayloadChunk().GetFlags()&1 != 0 {
				break
			}
		}
		if !bytes.Equal(assembled, payloadData) {
			recvDone <- fmt.Errorf("file mismatch: got %d bytes", len(assembled))
			return
		}
		_ = wc.sendDisconnectionFrame(false, false)
	}()

	err := SendOutbound(ctx, NewNetConnTransport(cliConn, MediumUnknown), OutboundRequest{
		LocalEndpointID:  "SND1",
		LocalName:        "Sender",
		LocalDeviceType:  protocol.DeviceLaptop,
		Files:            []string{tmpFile},
		AllowWifiUpgrade: false,
	})
	if err != nil {
		t.Fatalf("SendOutbound over mock BT: %v", err)
	}
	if rErr := <-recvDone; rErr != nil {
		t.Fatalf("receiver goroutine: %v", rErr)
	}
	if maxChunk == 0 || maxChunk > lowBandwidthFileChunkSize {
		t.Fatalf("expected BT chunk size <= %d, got %d", lowBandwidthFileChunkSize, maxChunk)
	}
	// Re-verify MediumMetadata when AllowWifiUpgrade=true.
	if sawReqMeta != nil && sawReqMeta.GetMediumRole() != nil && sawReqMeta.GetMediumRole().GetSupportWifiDirectGroupOwner() {
		t.Fatalf("did not expect Wi-Fi GO capability when AllowWifiUpgrade=false")
	}
}

type closeWriteRecorderConn struct {
	net.Conn
	called bool
}

func (c *closeWriteRecorderConn) CloseWrite() error {
	c.called = true
	return nil
}

func TestNetConnTransportAdapterAndCloseWrite(t *testing.T) {
	if tr := NewNetConnTransport(nil, MediumUnknown); tr != nil {
		t.Fatalf("expected nil Transport for nil net.Conn, got %v", tr)
	}

	p1, p2 := net.Pipe()
	defer p1.Close()
	defer p2.Close()

	// Bluetooth connection without CloseWrite(): CloseWrite() must be a safe no-op returning nil,
	// and MediumUnknown should infer the low-bandwidth medium cleanly at the adapter boundary.
	btTests := []struct {
		remote string
		want   Medium
	}{
		{"AA:BB:CC:DD:EE:FF#3", MediumBluetoothRFCOMM},
		{"AA:BB:CC:DD:EE:FF#l2cap-128", MediumBLEL2CAP},
		{"ble-weave#1", MediumBLEWeave},
	}
	for _, tc := range btTests {
		tr := NewNetConnTransport(&customAddrConn{Conn: p1, remote: mockBTAddr(tc.remote)}, MediumUnknown)
		if tr.Medium() != tc.want {
			t.Fatalf("inferred Medium(%q) = %v, want %v", tc.remote, tr.Medium(), tc.want)
		}
		if !IsLowBandwidthMedium(tr.Medium()) {
			t.Fatalf("expected IsLowBandwidthMedium(%v) = true", tr.Medium())
		}
		if err := tr.CloseWrite(); err != nil {
			t.Fatalf("CloseWrite() on non-half-close transport returned error: %v", err)
		}
		if tr.LocalIP() != nil {
			t.Fatalf("expected nil LocalIP on non-TCP conn, got %v", tr.LocalIP())
		}
	}

	// TCP-style connection implementing CloseWrite(): delegates cleanly.
	cwConn := &closeWriteRecorderConn{Conn: p2}
	trCW := NewNetConnTransport(cwConn, MediumWifiLAN)
	if IsLowBandwidthMedium(trCW.Medium()) {
		t.Fatalf("expected IsLowBandwidthMedium(MediumWifiLAN) = false")
	}
	if err := trCW.CloseWrite(); err != nil || !cwConn.called {
		t.Fatalf("expected CloseWrite() delegation, called=%v err=%v", cwConn.called, err)
	}
}

type customAddrConn struct {
	net.Conn
	remote net.Addr
}

func (c *customAddrConn) LocalAddr() net.Addr  { return mockBTAddr("00:00:00:00:00:01") }
func (c *customAddrConn) RemoteAddr() net.Addr { return c.remote }
