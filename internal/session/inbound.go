package session

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/amitpadhan525/quickshare-cli/internal/pb/connections"
	"github.com/amitpadhan525/quickshare-cli/internal/pb/sharing"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	"github.com/amitpadhan525/quickshare-cli/internal/ukey2"
	"google.golang.org/protobuf/proto"
)

// IncomingOffer describes a transfer offered by a remote Quick Share sender.
type IncomingOffer struct {
	Remote    RemoteDevice
	PinCode   string
	Files     []FileItem
	TextTitle string
	TextType  sharing.TextMetadata_Type
	IsText    bool
}

// InboundCallbacks configures user consent and progress reporting for an incoming session.
type InboundCallbacks struct {
	OutputDir         string
	LocalEndpointID   string
	AllowWifiUpgrade  bool
	UpgradeListenPort int
	AcceptUpgradeConn func(remoteEndpointID string) (<-chan net.Conn, func())
	OnStatus          func(msg string)
	OnConsent         func(ctx context.Context, offer IncomingOffer) (bool, error)
	OnProgress        func(progress TransferProgress)
	OnText            func(title string, kind sharing.TextMetadata_Type, content string)
	OnFileDone        func(item FileItem)
}

type incomingFileState struct {
	item        FileItem
	file        *os.File
	written     int64
	createdPath string
	done        bool
}

type readResult struct {
	frame *connections.OfflineFrame
	err   error
}

// HandleInbound runs a complete Quick Share server/receiver session on conn.
func HandleInbound(ctx context.Context, conn net.Conn, cb InboundCallbacks) error {
	wc := newWireConn(conn)
	upg := &upgradeState{
		localID:         cb.LocalEndpointID,
		allowWifiAP:     cb.AllowWifiUpgrade,
		consentGate:     cb.OnConsent != nil,
		upgradePort:     cb.UpgradeListenPort,
		acceptUpgradeFn: cb.AcceptUpgradeConn,
		onStatus:        cb.OnStatus,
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

	// 1. ConnectionRequest
	reqFrame, err := wc.readOfflineFrame()
	if err != nil {
		return fmt.Errorf("read connection request: %w", err)
	}
	if reqFrame.GetV1().GetType() != connections.V1Frame_CONNECTION_REQUEST || reqFrame.GetV1().GetConnectionRequest() == nil {
		return errors.New("expected CONNECTION_REQUEST frame")
	}
	creq := reqFrame.GetV1().GetConnectionRequest()
	epInfo, err := protocol.ParseEndpointInfo(creq.GetEndpointInfo())
	if err != nil {
		return fmt.Errorf("parse remote endpoint info: %w", err)
	}
	remoteName := epInfo.Name
	if remoteName == "" {
		remoteName = creq.GetEndpointName()
	}
	if remoteName == "" {
		remoteName = "Unknown Device"
	}
	remote := RemoteDevice{
		EndpointID: creq.GetEndpointId(),
		Name:       remoteName,
		DeviceType: epInfo.DeviceType,
	}

	// 2. UKEY2 ClientInit -> ServerInit
	clientInitRaw, err := wc.readFrame()
	if err != nil {
		return fmt.Errorf("read UKEY2 ClientInit: %w", err)
	}
	serverHS := ukey2.NewServerHandshake()
	serverInitRaw, err := serverHS.HandleClientInit(clientInitRaw)
	if err != nil {
		var hsErr *ukey2.HandshakeError
		if errors.As(err, &hsErr) {
			if alert, aErr := ukey2.BuildAlert(hsErr.AlertType, hsErr.Msg); aErr == nil {
				_ = wc.writeRaw(alert)
			}
		}
		return err
	}
	if err := wc.writeRaw(serverInitRaw); err != nil {
		return fmt.Errorf("write UKEY2 ServerInit: %w", err)
	}

	// 3. UKEY2 ClientFinish
	clientFinishRaw, err := wc.readFrame()
	if err != nil {
		return fmt.Errorf("read UKEY2 ClientFinish: %w", err)
	}
	ukeySess, err := serverHS.HandleClientFinish(clientFinishRaw)
	if err != nil {
		return err
	}

	// 4. Plaintext ConnectionResponse exchange
	if _, err := readConnectionResponse(wc); err != nil {
		return fmt.Errorf("read ConnectionResponse: %w", err)
	}
	connResp := newConnectionResponseAcceptFrame()
	if cb.AllowWifiUpgrade && wc.isLowBandwidth() {
		// Present WINDOWS on off-LAN BLE links so Android GmsCore enables dynamic role switch rules.
		connResp = newConnectionResponseAcceptWithOS(connections.OsInfo_WINDOWS)
	}
	if err := wc.writeOfflineFrame(connResp); err != nil {
		return fmt.Errorf("write ConnectionResponse: %w", err)
	}

	wc.enableEncryption(ukeySess)
	wc.startKeepAliveLoop()

	// Single encrypted frame reader so KEEP_ALIVE and CANCEL are handled live even during user prompt.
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

	// If initial connection came over Bluetooth, offer the fastest reachable Wi-Fi upgrade (LAN or Hotspot).
	if cb.AllowWifiUpgrade && conn.RemoteAddr() != nil && conn.RemoteAddr().Network() == "bluetooth" {
		upg.setPeerContext(creq.GetEndpointId(), creq.GetMediums(), creq.GetMediumMetadata())
		upg.startBestWifiUpgrade(ctx, wc)
	}

	// 5. PairedKeyEncryption
	pke, err := newPairedKeyEncryptionFrame(nil)
	if err != nil {
		return err
	}
	if err := wc.sendSharingFrame(pke); err != nil {
		return fmt.Errorf("send PairedKeyEncryption: %w", err)
	}

	bytesBufs := make(map[int64][]byte)

	readSharingFrame := func() (*sharing.Frame, error) {
		for {
			res := <-framesCh
			if res.err != nil {
				return nil, res.err
			}
			frame := res.frame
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
					return nil, fmt.Errorf("unexpected payload type %v during setup", pt.GetPayloadHeader().GetType())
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
						return nil, errors.New("transfer canceled by sender")
					}
					return &sf, nil
				}
			}
		}
	}

	peerPKE, err := readSharingFrame()
	if err != nil {
		return fmt.Errorf("receive PairedKeyEncryption: %w", err)
	}
	if peerPKE.GetV1().GetType() != sharing.V1Frame_PAIRED_KEY_ENCRYPTION {
		return fmt.Errorf("expected PAIRED_KEY_ENCRYPTION, got %v", peerPKE.GetV1().GetType())
	}

	// 6. PairedKeyResult exchange
	if err := wc.sendSharingFrame(newPairedKeyResultUnableFrame()); err != nil {
		return fmt.Errorf("send PairedKeyResult: %w", err)
	}
	peerPKR, err := readSharingFrame()
	if err != nil {
		return fmt.Errorf("receive PairedKeyResult: %w", err)
	}
	if peerPKR.GetV1().GetType() != sharing.V1Frame_PAIRED_KEY_RESULT {
		return fmt.Errorf("expected PAIRED_KEY_RESULT, got %v", peerPKR.GetV1().GetType())
	}

	// 7. Introduction
	introFrame, err := readSharingFrame()
	if err != nil {
		return fmt.Errorf("receive Introduction: %w", err)
	}
	if introFrame.GetV1().GetType() != sharing.V1Frame_INTRODUCTION || introFrame.GetV1().GetIntroduction() == nil {
		return fmt.Errorf("expected INTRODUCTION frame, got %v", introFrame.GetV1().GetType())
	}
	intro := introFrame.GetV1().GetIntroduction()

	offer := IncomingOffer{
		Remote:  remote,
		PinCode: ukeySess.PinCode,
	}

	outDir := cb.OutputDir
	if outDir == "" {
		outDir = "."
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}

	filesByPayload := make(map[int64]*incomingFileState)
	reservedPaths := make(map[string]struct{})
	var textPayloadID int64
	var textKind sharing.TextMetadata_Type
	var textTitle string
	var saveTextAsFile bool

	switch {
	case len(intro.GetFileMetadata()) > 0 && len(intro.GetTextMetadata()) == 0:
		for _, fm := range intro.GetFileMetadata() {
			if fm.GetSize() < 0 {
				_ = wc.sendSharingFrame(newSharingResponseFrame(sharing.ConnectionResponseFrame_REJECT))
				wc.sendDisconnection()
				return fmt.Errorf("invalid negative file size %d for %q", fm.GetSize(), fm.GetName())
			}
			pid := fm.GetPayloadId()
			if _, exists := filesByPayload[pid]; exists {
				_ = wc.sendSharingFrame(newSharingResponseFrame(sharing.ConnectionResponseFrame_REJECT))
				wc.sendDisconnection()
				return fmt.Errorf("duplicate payload id %d in introduction", pid)
			}
			dest := uniqueDestPathExcluding(outDir, fm.GetName(), reservedPaths)
			item := FileItem{
				Name:      filepath.Base(dest),
				Size:      fm.GetSize(),
				MimeType:  fm.GetMimeType(),
				PayloadID: pid,
				DestPath:  dest,
			}
			offer.Files = append(offer.Files, item)
			filesByPayload[pid] = &incomingFileState{item: item}
		}
	case len(intro.GetTextMetadata()) == 1 && len(intro.GetFileMetadata()) == 0:
		tm := intro.GetTextMetadata()[0]
		if tm.GetSize() < 0 {
			_ = wc.sendSharingFrame(newSharingResponseFrame(sharing.ConnectionResponseFrame_REJECT))
			wc.sendDisconnection()
			return fmt.Errorf("invalid negative text size %d", tm.GetSize())
		}
		offer.IsText = true
		offer.TextTitle = tm.GetTextTitle()
		offer.TextType = tm.GetType()
		textPayloadID = tm.GetPayloadId()
		textKind = tm.GetType()
		textTitle = tm.GetTextTitle()
		if cb.OnText == nil {
			saveTextAsFile = true
			name := fmt.Sprintf("quickshare-%s.txt", time.Now().Format("2006-01-02-150405"))
			dest := uniqueDestPathExcluding(outDir, name, reservedPaths)
			item := FileItem{
				Name:      filepath.Base(dest),
				Size:      tm.GetSize(),
				MimeType:  "text/plain",
				PayloadID: tm.GetPayloadId(),
				DestPath:  dest,
			}
			offer.Files = append(offer.Files, item)
			filesByPayload[tm.GetPayloadId()] = &incomingFileState{item: item}
		}
	default:
		_ = wc.sendSharingFrame(newSharingResponseFrame(sharing.ConnectionResponseFrame_UNSUPPORTED_ATTACHMENT_TYPE))
		wc.sendDisconnection()
		return errors.New("unsupported attachment combination")
	}

	// 8. User consent (keeping KEEP_ALIVE and remote CANCEL responsive)
	accepted := true
	if cb.OnConsent != nil {
		type consentRes struct {
			ok  bool
			err error
		}
		consentCtx, cancelConsent := context.WithCancel(ctx)
		defer cancelConsent()

		consentCh := make(chan consentRes, 1)
		go func() {
			ok, err := cb.OnConsent(consentCtx, offer)
			consentCh <- consentRes{ok: ok, err: err}
		}()

	waitConsent:
		for {
			select {
			case cr := <-consentCh:
				if cr.err != nil {
					_ = wc.sendSharingFrame(newSharingResponseFrame(sharing.ConnectionResponseFrame_REJECT))
					wc.sendDisconnection()
					return cr.err
				}
				accepted = cr.ok
				break waitConsent
			case res := <-framesCh:
				if res.err != nil {
					cancelConsent()
					return fmt.Errorf("connection closed while waiting for consent: %w", res.err)
				}
				switch res.frame.GetV1().GetType() {
				case connections.V1Frame_KEEP_ALIVE:
					if !res.frame.GetV1().GetKeepAlive().GetAck() {
						_ = wc.sendKeepAlive(true)
					}
				case connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION:
					upg.handleFrame(ctx, wc, res.frame)
				case connections.V1Frame_DISCONNECTION:
					cancelConsent()
					return errors.New("sender disconnected before consent")
				case connections.V1Frame_PAYLOAD_TRANSFER:
					pt := res.frame.GetV1().GetPayloadTransfer()
					if pt != nil && pt.GetPayloadHeader().GetType() == connections.PayloadTransferFrame_PayloadHeader_BYTES {
						if done, data, err := appendBytesChunk(bytesBufs, pt); err == nil && done {
							var sf sharing.Frame
							if proto.Unmarshal(data, &sf) == nil && sf.GetV1().GetType() == sharing.V1Frame_CANCEL {
								cancelConsent()
								return errors.New("transfer canceled by sender")
							}
						}
					}
				}
			}
		}
	}

	if !accepted {
		_ = wc.sendSharingFrame(newSharingResponseFrame(sharing.ConnectionResponseFrame_REJECT))
		wc.sendDisconnection()
		return errors.New("transfer rejected by user")
	}
	upg.onConsentAccepted(ctx, wc)

	cleanupPartial := func() {
		for _, st := range filesByPayload {
			if st.file != nil {
				_ = st.file.Close()
				st.file = nil
			}
			if !st.done && st.createdPath != "" {
				_ = os.Remove(st.createdPath)
			}
		}
	}
	defer cleanupPartial()

	for _, st := range filesByPayload {
		f, err := os.Create(st.item.DestPath)
		if err != nil {
			_ = wc.sendSharingFrame(newSharingResponseFrame(sharing.ConnectionResponseFrame_NOT_ENOUGH_SPACE))
			wc.sendDisconnection()
			return fmt.Errorf("create destination file %s: %w", st.item.DestPath, err)
		}
		st.file = f
		st.createdPath = st.item.DestPath
	}

	if err := wc.sendSharingFrame(newSharingResponseFrame(sharing.ConnectionResponseFrame_ACCEPT)); err != nil {
		return fmt.Errorf("send ACCEPT response: %w", err)
	}

	// 9. Receive payloads
	remainingFiles := len(filesByPayload)
	waitingForText := offer.IsText && !saveTextAsFile

	for remainingFiles > 0 || waitingForText {
		res := <-framesCh
		if res.err != nil {
			return fmt.Errorf("read transfer frame: %w", res.err)
		}
		frame := res.frame
		switch frame.GetV1().GetType() {
		case connections.V1Frame_KEEP_ALIVE:
			if !frame.GetV1().GetKeepAlive().GetAck() {
				_ = wc.sendKeepAlive(true)
			}
		case connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION:
			upg.handleFrame(ctx, wc, frame)
		case connections.V1Frame_DISCONNECTION:
			if remainingFiles == 0 && !waitingForText {
				if d := frame.GetV1().GetDisconnection(); d != nil && d.GetRequestSafeToDisconnect() && !d.GetAckSafeToDisconnect() {
					_ = wc.sendDisconnectionFrame(true, true)
				}
				return nil
			}
			return errors.New("sender disconnected before transfer finished")
		case connections.V1Frame_PAYLOAD_TRANSFER:
			pt := frame.GetV1().GetPayloadTransfer()
			if pt == nil || pt.GetPayloadHeader() == nil || pt.GetPayloadChunk() == nil {
				return errors.New("malformed PAYLOAD_TRANSFER frame")
			}
			hdr := pt.GetPayloadHeader()
			chunk := pt.GetPayloadChunk()
			pid := hdr.GetId()

			switch hdr.GetType() {
			case connections.PayloadTransferFrame_PayloadHeader_BYTES:
				done, data, err := appendBytesChunk(bytesBufs, pt)
				if err != nil {
					return err
				}
				if !done {
					continue
				}
				if waitingForText && pid == textPayloadID {
					if cb.OnText != nil {
						cb.OnText(textTitle, textKind, string(data))
					}
					waitingForText = false
				} else if st, ok := filesByPayload[pid]; ok {
					if st.done || st.file == nil {
						return fmt.Errorf("unexpected duplicate payload data for %s", st.item.Name)
					}
					if int64(len(data)) > st.item.Size {
						return fmt.Errorf("file %s exceeds declared size %d", st.item.Name, st.item.Size)
					}
					if _, err := st.file.Write(data); err != nil {
						return err
					}
					st.written = int64(len(data))
					if err := st.file.Close(); err != nil {
						return err
					}
					st.file = nil
					st.done = true
					remainingFiles--
					if cb.OnProgress != nil {
						cb.OnProgress(TransferProgress{
							FileName:         st.item.Name,
							BytesTransferred: st.written,
							TotalBytes:       st.item.Size,
						})
					}
					if cb.OnFileDone != nil {
						cb.OnFileDone(st.item)
					}
				} else {
					var sf sharing.Frame
					if err := proto.Unmarshal(data, &sf); err == nil && sf.GetV1().GetType() == sharing.V1Frame_CANCEL {
						return errors.New("transfer canceled by sender")
					}
				}

			case connections.PayloadTransferFrame_PayloadHeader_FILE:
				st, ok := filesByPayload[pid]
				if !ok {
					return fmt.Errorf("unknown file payload id %d", pid)
				}
				if st.done || st.file == nil {
					return fmt.Errorf("unexpected duplicate chunk for completed file %s", st.item.Name)
				}
				if chunk.GetOffset() != st.written {
					return fmt.Errorf("invalid chunk offset %d for %s (expected %d)", chunk.GetOffset(), st.item.Name, st.written)
				}
				body := chunk.GetBody()
				if st.written+int64(len(body)) > st.item.Size {
					return fmt.Errorf("file %s exceeds declared size %d", st.item.Name, st.item.Size)
				}
				if len(body) > 0 {
					if _, err := st.file.Write(body); err != nil {
						return fmt.Errorf("write %s: %w", st.item.Name, err)
					}
					st.written += int64(len(body))
					if cb.OnProgress != nil {
						cb.OnProgress(TransferProgress{
							FileName:         st.item.Name,
							BytesTransferred: st.written,
							TotalBytes:       st.item.Size,
						})
					}
				}
				if (chunk.GetFlags() & 1) != 0 {
					if st.written != st.item.Size {
						return fmt.Errorf("file %s incomplete: got %d bytes, expected %d", st.item.Name, st.written, st.item.Size)
					}
					if err := st.file.Close(); err != nil {
						return err
					}
					st.file = nil
					st.done = true
					remainingFiles--
					if cb.OnProgress != nil && st.item.Size == 0 {
						cb.OnProgress(TransferProgress{
							FileName:         st.item.Name,
							BytesTransferred: 0,
							TotalBytes:       0,
						})
					}
					if cb.OnFileDone != nil {
						cb.OnFileDone(st.item)
					}
				}
			}
		}
	}

	// Initiate safe-to-disconnect handshake so Android/Windows senders receive clean completion before socket close.
	if err := wc.sendDisconnectionFrame(true, false); err == nil {
		waitTimer := time.NewTimer(3 * time.Second)
		defer waitTimer.Stop()
	waitAck:
		for {
			select {
			case <-ctx.Done():
				break waitAck
			case <-waitTimer.C:
				break waitAck
			case res := <-framesCh:
				if res.err != nil {
					break waitAck
				}
				switch res.frame.GetV1().GetType() {
				case connections.V1Frame_KEEP_ALIVE:
					if !res.frame.GetV1().GetKeepAlive().GetAck() {
						_ = wc.sendKeepAlive(true)
					}
				case connections.V1Frame_DISCONNECTION:
					if d := res.frame.GetV1().GetDisconnection(); d != nil && d.GetRequestSafeToDisconnect() && !d.GetAckSafeToDisconnect() {
						_ = wc.sendDisconnectionFrame(true, true)
					}
					break waitAck
				}
			}
		}
	}
	return nil
}

func appendBytesChunk(bufs map[int64][]byte, pt *connections.PayloadTransferFrame) (bool, []byte, error) {
	hdr := pt.GetPayloadHeader()
	chunk := pt.GetPayloadChunk()
	pid := hdr.GetId()
	if hdr.GetTotalSize() < 0 || hdr.GetTotalSize() > protocol.MaxFrameSize {
		delete(bufs, pid)
		return false, nil, fmt.Errorf("bytes payload %d invalid size (%d bytes)", pid, hdr.GetTotalSize())
	}
	if _, exists := bufs[pid]; !exists && len(bufs) >= 64 {
		return false, nil, errors.New("too many concurrent incomplete bytes payloads")
	}
	buf := bufs[pid]
	if chunk.GetOffset() != int64(len(buf)) {
		delete(bufs, pid)
		return false, nil, fmt.Errorf("unexpected bytes offset %d (expected %d)", chunk.GetOffset(), len(buf))
	}
	body := chunk.GetBody()
	if int64(len(buf))+int64(len(body)) > protocol.MaxFrameSize {
		delete(bufs, pid)
		return false, nil, fmt.Errorf("bytes payload %d exceeds max frame size", pid)
	}
	if hdr.GetTotalSize() > 0 && int64(len(buf))+int64(len(body)) > hdr.GetTotalSize() {
		delete(bufs, pid)
		return false, nil, fmt.Errorf("bytes payload %d exceeds declared total size %d", pid, hdr.GetTotalSize())
	}
	if len(body) > 0 {
		buf = append(buf, body...)
		bufs[pid] = buf
	}
	if (chunk.GetFlags() & 1) != 0 {
		delete(bufs, pid)
		return true, buf, nil
	}
	return false, nil, nil
}

// IsURL returns true when s looks like an HTTP(S) URL.
func IsURL(s string) bool {
	ls := strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(ls, "http://") || strings.HasPrefix(ls, "https://")
}
