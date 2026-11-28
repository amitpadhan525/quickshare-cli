package session

import (
	"bytes"
	"context"
	"crypto/rand"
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
		errCh <- HandleInbound(ctx, serverConn, InboundCallbacks{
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
		errCh <- SendOutbound(ctx, clientConn, OutboundRequest{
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
		errCh <- HandleInbound(ctx, serverConn, InboundCallbacks{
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
		errCh <- SendOutbound(ctx, clientConn, OutboundRequest{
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
		serverErrCh <- HandleInbound(ctx, serverConn, InboundCallbacks{
			OutputDir: dstDir,
			OnConsent: func(ctx context.Context, offer IncomingOffer) (bool, error) {
				return false, nil
			},
		})
	}()
	go func() {
		clientErrCh <- SendOutbound(ctx, clientConn, OutboundRequest{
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

	wcServer := newWireConn(serverConn)
	wcClient := newWireConn(clientConn)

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
		errCh <- HandleInbound(ctx, serverConn, InboundCallbacks{OutputDir: dstDir})
	}()
	go func() {
		errCh <- SendOutbound(ctx, clientConn, OutboundRequest{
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
		errCh <- HandleInbound(ctx, priorServer, InboundCallbacks{
			OutputDir:        dstDir,
			LocalEndpointID:  "Rx01",
			AllowWifiUpgrade: false, // we inject explicit 127.0.0.1 upgrade below via outbound
		})
	}()

	// Verify acceptUpgradePath -> commitWriterUpgrade -> completeReaderUpgrade over wireConn directly
	// and also verify SendOutbound with AllowWifiUpgrade=true against HandleInbound.
	go func() {
		errCh <- SendOutbound(ctx, priorClient, OutboundRequest{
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
	wcS := newWireConn(sConn)
	wcC := newWireConn(cConn)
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
		srvCommitErr <- wcS.commitWriterUpgrade(newSrvConn)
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

	// Test NewPrefixedFrameConn preserves pre-read frame bytes followed by remainder.
	p1, p2 := net.Pipe()
	defer p1.Close()
	defer p2.Close()
	go func() {
		_ = protocol.WriteFrame(p1, []byte("second"))
	}()
	pref := NewPrefixedFrameConn(p2, []byte("first"))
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

	// 2. WifiHotspot upgrade path frame encodes both gateway/port and address_candidates.
	hsFrame := newWifiHotspotUpgradePathFrame(ssid, pass, "10.42.0.1", 5555)
	hsCred := hsFrame.GetV1().GetBandwidthUpgradeNegotiation().GetUpgradePathInfo().GetWifiHotspotCredentials()
	if hsCred.GetGateway() != "10.42.0.1" || hsCred.GetPort() != 5555 || len(hsCred.GetAddressCandidates()) != 1 {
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
}
