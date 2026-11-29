package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"time"

	"github.com/amitpadhan525/quickshare-cli/internal/pb/connections"
	"github.com/amitpadhan525/quickshare-cli/internal/pb/sharing"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	"github.com/amitpadhan525/quickshare-cli/internal/qr"
	"github.com/amitpadhan525/quickshare-cli/internal/ukey2"
	"github.com/amitpadhan525/quickshare-cli/internal/wifi"
	"google.golang.org/protobuf/proto"
)

// OutboundRequest configures what to send in a Quick Share client session.
type OutboundRequest struct {
	LocalEndpointID   string
	LocalName         string
	LocalDeviceType   protocol.DeviceType
	RemoteEndpointID  string
	Files             []string
	Text              string
	TextIsURL         bool
	QRPairing         *qr.PairingSession
	AllowWifiUpgrade  bool
	UpgradeListenPort int
	AcceptUpgradeConn func(remoteEndpointID string) (<-chan net.Conn, func())
	OnStatus          func(msg string)
	OnPinReady        func(pinCode string)
	OnAccepted        func()
	OnProgress        func(progress TransferProgress)
}

type outgoingFile struct {
	path         string
	name         string
	size         int64
	mimeType     string
	fileType     sharing.FileMetadata_Type
	payloadID    int64
	attachmentID int64
}

// SendOutbound executes a Quick Share client/sender session over conn.
func SendOutbound(ctx context.Context, conn net.Conn, req OutboundRequest) error {
	wc := newWireConn(conn)
	isText := req.Text != ""
	upg := &upgradeState{
		localID:         req.LocalEndpointID,
		peerID:          req.RemoteEndpointID,
		allowWifiAP:     req.AllowWifiUpgrade,
		upgradePort:     req.UpgradeListenPort,
		acceptUpgradeFn: req.AcceptUpgradeConn,
		preferLANOnce:   req.AllowWifiUpgrade && wc.isLowBandwidth() && !isText,
		onStatus:        req.OnStatus,
	}
	defer func() {
		wc.close()
		upg.closeAll()
	}()

	go func() {
		select {
		case <-ctx.Done():
			wc.close()
		case <-wc.closedCh:
		}
	}()

	var outFiles []outgoingFile
	var totalBytes int64
	if !isText {
		if len(req.Files) == 0 {
			return errors.New("no files specified to send")
		}
		for _, p := range req.Files {
			st, err := os.Stat(p)
			if err != nil {
				return fmt.Errorf("stat %s: %w", p, err)
			}
			if st.IsDir() {
				return fmt.Errorf("%s is a directory; pass files inside it", p)
			}
			name := SanitizeFilename(filepath.Base(p))
			mimeType := DetectMimeType(p)
			outFiles = append(outFiles, outgoingFile{
				path:         p,
				name:         name,
				size:         st.Size(),
				mimeType:     mimeType,
				fileType:     DetectFileType(p, mimeType),
				payloadID:    randomInt64(),
				attachmentID: randomInt64(),
			})
			totalBytes += st.Size()
		}
	}

	// 1. Send ConnectionRequest
	epInfoBytes, err := (&protocol.EndpointInfo{
		Name:       req.LocalName,
		DeviceType: req.LocalDeviceType,
		Visible:    true,
	}).Marshal()
	if err != nil {
		return err
	}

	ver := connections.OfflineFrame_V1
	ft := connections.V1Frame_CONNECTION_REQUEST
	connMode := connections.ConnectionRequestFrame_LEGACY
	kaInterval := int32(keepAliveInterval / time.Millisecond)
	kaTimeout := int32(30000)
	supports5G := wifi.Supports5GHz()
	apFreq := int32(-1)
	medMeta := &connections.MediumMetadata{
		Supports_5Ghz: &supports5G,
		ApFrequency:   &apFreq,
	}
	if req.AllowWifiUpgrade {
		canHostAP := wifi.CanHostHotspot()
		hsClient := true
		wdClient := true
		wdGO := true
		medMeta.MediumRole = &connections.MediumRole{
			SupportWifiHotspotClient:     &hsClient,
			SupportWifiHotspotHost:       &canHostAP,
			SupportWifiDirectGroupClient: &wdClient,
			SupportWifiDirectGroupOwner:  &wdGO,
		}
		medMeta.SupportedWifiDirectAuthTypes = []connections.MediumMetadata_WifiDirectAuthType{
			connections.MediumMetadata_WIFI_DIRECT_WITH_PASSWORD,
		}
	}
	if ip4 := localIPv4(conn); len(ip4) == 4 {
		medMeta.IpAddress = ip4
	}
	var mediums []connections.ConnectionRequestFrame_Medium
	if wc.isLowBandwidth() {
		if req.AllowWifiUpgrade {
			mediums = []connections.ConnectionRequestFrame_Medium{
				connections.ConnectionRequestFrame_WIFI_LAN,
				connections.ConnectionRequestFrame_WIFI_DIRECT,
				connections.ConnectionRequestFrame_WIFI_HOTSPOT,
				connections.ConnectionRequestFrame_BLE_L2CAP,
			}
		} else {
			mediums = []connections.ConnectionRequestFrame_Medium{
				connections.ConnectionRequestFrame_BLE_L2CAP,
			}
		}
	} else {
		mediums = []connections.ConnectionRequestFrame_Medium{
			connections.ConnectionRequestFrame_WIFI_LAN,
		}
		if req.AllowWifiUpgrade {
			mediums = append(mediums,
				connections.ConnectionRequestFrame_WIFI_HOTSPOT,
				connections.ConnectionRequestFrame_WIFI_DIRECT,
				connections.ConnectionRequestFrame_BLUETOOTH,
			)
		}
	}
	connReq := &connections.OfflineFrame{
		Version: &ver,
		V1: &connections.V1Frame{
			Type: &ft,
			ConnectionRequest: &connections.ConnectionRequestFrame{
				EndpointId:              &req.LocalEndpointID,
				EndpointName:            &req.LocalName,
				EndpointInfo:            epInfoBytes,
				Mediums:                 mediums,
				MediumMetadata:          medMeta,
				KeepAliveIntervalMillis: &kaInterval,
				KeepAliveTimeoutMillis:  &kaTimeout,
				ConnectionMode:          &connMode,
			},
		},
	}
	if err := wc.writeOfflineFrame(connReq); err != nil {
		return fmt.Errorf("send ConnectionRequest: %w", err)
	}

	// 2. UKEY2 ClientInit -> read ServerInit -> send ClientFinish
	clientHS, clientInitRaw, err := ukey2.NewClientHandshake()
	if err != nil {
		return err
	}
	if err := wc.writeRaw(clientInitRaw); err != nil {
		return fmt.Errorf("send UKEY2 ClientInit: %w", err)
	}
	serverInitRaw, err := wc.readFrame()
	if err != nil {
		return fmt.Errorf("read UKEY2 ServerInit: %w", err)
	}
	clientFinishRaw, ukeySess, err := clientHS.HandleServerInit(serverInitRaw)
	if err != nil {
		var hsErr *ukey2.HandshakeError
		if errors.As(err, &hsErr) {
			if alert, aErr := ukey2.BuildAlert(hsErr.AlertType, hsErr.Msg); aErr == nil {
				_ = wc.writeRaw(alert)
			}
		}
		return err
	}
	if err := wc.writeRaw(clientFinishRaw); err != nil {
		return fmt.Errorf("send UKEY2 ClientFinish: %w", err)
	}

	// 3. Plaintext ConnectionResponse exchange
	connResp := newConnectionResponseAcceptFrame()
	if req.AllowWifiUpgrade && wc.isLowBandwidth() {
		connResp = newConnectionResponseAcceptWithOS(connections.OsInfo_WINDOWS)
	}
	if err := wc.writeOfflineFrame(connResp); err != nil {
		return fmt.Errorf("send ConnectionResponse: %w", err)
	}
	peerResp, err := readConnectionResponse(wc)
	if err != nil {
		return fmt.Errorf("read ConnectionResponse: %w", err)
	}
	if peerResp.GetV1().GetConnectionResponse().GetResponse() != connections.ConnectionResponseFrame_ACCEPT {
		return fmt.Errorf("connection rejected by peer: %v", peerResp.GetV1().GetConnectionResponse().GetResponse())
	}

	wc.enableEncryption(ukeySess)
	wc.startKeepAliveLoop()

	if req.OnPinReady != nil {
		req.OnPinReady(ukeySess.PinCode)
	}

	bytesBufs := make(map[int64][]byte)
	readSharingFrame := func() (*sharing.Frame, error) {
		for {
			frame, err := wc.readOfflineFrame()
			if err != nil {
				return nil, err
			}
			switch frame.GetV1().GetType() {
			case connections.V1Frame_KEEP_ALIVE:
				if !frame.GetV1().GetKeepAlive().GetAck() {
					_ = wc.sendKeepAlive(true)
				}
			case connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION:
				upg.handleFrame(ctx, wc, frame)
			case connections.V1Frame_DISCONNECTION:
				return nil, errors.New("peer disconnected")
			case connections.V1Frame_PAYLOAD_TRANSFER:
				pt := frame.GetV1().GetPayloadTransfer()
				if pt == nil || pt.GetPayloadHeader() == nil || pt.GetPayloadChunk() == nil {
					return nil, errors.New("malformed PAYLOAD_TRANSFER frame")
				}
				if pt.GetPayloadHeader().GetType() != connections.PayloadTransferFrame_PayloadHeader_BYTES {
					continue
				}
				done, data, err := appendBytesChunk(bytesBufs, pt)
				if err != nil {
					return nil, err
				}
				if done {
					var sf sharing.Frame
					if err := proto.Unmarshal(data, &sf); err != nil {
						return nil, fmt.Errorf("unmarshal sharing Frame: %w", err)
					}
					if sf.GetV1().GetType() == sharing.V1Frame_CANCEL {
						return nil, errors.New("transfer canceled by recipient")
					}
					return &sf, nil
				}
			}
		}
	}

	// 4. PairedKeyEncryption
	var qrSig []byte
	if req.QRPairing != nil {
		qrSig, err = req.QRPairing.SignAuthKey(ukeySess.AuthKey)
		if err != nil {
			return fmt.Errorf("sign QR auth key: %w", err)
		}
	}
	pke, err := newPairedKeyEncryptionFrame(qrSig)
	if err != nil {
		return err
	}
	if err := wc.sendSharingFrame(pke); err != nil {
		return fmt.Errorf("send PairedKeyEncryption: %w", err)
	}
	peerPKE, err := readSharingFrame()
	if err != nil {
		return fmt.Errorf("read PairedKeyEncryption: %w", err)
	}
	if peerPKE.GetV1().GetType() != sharing.V1Frame_PAIRED_KEY_ENCRYPTION {
		return fmt.Errorf("expected PAIRED_KEY_ENCRYPTION, got %v", peerPKE.GetV1().GetType())
	}

	// 5. PairedKeyResult
	if err := wc.sendSharingFrame(newPairedKeyResultUnableFrame()); err != nil {
		return fmt.Errorf("send PairedKeyResult: %w", err)
	}
	peerPKR, err := readSharingFrame()
	if err != nil {
		return fmt.Errorf("read PairedKeyResult: %w", err)
	}
	if peerPKR.GetV1().GetType() != sharing.V1Frame_PAIRED_KEY_RESULT {
		return fmt.Errorf("expected PAIRED_KEY_RESULT, got %v", peerPKR.GetV1().GetType())
	}

	// 6. Send Introduction
	sVer := sharing.Frame_V1
	sType := sharing.V1Frame_INTRODUCTION
	intro := &sharing.IntroductionFrame{}
	textPayloadID := randomInt64()
	textAttachmentID := randomInt64()

	if isText {
		tt := sharing.TextMetadata_TEXT
		title := "Text"
		if req.TextIsURL || IsURL(req.Text) {
			tt = sharing.TextMetadata_URL
			title = "URL"
		}
		sz := int64(len(req.Text))
		intro.TextMetadata = []*sharing.TextMetadata{
			{
				Type:      &tt,
				TextTitle: &title,
				Size:      &sz,
				PayloadId: &textPayloadID,
				Id:        &textAttachmentID,
			},
		}
	} else {
		for i := range outFiles {
			f := &outFiles[i]
			intro.FileMetadata = append(intro.FileMetadata, &sharing.FileMetadata{
				Name:      &f.name,
				Type:      &f.fileType,
				PayloadId: &f.payloadID,
				Size:      &f.size,
				MimeType:  &f.mimeType,
				Id:        &f.attachmentID,
			})
		}
	}

	introFrame := &sharing.Frame{
		Version: &sVer,
		V1: &sharing.V1Frame{
			Type:         &sType,
			Introduction: intro,
		},
	}
	if err := wc.sendSharingFrame(introFrame); err != nil {
		return fmt.Errorf("send Introduction: %w", err)
	}
	if err := wc.sendSharingFrame(newSharingResponseFrame(sharing.ConnectionResponseFrame_ACCEPT)); err != nil {
		return fmt.Errorf("send sender ACCEPT response: %w", err)
	}

	// 7. Wait for recipient consent
	consentFrame, err := readSharingFrame()
	if err != nil {
		return fmt.Errorf("wait for recipient response: %w", err)
	}
	if consentFrame.GetV1().GetType() != sharing.V1Frame_RESPONSE || consentFrame.GetV1().GetConnectionResponse() == nil {
		return fmt.Errorf("expected RESPONSE frame, got %v", consentFrame.GetV1().GetType())
	}
	switch consentFrame.GetV1().GetConnectionResponse().GetStatus() {
	case sharing.ConnectionResponseFrame_ACCEPT:
		if req.OnAccepted != nil {
			req.OnAccepted()
		}
	case sharing.ConnectionResponseFrame_REJECT:
		wc.sendDisconnection()
		return errors.New("transfer rejected by recipient")
	case sharing.ConnectionResponseFrame_NOT_ENOUGH_SPACE:
		wc.sendDisconnection()
		return errors.New("recipient does not have enough storage space")
	case sharing.ConnectionResponseFrame_TIMED_OUT:
		wc.sendDisconnection()
		return errors.New("transfer timed out waiting for recipient")
	case sharing.ConnectionResponseFrame_UNSUPPORTED_ATTACHMENT_TYPE:
		wc.sendDisconnection()
		return errors.New("recipient reported unsupported attachment type")
	default:
		wc.sendDisconnection()
		return fmt.Errorf("transfer declined: %v", consentFrame.GetV1().GetConnectionResponse().GetStatus())
	}

	// Read incoming frames on a single goroutine so keep-alives, cancel, and safe disconnection are handled cleanly.
	framesCh := make(chan readResult, 16)
	go func() {
		for {
			f, err := wc.readOfflineFrame()
			select {
			case framesCh <- readResult{frame: f, err: err}:
			case <-wc.closedCh:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	checkCancel := func() error {
		for {
			select {
			case res := <-framesCh:
				if res.err != nil {
					return fmt.Errorf("connection closed during transfer: %w", res.err)
				}
				switch res.frame.GetV1().GetType() {
				case connections.V1Frame_KEEP_ALIVE:
					if !res.frame.GetV1().GetKeepAlive().GetAck() {
						_ = wc.sendKeepAlive(true)
					}
				case connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION:
					upg.handleFrame(ctx, wc, res.frame)
				case connections.V1Frame_DISCONNECTION:
					return errors.New("recipient disconnected during transfer")
				case connections.V1Frame_PAYLOAD_TRANSFER:
					pt := res.frame.GetV1().GetPayloadTransfer()
					if pt != nil && pt.GetPayloadHeader().GetType() == connections.PayloadTransferFrame_PayloadHeader_BYTES {
						if done, data, err := appendBytesChunk(bytesBufs, pt); err == nil && done {
							var sf sharing.Frame
							if proto.Unmarshal(data, &sf) == nil && sf.GetV1().GetType() == sharing.V1Frame_CANCEL {
								return errors.New("transfer canceled by recipient")
							}
						}
					}
				}
			default:
				return nil
			}
		}
	}

	waitForReceiverDisconnect := func() {
		timer := time.NewTimer(15 * time.Second)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				_ = wc.sendDisconnectionFrame(false, false)
				return
			case res := <-framesCh:
				if res.err != nil {
					return
				}
				switch res.frame.GetV1().GetType() {
				case connections.V1Frame_KEEP_ALIVE:
					if !res.frame.GetV1().GetKeepAlive().GetAck() {
						_ = wc.sendKeepAlive(true)
					}
				case connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION:
					upg.handleFrame(ctx, wc, res.frame)
				case connections.V1Frame_DISCONNECTION:
					if d := res.frame.GetV1().GetDisconnection(); d != nil && d.GetRequestSafeToDisconnect() && !d.GetAckSafeToDisconnect() {
						_ = wc.sendDisconnectionFrame(true, true)
					}
					return
				}
			}
		}
	}

	// 8. Stream payload(s)
	if isText {
		if err := wc.sendBytesPayload(textPayloadID, []byte(req.Text)); err != nil {
			return fmt.Errorf("send text payload: %w", err)
		}
		waitForReceiverDisconnect()
		return nil
	}

	// On Bluetooth/BLE, give Android a brief window to offer or finish a Wi-Fi upgrade
	// before streaming multi-KB chunks so large files transfer at full Wi-Fi speed.
	if req.AllowWifiUpgrade && wc.isLowBandwidth() {
		bwuTimer := time.NewTimer(6 * time.Second)
		retryExtended := false
		activeExtended := false
		tick := time.NewTicker(100 * time.Millisecond)
	waitBWU:
		for wc.isLowBandwidth() {
			select {
			case <-ctx.Done():
				bwuTimer.Stop()
				tick.Stop()
				return ctx.Err()
			case <-tick.C:
				if !wc.isLowBandwidth() {
					break waitBWU
				}
				if !retryExtended && upg.hasDeclinedOnce() {
					retryExtended = true
					if !bwuTimer.Stop() {
						select {
						case <-bwuTimer.C:
						default:
						}
					}
					bwuTimer.Reset(15 * time.Second)
				}
				if !activeExtended && (upg.isHostingHotspot() || upg.isInFlight()) {
					activeExtended = true
					if !bwuTimer.Stop() {
						select {
						case <-bwuTimer.C:
						default:
						}
					}
					bwuTimer.Reset(45 * time.Second)
				}
			case <-bwuTimer.C:
				if !activeExtended && (upg.isHostingHotspot() || upg.isInFlight()) {
					activeExtended = true
					bwuTimer.Reset(45 * time.Second)
					continue
				}
				if !retryExtended && upg.hasDeclinedOnce() {
					retryExtended = true
					bwuTimer.Reset(15 * time.Second)
					continue
				}
				break waitBWU
			case res := <-framesCh:
				if res.err != nil {
					bwuTimer.Stop()
					tick.Stop()
					return fmt.Errorf("connection closed waiting for upgrade: %w", res.err)
				}
				switch res.frame.GetV1().GetType() {
				case connections.V1Frame_KEEP_ALIVE:
					if !res.frame.GetV1().GetKeepAlive().GetAck() {
						_ = wc.sendKeepAlive(true)
					}
				case connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION:
					upg.handleFrame(ctx, wc, res.frame)
					if !wc.isLowBandwidth() {
						break waitBWU
					}
				case connections.V1Frame_DISCONNECTION:
					bwuTimer.Stop()
					tick.Stop()
					return errors.New("recipient disconnected before transfer")
				case connections.V1Frame_PAYLOAD_TRANSFER:
					pt := res.frame.GetV1().GetPayloadTransfer()
					if pt != nil && pt.GetPayloadHeader().GetType() == connections.PayloadTransferFrame_PayloadHeader_BYTES {
						if done, data, err := appendBytesChunk(bytesBufs, pt); err == nil && done {
							var sf sharing.Frame
							if proto.Unmarshal(data, &sf) == nil && sf.GetV1().GetType() == sharing.V1Frame_CANCEL {
								bwuTimer.Stop()
								tick.Stop()
								return errors.New("transfer canceled by recipient")
							}
						}
					}
				}
			}
		}
		bwuTimer.Stop()
		tick.Stop()
		if wc.isLowBandwidth() {
			upg.status("[BETA] Continuing over Bluetooth/BLE (3 KB frames)...")
		}
	}

	var sentTotal int64
	buf := make([]byte, fileChunkSize)
	for _, f := range outFiles {
		if err := checkCancel(); err != nil {
			return err
		}

		fh, err := os.Open(f.path)
		if err != nil {
			_ = wc.sendSharingFrame(newSharingCancelFrame())
			wc.sendDisconnection()
			return fmt.Errorf("open %s: %w", f.path, err)
		}

		var offset int64
		for {
			if err := checkCancel(); err != nil {
				_ = fh.Close()
				return err
			}
			readLimit := fileChunkSize
			if wc.isLowBandwidth() {
				readLimit = lowBandwidthFileChunkSize
			}
			n, readErr := fh.Read(buf[:readLimit])
			if n > 0 {
				if offset+int64(n) > f.size {
					_ = fh.Close()
					_ = wc.sendSharingFrame(newSharingCancelFrame())
					wc.sendDisconnection()
					return fmt.Errorf("file %s grew during transfer", f.name)
				}
				chunkCopy := make([]byte, n)
				copy(chunkCopy, buf[:n])
				frame := newPayloadTransferFrame(
					f.payloadID,
					connections.PayloadTransferFrame_PayloadHeader_FILE,
					f.size,
					offset,
					0,
					chunkCopy,
				)
				if err := wc.writeOfflineFrame(frame); err != nil {
					_ = fh.Close()
					return fmt.Errorf("send chunk for %s: %w", f.name, err)
				}
				offset += int64(n)
				sentTotal += int64(n)
				if req.OnProgress != nil {
					req.OnProgress(TransferProgress{
						FileName:         f.name,
						BytesTransferred: sentTotal,
						TotalBytes:       totalBytes,
					})
				}
			}
			if readErr == io.EOF {
				break
			}
			if readErr != nil {
				_ = fh.Close()
				_ = wc.sendSharingFrame(newSharingCancelFrame())
				wc.sendDisconnection()
				return fmt.Errorf("read %s: %w", f.path, readErr)
			}
		}
		_ = fh.Close()

		// Send explicit LAST_CHUNK frame.
		eofFrame := newPayloadTransferFrame(
			f.payloadID,
			connections.PayloadTransferFrame_PayloadHeader_FILE,
			f.size,
			offset,
			1,
			nil,
		)
		if err := wc.writeOfflineFrame(eofFrame); err != nil {
			return fmt.Errorf("send EOF for %s: %w", f.name, err)
		}
	}

	// Wait for receiver (Android/Win11) to finalize payloads and disconnect cleanly (matches DelayComplete).
	waitForReceiverDisconnect()
	return nil
}
