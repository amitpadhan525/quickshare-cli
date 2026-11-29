package session

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"mime"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/amitpadhan525/quickshare-cli/internal/pb/connections"
	"github.com/amitpadhan525/quickshare-cli/internal/pb/sharing"
	"github.com/amitpadhan525/quickshare-cli/internal/protocol"
	"github.com/amitpadhan525/quickshare-cli/internal/ukey2"
	"google.golang.org/protobuf/proto"
)

const (
	keepAliveInterval         = 10 * time.Second
	fileChunkSize             = 512 * 1024
	lowBandwidthFileChunkSize = 3 * 1024
)

// RemoteDevice describes the connected peer.
type RemoteDevice struct {
	EndpointID string
	Name       string
	DeviceType protocol.DeviceType
}

// FileItem describes an offered or outgoing file.
type FileItem struct {
	Name      string
	Size      int64
	MimeType  string
	PayloadID int64
	DestPath  string
}

// TransferProgress reports real-time byte progress.
type TransferProgress struct {
	FileName         string
	BytesTransferred int64
	TotalBytes       int64
}

func localOSType() connections.OsInfo_OsType {
	switch runtime.GOOS {
	case "linux":
		return connections.OsInfo_LINUX
	case "windows":
		return connections.OsInfo_WINDOWS
	case "darwin":
		return connections.OsInfo_APPLE
	default:
		return connections.OsInfo_UNKNOWN_OS_TYPE
	}
}

func randomBytes(n int) ([]byte, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return b, nil
}

func randomInt64() int64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	v := int64(binary.LittleEndian.Uint64(b[:]) & math.MaxInt64)
	if v == 0 {
		return 1
	}
	return v
}

func localIPv4(conn net.Conn) []byte {
	if conn == nil {
		return nil
	}
	tcpAddr, ok := conn.LocalAddr().(*net.TCPAddr)
	if !ok || tcpAddr == nil || tcpAddr.IP == nil {
		return nil
	}
	ip4 := tcpAddr.IP.To4()
	if ip4 == nil || ip4.IsLoopback() {
		return nil
	}
	out := make([]byte, 4)
	copy(out, ip4)
	return out
}

func readConnectionResponse(wc *wireConn) (*connections.OfflineFrame, error) {
	for {
		frame, err := wc.readOfflineFrame()
		if err != nil {
			return nil, err
		}
		ft := frame.GetV1().GetType()
		switch ft {
		case connections.V1Frame_CONNECTION_RESPONSE:
			return frame, nil
		case connections.V1Frame_KEEP_ALIVE:
			if !frame.GetV1().GetKeepAlive().GetAck() {
				_ = wc.sendKeepAlive(true)
			}
		case connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION:
			// Ignore early bandwidth-upgrade hints when already on Wi-Fi LAN TCP.
		case connections.V1Frame_DISCONNECTION:
			return nil, errors.New("peer disconnected during handshake")
		default:
			if int32(ft) >= 10 {
				// Ignore newer/extension Nearby control frames (e.g. type 12 BANDWIDTH_UPGRADE_RETRY).
				continue
			}
			return nil, fmt.Errorf("expected CONNECTION_RESPONSE, got %v", ft)
		}
	}
}

// wireConn serializes writes over a net.Conn and switches cleanly to UKEY2 encryption and upgraded links.
type wireConn struct {
	wconn                net.Conn
	rconn                net.Conn
	pendingConn          net.Conn
	priorConn            net.Conn
	pauseCh              chan struct{}
	sawRemoteLastWrite   bool
	sentSafeToClose      bool
	sawRemoteSafeToClose bool
	disableEncOnComplete bool
	initialBluetooth     bool
	upgraded             bool
	upgradeMu            sync.Mutex
	writeMu              sync.Mutex
	encMu                sync.RWMutex
	ukeySess             *ukey2.Session
	encrypted            bool
	closedOnce           sync.Once
	closedCh             chan struct{}
}

func newWireConn(conn net.Conn) *wireConn {
	isBT := conn != nil && conn.RemoteAddr() != nil && conn.RemoteAddr().Network() == "bluetooth"
	return &wireConn{
		wconn:            conn,
		rconn:            conn,
		initialBluetooth: isBT,
		closedCh:         make(chan struct{}),
	}
}

func (w *wireConn) enableEncryption(sess *ukey2.Session) {
	w.encMu.Lock()
	w.ukeySess = sess
	w.encrypted = true
	w.encMu.Unlock()
}

func (w *wireConn) disableEncryption() {
	w.encMu.Lock()
	w.encrypted = false
	w.encMu.Unlock()
}

func (w *wireConn) isLowBandwidth() bool {
	w.upgradeMu.Lock()
	low := w.initialBluetooth && !w.upgraded
	w.upgradeMu.Unlock()
	return low
}

func (w *wireConn) waitWriterUnpaused() error {
	for {
		w.upgradeMu.Lock()
		ch := w.pauseCh
		w.upgradeMu.Unlock()
		if ch == nil {
			return nil
		}
		select {
		case <-ch:
		case <-w.closedCh:
			return net.ErrClosed
		}
	}
}

func (w *wireConn) isWritePaused() bool {
	w.upgradeMu.Lock()
	paused := w.pauseCh != nil
	w.upgradeMu.Unlock()
	return paused
}

func (w *wireConn) sealOfflineFrameLocked(frame *connections.OfflineFrame) ([]byte, error) {
	raw, err := proto.Marshal(frame)
	if err != nil {
		return nil, err
	}
	w.encMu.RLock()
	enc := w.encrypted
	sess := w.ukeySess
	w.encMu.RUnlock()

	if enc && sess != nil {
		return sess.EncryptMessage(raw)
	}
	return raw, nil
}

func (w *wireConn) writeRaw(data []byte) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()
	return protocol.WriteFrame(w.wconn, data)
}

func (w *wireConn) writeOfflineFrame(frame *connections.OfflineFrame) error {
	if err := w.waitWriterUnpaused(); err != nil {
		return err
	}
	w.writeMu.Lock()
	defer w.writeMu.Unlock()

	out, err := w.sealOfflineFrameLocked(frame)
	if err != nil {
		return err
	}
	return protocol.WriteFrame(w.wconn, out)
}

func (w *wireConn) writeOfflineFrameOnPrior(frame *connections.OfflineFrame) error {
	w.writeMu.Lock()
	defer w.writeMu.Unlock()

	w.upgradeMu.Lock()
	prior := w.priorConn
	if prior == nil {
		prior = w.rconn
	}
	w.upgradeMu.Unlock()
	if prior == nil {
		return errors.New("no prior channel")
	}

	out, err := w.sealOfflineFrameLocked(frame)
	if err != nil {
		return err
	}
	return protocol.WriteFrame(prior, out)
}

// commitWriterUpgrade records newConn for the reader, sends LAST_WRITE_TO_PRIOR_CHANNEL
// on the old socket, and pauses new writes on newConn until SAFE_TO_CLOSE_PRIOR_CHANNEL
// drains the old socket (preventing UKEY2 sequence desynchronization).
func (w *wireConn) commitWriterUpgrade(newConn net.Conn) error {
	return w.commitWriterUpgradeWithOptions(newConn, false)
}

func (w *wireConn) commitWriterUpgradeWithOptions(newConn net.Conn, disableEncryption bool) error {
	lastWrite := newBandwidthUpgradeEventFrame(connections.BandwidthUpgradeNegotiationFrame_LAST_WRITE_TO_PRIOR_CHANNEL)
	safeFrame := newBandwidthUpgradeEventFrame(connections.BandwidthUpgradeNegotiationFrame_SAFE_TO_CLOSE_PRIOR_CHANNEL)

	w.writeMu.Lock()
	defer w.writeMu.Unlock()

	out, err := w.sealOfflineFrameLocked(lastWrite)
	if err != nil {
		_ = newConn.Close()
		return err
	}
	oldConn := w.wconn
	if err := protocol.WriteFrame(oldConn, out); err != nil {
		_ = newConn.Close()
		return err
	}

	pauseCh := make(chan struct{})
	w.upgradeMu.Lock()
	w.pendingConn = newConn
	w.priorConn = oldConn
	w.pauseCh = pauseCh
	w.disableEncOnComplete = disableEncryption
	w.upgraded = true
	alreadySawLastWrite := w.sawRemoteLastWrite
	w.upgradeMu.Unlock()

	w.wconn = newConn

	if alreadySawLastWrite {
		if safeOut, sErr := w.sealOfflineFrameLocked(safeFrame); sErr == nil {
			_ = protocol.WriteFrame(oldConn, safeOut)
		}
		w.upgradeMu.Lock()
		w.sentSafeToClose = true
		bothDone := w.sawRemoteSafeToClose
		w.upgradeMu.Unlock()
		if bothDone {
			w.completeReaderUpgrade()
		}
	}

	// Safety net in case a remote stack switches sockets without sending SAFE_TO_CLOSE_PRIOR_CHANNEL.
	go func(pc chan struct{}) {
		t := time.NewTimer(2500 * time.Millisecond)
		defer t.Stop()
		select {
		case <-pc:
		case <-w.closedCh:
		case <-t.C:
			w.upgradeMu.Lock()
			disEnc := false
			if w.pauseCh == pc {
				w.pauseCh = nil
				disEnc = w.disableEncOnComplete
				w.disableEncOnComplete = false
				close(pc)
			}
			w.upgradeMu.Unlock()
			if disEnc {
				w.disableEncryption()
			}
		}
	}(pauseCh)

	return nil
}

// handleLastWriteOnPrior responds on the prior socket with SAFE_TO_CLOSE_PRIOR_CHANNEL
// (or defers it until commitWriterUpgrade creates pendingConn).
func (w *wireConn) handleLastWriteOnPrior() {
	w.upgradeMu.Lock()
	w.sawRemoteLastWrite = true
	ready := w.pendingConn != nil && !w.sentSafeToClose
	w.upgradeMu.Unlock()
	if ready {
		_ = w.writeOfflineFrameOnPrior(newBandwidthUpgradeEventFrame(connections.BandwidthUpgradeNegotiationFrame_SAFE_TO_CLOSE_PRIOR_CHANNEL))
		w.upgradeMu.Lock()
		w.sentSafeToClose = true
		bothDone := w.sawRemoteSafeToClose
		w.upgradeMu.Unlock()
		if bothDone {
			w.completeReaderUpgrade()
		}
	}
}

func (w *wireConn) markRemoteSafeToClose() {
	w.upgradeMu.Lock()
	w.sawRemoteSafeToClose = true
	bothDone := w.sentSafeToClose && w.pendingConn != nil
	w.upgradeMu.Unlock()
	if bothDone {
		w.completeReaderUpgrade()
	}
}

// completeReaderUpgrade swaps the reader socket from the prior channel to pendingConn,
// notifies the prior channel via plaintext DISCONNECTION, closes it, applies any
// supports_disabling_encryption transition, and resumes queued writes on the upgraded channel.
func (w *wireConn) completeReaderUpgrade() bool {
	w.upgradeMu.Lock()
	next := w.pendingConn
	pc := w.pauseCh
	prior := w.priorConn
	disEnc := w.disableEncOnComplete
	w.pendingConn = nil
	w.priorConn = nil
	w.pauseCh = nil
	w.disableEncOnComplete = false
	w.sawRemoteLastWrite = false
	w.sentSafeToClose = false
	w.sawRemoteSafeToClose = false
	w.upgraded = true
	w.upgradeMu.Unlock()

	if next == nil {
		if pc != nil {
			close(pc)
		}
		return false
	}
	if disEnc {
		w.disableEncryption()
	}
	old := w.rconn
	w.rconn = next
	if old != nil && old != next {
		sendBestEffortPlaintextDisconnect(old)
		_ = old.Close()
	}
	if prior != nil && prior != old && prior != next {
		_ = prior.Close()
	}
	if pc != nil {
		close(pc)
	}
	return true
}

func sendBestEffortPlaintextDisconnect(c net.Conn) {
	raw, err := proto.Marshal(newDisconnectionFrame(false, false))
	if err != nil {
		return
	}
	_ = c.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
	_ = protocol.WriteFrame(c, raw)
	_ = c.SetWriteDeadline(time.Time{})
}

func (w *wireConn) readFrame() ([]byte, error) {
	raw, err := protocol.ReadFrame(w.rconn)
	if err != nil {
		w.upgradeMu.Lock()
		hasPending := w.pendingConn != nil && w.sawRemoteSafeToClose
		w.upgradeMu.Unlock()
		if hasPending && w.completeReaderUpgrade() {
			return protocol.ReadFrame(w.rconn)
		}
	}
	return raw, err
}

func (w *wireConn) readOfflineFrame() (*connections.OfflineFrame, error) {
	for {
		raw, err := w.readFrame()
		if err != nil {
			return nil, err
		}
		w.encMu.RLock()
		enc := w.encrypted
		sess := w.ukeySess
		w.encMu.RUnlock()

		if enc && sess != nil {
			plain, err := sess.DecryptMessage(raw)
			if err != nil {
				return nil, err
			}
			raw = plain
		}
		var frame connections.OfflineFrame
		if err := proto.Unmarshal(raw, &frame); err != nil {
			return nil, fmt.Errorf("unmarshal OfflineFrame: %w", err)
		}

		// Promote reader synchronously on the reader goroutine once both sides finished
		// SAFE_TO_CLOSE_PRIOR_CHANNEL, and swallow the prior channel's teardown DISCONNECTION.
		ft := frame.GetV1().GetType()
		if ft == connections.V1Frame_BANDWIDTH_UPGRADE_NEGOTIATION {
			if ev := frame.GetV1().GetBandwidthUpgradeNegotiation().GetEventType(); ev == connections.BandwidthUpgradeNegotiationFrame_SAFE_TO_CLOSE_PRIOR_CHANNEL {
				w.markRemoteSafeToClose()
			}
		} else if ft == connections.V1Frame_DISCONNECTION {
			w.upgradeMu.Lock()
			inUpgrade := w.pendingConn != nil && (w.sawRemoteLastWrite || w.sawRemoteSafeToClose)
			w.upgradeMu.Unlock()
			if inUpgrade && w.completeReaderUpgrade() {
				continue
			}
		}
		return &frame, nil
	}
}

// NewPrefixedFrameConn wraps conn so Reads return an already-read framed payload
// ([4-byte BE length] + rawFrame) followed seamlessly by remaining bytes from conn.
func NewPrefixedFrameConn(conn net.Conn, rawFrame []byte) net.Conn {
	buf := make([]byte, 4+len(rawFrame))
	binary.BigEndian.PutUint32(buf[:4], uint32(len(rawFrame)))
	copy(buf[4:], rawFrame)
	return &prefixedNetConn{Conn: conn, prefix: buf}
}

type prefixedNetConn struct {
	net.Conn
	prefix []byte
}

func (p *prefixedNetConn) Read(b []byte) (int, error) {
	if len(p.prefix) > 0 {
		n := copy(b, p.prefix)
		p.prefix = p.prefix[n:]
		return n, nil
	}
	return p.Conn.Read(b)
}

func (w *wireConn) sendBytesPayload(payloadID int64, data []byte) error {
	if err := w.writeOfflineFrame(newPayloadTransferFrame(payloadID, connections.PayloadTransferFrame_PayloadHeader_BYTES, int64(len(data)), 0, 0, data)); err != nil {
		return err
	}
	return w.writeOfflineFrame(newPayloadTransferFrame(payloadID, connections.PayloadTransferFrame_PayloadHeader_BYTES, int64(len(data)), int64(len(data)), 1, nil))
}

func (w *wireConn) sendSharingFrame(frame *sharing.Frame) error {
	raw, err := proto.Marshal(frame)
	if err != nil {
		return err
	}
	return w.sendBytesPayload(randomInt64(), raw)
}

func (w *wireConn) sendKeepAlive(ack bool) error {
	if w.isWritePaused() {
		return nil
	}
	ver := connections.OfflineFrame_V1
	ft := connections.V1Frame_KEEP_ALIVE
	return w.writeOfflineFrame(&connections.OfflineFrame{
		Version: &ver,
		V1: &connections.V1Frame{
			Type: &ft,
			KeepAlive: &connections.KeepAliveFrame{
				Ack: &ack,
			},
		},
	})
}

func newDisconnectionFrame(requestSafe, ackSafe bool) *connections.OfflineFrame {
	ver := connections.OfflineFrame_V1
	ft := connections.V1Frame_DISCONNECTION
	return &connections.OfflineFrame{
		Version: &ver,
		V1: &connections.V1Frame{
			Type: &ft,
			Disconnection: &connections.DisconnectionFrame{
				RequestSafeToDisconnect: &requestSafe,
				AckSafeToDisconnect:     &ackSafe,
			},
		},
	}
}

func (w *wireConn) sendDisconnectionFrame(requestSafe, ackSafe bool) error {
	return w.writeOfflineFrame(newDisconnectionFrame(requestSafe, ackSafe))
}

func (w *wireConn) sendDisconnection() {
	_ = w.sendDisconnectionFrame(false, false)
	w.writeMu.Lock()
	wc := w.wconn
	w.writeMu.Unlock()
	if cw, ok := wc.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
	}
}

func (w *wireConn) startKeepAliveLoop() {
	go func() {
		ticker := time.NewTicker(keepAliveInterval)
		defer ticker.Stop()
		for {
			select {
			case <-w.closedCh:
				return
			case <-ticker.C:
				if err := w.sendKeepAlive(false); err != nil {
					return
				}
			}
		}
	}()
}

func (w *wireConn) close() {
	w.closedOnce.Do(func() {
		close(w.closedCh)
		w.upgradeMu.Lock()
		pend := w.pendingConn
		prior := w.priorConn
		pc := w.pauseCh
		w.pendingConn = nil
		w.priorConn = nil
		w.pauseCh = nil
		w.upgradeMu.Unlock()
		if pc != nil {
			close(pc)
		}
		if pend != nil {
			_ = pend.Close()
		}
		if prior != nil && prior != pend {
			_ = prior.Close()
		}
		if w.rconn != nil {
			_ = w.rconn.Close()
		}
		if w.wconn != nil && w.wconn != w.rconn {
			_ = w.wconn.Close()
		}
	})
}

func newConnectionResponseAcceptFrame() *connections.OfflineFrame {
	return newConnectionResponseAcceptWithOS(localOSType())
}

func newConnectionResponseAcceptWithOS(osType connections.OsInfo_OsType) *connections.OfflineFrame {
	ver := connections.OfflineFrame_V1
	ft := connections.V1Frame_CONNECTION_RESPONSE
	resp := connections.ConnectionResponseFrame_ACCEPT
	status := int32(0)
	return &connections.OfflineFrame{
		Version: &ver,
		V1: &connections.V1Frame{
			Type: &ft,
			ConnectionResponse: &connections.ConnectionResponseFrame{
				Response: &resp,
				Status:   &status,
				OsInfo: &connections.OsInfo{
					Type: &osType,
				},
			},
		},
	}
}

func newPayloadTransferFrame(id int64, ptype connections.PayloadTransferFrame_PayloadHeader_PayloadType, totalSize, offset int64, flags int32, body []byte) *connections.OfflineFrame {
	ver := connections.OfflineFrame_V1
	ft := connections.V1Frame_PAYLOAD_TRANSFER
	pktType := connections.PayloadTransferFrame_DATA
	sensitive := false
	return &connections.OfflineFrame{
		Version: &ver,
		V1: &connections.V1Frame{
			Type: &ft,
			PayloadTransfer: &connections.PayloadTransferFrame{
				PacketType: &pktType,
				PayloadHeader: &connections.PayloadTransferFrame_PayloadHeader{
					Id:          &id,
					Type:        &ptype,
					TotalSize:   &totalSize,
					IsSensitive: &sensitive,
				},
				PayloadChunk: &connections.PayloadTransferFrame_PayloadChunk{
					Offset: &offset,
					Flags:  &flags,
					Body:   body,
				},
			},
		},
	}
}

func newPairedKeyEncryptionFrame(qrSignature []byte) (*sharing.Frame, error) {
	secHash, err := randomBytes(6)
	if err != nil {
		return nil, err
	}
	signedData, err := randomBytes(72)
	if err != nil {
		return nil, err
	}
	ver := sharing.Frame_V1
	ft := sharing.V1Frame_PAIRED_KEY_ENCRYPTION
	pke := &sharing.PairedKeyEncryptionFrame{
		SecretIdHash: secHash,
		SignedData:   signedData,
	}
	if len(qrSignature) > 0 {
		pke.QrCodeHandshakeData = qrSignature
	}
	return &sharing.Frame{
		Version: &ver,
		V1: &sharing.V1Frame{
			Type:                &ft,
			PairedKeyEncryption: pke,
		},
	}, nil
}

func newPairedKeyResultUnableFrame() *sharing.Frame {
	ver := sharing.Frame_V1
	ft := sharing.V1Frame_PAIRED_KEY_RESULT
	status := sharing.PairedKeyResultFrame_UNABLE
	return &sharing.Frame{
		Version: &ver,
		V1: &sharing.V1Frame{
			Type: &ft,
			PairedKeyResult: &sharing.PairedKeyResultFrame{
				Status: &status,
			},
		},
	}
}

func newSharingResponseFrame(status sharing.ConnectionResponseFrame_Status) *sharing.Frame {
	ver := sharing.Frame_V1
	ft := sharing.V1Frame_RESPONSE
	return &sharing.Frame{
		Version: &ver,
		V1: &sharing.V1Frame{
			Type: &ft,
			ConnectionResponse: &sharing.ConnectionResponseFrame{
				Status: &status,
			},
		},
	}
}

func newSharingCancelFrame() *sharing.Frame {
	ver := sharing.Frame_V1
	ft := sharing.V1Frame_CANCEL
	return &sharing.Frame{
		Version: &ver,
		V1: &sharing.V1Frame{
			Type: &ft,
		},
	}
}

// SanitizeFilename strips directory traversal and OS-reserved filename characters.
func SanitizeFilename(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	base := filepath.Base(name)
	base = strings.TrimSpace(base)
	if base == "" || base == "." || base == ".." {
		return "unnamed_file"
	}
	var b strings.Builder
	b.Grow(len(base))
	for _, r := range base {
		switch {
		case r < 0x20 || r == 0x7f:
			b.WriteByte('_')
		case strings.ContainsRune(`<>:"/\|?*`, r):
			b.WriteByte('_')
		default:
			b.WriteRune(r)
		}
	}
	res := strings.TrimRight(b.String(), ". ")
	if res == "" || res == "." || res == ".." {
		return "unnamed_file"
	}
	return res
}

// UniqueDestPath picks a non-colliding file path in dir.
func UniqueDestPath(dir, filename string) string {
	return uniqueDestPathExcluding(dir, filename, nil)
}

func uniqueDestPathExcluding(dir, filename string, reserved map[string]struct{}) string {
	safe := SanitizeFilename(filename)
	isFree := func(p string) bool {
		if reserved != nil {
			if _, ok := reserved[p]; ok {
				return false
			}
		}
		_, err := os.Stat(p)
		return os.IsNotExist(err)
	}
	candidate := filepath.Join(dir, safe)
	if isFree(candidate) {
		if reserved != nil {
			reserved[candidate] = struct{}{}
		}
		return candidate
	}
	ext := filepath.Ext(safe)
	stem := strings.TrimSuffix(safe, ext)
	for i := 1; ; i++ {
		next := filepath.Join(dir, fmt.Sprintf("%s (%d)%s", stem, i, ext))
		if isFree(next) {
			if reserved != nil {
				reserved[next] = struct{}{}
			}
			return next
		}
	}
}

// DetectMimeType infers a MIME type from filename extension.
func DetectMimeType(filename string) string {
	ext := strings.ToLower(filepath.Ext(filename))
	if ext != "" {
		if m := mime.TypeByExtension(ext); m != "" {
			if semi := strings.IndexByte(m, ';'); semi >= 0 {
				m = strings.TrimSpace(m[:semi])
			}
			return m
		}
	}
	switch ext {
	case ".apk":
		return "application/vnd.android.package-archive"
	case ".mkv":
		return "video/x-matroska"
	case ".flac":
		return "audio/flac"
	case ".webp":
		return "image/webp"
	default:
		return "application/octet-stream"
	}
}

// DetectFileType maps MIME type / extension to Quick Share FileMetadata_Type.
func DetectFileType(filename, mimeType string) sharing.FileMetadata_Type {
	switch {
	case strings.HasPrefix(mimeType, "image/"):
		return sharing.FileMetadata_IMAGE
	case strings.HasPrefix(mimeType, "video/"):
		return sharing.FileMetadata_VIDEO
	case strings.HasPrefix(mimeType, "audio/"):
		return sharing.FileMetadata_AUDIO
	case strings.EqualFold(filepath.Ext(filename), ".apk"):
		return sharing.FileMetadata_ANDROID_APP
	case strings.HasPrefix(mimeType, "text/"), mimeType == "application/pdf":
		return sharing.FileMetadata_DOCUMENT
	default:
		return sharing.FileMetadata_UNKNOWN
	}
}
