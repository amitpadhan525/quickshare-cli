package ukey2

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"errors"
	"fmt"
	"math/big"
	"sync"

	"github.com/amitpadhan525/quickshare-cli/internal/pb/securegcm"
	"github.com/amitpadhan525/quickshare-cli/internal/pb/securemessage"
	"google.golang.org/protobuf/proto"
)

const NextProtocol = "AES_256_CBC-HMAC_SHA256"

// Session holds the negotiated UKEY2 encryption/MAC keys and sequence counters.
type Session struct {
	PinCode string
	AuthKey []byte

	sendMu      sync.Mutex
	recvMu      sync.Mutex
	encryptKey  []byte
	decryptKey  []byte
	sendHMACKey []byte
	recvHMACKey []byte
	sendSeq     int32
	recvSeq     int32
}

// HandshakeError represents a UKEY2 protocol failure, optionally carrying an alert to send.
type HandshakeError struct {
	AlertType securegcm.Ukey2Alert_AlertType
	Msg       string
}

func (e *HandshakeError) Error() string {
	return fmt.Sprintf("ukey2 (%s): %s", e.AlertType.String(), e.Msg)
}

// BuildAlert serializes a Ukey2Message alert frame.
func BuildAlert(alertType securegcm.Ukey2Alert_AlertType, detail string) ([]byte, error) {
	alert := &securegcm.Ukey2Alert{
		Type: &alertType,
	}
	if detail != "" {
		alert.ErrorMessage = &detail
	}
	data, err := proto.Marshal(alert)
	if err != nil {
		return nil, err
	}
	msgType := securegcm.Ukey2Message_ALERT
	msg := &securegcm.Ukey2Message{
		MessageType: &msgType,
		MessageData: data,
	}
	return proto.Marshal(msg)
}

// ClientHandshake drives the initiator side of UKEY2.
type ClientHandshake struct {
	priv            *ecdh.PrivateKey
	clientInitRaw   []byte
	clientFinishRaw []byte
}

// NewClientHandshake generates an ephemeral P-256 keypair and creates the UKEY2 ClientInit message.
func NewClientHandshake() (*ClientHandshake, []byte, error) {
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate P-256 key: %w", err)
	}
	genPub, err := encodeP256PublicKey(priv.PublicKey())
	if err != nil {
		return nil, nil, err
	}
	pubBytes, err := proto.Marshal(genPub)
	if err != nil {
		return nil, nil, err
	}

	finishBody, err := proto.Marshal(&securegcm.Ukey2ClientFinished{
		PublicKey: pubBytes,
	})
	if err != nil {
		return nil, nil, err
	}
	finishType := securegcm.Ukey2Message_CLIENT_FINISH
	clientFinishRaw, err := proto.Marshal(&securegcm.Ukey2Message{
		MessageType: &finishType,
		MessageData: finishBody,
	})
	if err != nil {
		return nil, nil, err
	}

	commit := sha512.Sum512(clientFinishRaw)
	rnd := make([]byte, 32)
	if _, err := rand.Read(rnd); err != nil {
		return nil, nil, fmt.Errorf("generate random nonce: %w", err)
	}

	version := int32(1)
	nextProto := NextProtocol
	cipherID := securegcm.Ukey2HandshakeCipher_P256_SHA512
	clientInitBody, err := proto.Marshal(&securegcm.Ukey2ClientInit{
		Version:      &version,
		Random:       rnd,
		NextProtocol: &nextProto,
		CipherCommitments: []*securegcm.Ukey2ClientInit_CipherCommitment{
			{
				HandshakeCipher: &cipherID,
				Commitment:      commit[:],
			},
		},
	})
	if err != nil {
		return nil, nil, err
	}
	initType := securegcm.Ukey2Message_CLIENT_INIT
	clientInitRaw, err := proto.Marshal(&securegcm.Ukey2Message{
		MessageType: &initType,
		MessageData: clientInitBody,
	})
	if err != nil {
		return nil, nil, err
	}

	return &ClientHandshake{
		priv:            priv,
		clientInitRaw:   clientInitRaw,
		clientFinishRaw: clientFinishRaw,
	}, clientInitRaw, nil
}

// HandleServerInit processes ServerInit, returns the serialized ClientFinish message and negotiated Session.
func (c *ClientHandshake) HandleServerInit(serverInitRaw []byte) ([]byte, *Session, error) {
	var msg securegcm.Ukey2Message
	if err := proto.Unmarshal(serverInitRaw, &msg); err != nil {
		return nil, nil, &HandshakeError{securegcm.Ukey2Alert_BAD_MESSAGE, err.Error()}
	}
	if msg.GetMessageType() == securegcm.Ukey2Message_ALERT {
		var alert securegcm.Ukey2Alert
		if err := proto.Unmarshal(msg.GetMessageData(), &alert); err == nil {
			return nil, nil, fmt.Errorf("peer ukey2 alert (%s): %s", alert.GetType().String(), alert.GetErrorMessage())
		}
		return nil, nil, errors.New("peer sent ukey2 alert")
	}
	if msg.GetMessageType() != securegcm.Ukey2Message_SERVER_INIT {
		return nil, nil, &HandshakeError{securegcm.Ukey2Alert_BAD_MESSAGE_TYPE, "expected SERVER_INIT"}
	}
	var serverInit securegcm.Ukey2ServerInit
	if err := proto.Unmarshal(msg.GetMessageData(), &serverInit); err != nil {
		return nil, nil, &HandshakeError{securegcm.Ukey2Alert_BAD_MESSAGE_DATA, err.Error()}
	}
	if serverInit.GetVersion() != 1 {
		return nil, nil, &HandshakeError{securegcm.Ukey2Alert_BAD_VERSION, "unsupported version"}
	}
	if len(serverInit.GetRandom()) != 32 {
		return nil, nil, &HandshakeError{securegcm.Ukey2Alert_BAD_RANDOM, "invalid random length"}
	}
	if serverInit.GetHandshakeCipher() != securegcm.Ukey2HandshakeCipher_P256_SHA512 {
		return nil, nil, &HandshakeError{securegcm.Ukey2Alert_BAD_HANDSHAKE_CIPHER, "unsupported cipher"}
	}

	var genPub securemessage.GenericPublicKey
	if err := proto.Unmarshal(serverInit.GetPublicKey(), &genPub); err != nil {
		return nil, nil, &HandshakeError{securegcm.Ukey2Alert_BAD_PUBLIC_KEY, err.Error()}
	}
	peerPub, err := decodeP256PublicKey(&genPub)
	if err != nil {
		return nil, nil, &HandshakeError{securegcm.Ukey2Alert_BAD_PUBLIC_KEY, err.Error()}
	}

	sess, err := deriveSession(c.priv, peerPub, c.clientInitRaw, serverInitRaw, false)
	if err != nil {
		return nil, nil, err
	}
	return c.clientFinishRaw, sess, nil
}

// ServerHandshake drives the responder side of UKEY2.
type ServerHandshake struct {
	priv          *ecdh.PrivateKey
	clientInitRaw []byte
	serverInitRaw []byte
	commitment    []byte
}

// NewServerHandshake creates a new responder handshake state.
func NewServerHandshake() *ServerHandshake {
	return &ServerHandshake{}
}

// HandleClientInit validates ClientInit and returns the serialized ServerInit message.
func (s *ServerHandshake) HandleClientInit(clientInitRaw []byte) ([]byte, error) {
	var msg securegcm.Ukey2Message
	if err := proto.Unmarshal(clientInitRaw, &msg); err != nil {
		return nil, &HandshakeError{securegcm.Ukey2Alert_BAD_MESSAGE, err.Error()}
	}
	if msg.GetMessageType() != securegcm.Ukey2Message_CLIENT_INIT {
		return nil, &HandshakeError{securegcm.Ukey2Alert_BAD_MESSAGE_TYPE, "expected CLIENT_INIT"}
	}
	var clientInit securegcm.Ukey2ClientInit
	if err := proto.Unmarshal(msg.GetMessageData(), &clientInit); err != nil {
		return nil, &HandshakeError{securegcm.Ukey2Alert_BAD_MESSAGE_DATA, err.Error()}
	}
	if clientInit.GetVersion() != 1 {
		return nil, &HandshakeError{securegcm.Ukey2Alert_BAD_VERSION, "unsupported version"}
	}
	if len(clientInit.GetRandom()) != 32 {
		return nil, &HandshakeError{securegcm.Ukey2Alert_BAD_RANDOM, "invalid random length"}
	}
	var commitment []byte
	for _, cc := range clientInit.GetCipherCommitments() {
		if cc.GetHandshakeCipher() == securegcm.Ukey2HandshakeCipher_P256_SHA512 {
			commitment = cc.GetCommitment()
			break
		}
	}
	if len(commitment) == 0 {
		return nil, &HandshakeError{securegcm.Ukey2Alert_BAD_HANDSHAKE_CIPHER, "missing P256_SHA512 commitment"}
	}
	if clientInit.GetNextProtocol() != NextProtocol {
		return nil, &HandshakeError{securegcm.Ukey2Alert_BAD_NEXT_PROTOCOL, "unsupported next protocol"}
	}

	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate P-256 key: %w", err)
	}
	genPub, err := encodeP256PublicKey(priv.PublicKey())
	if err != nil {
		return nil, err
	}
	pubBytes, err := proto.Marshal(genPub)
	if err != nil {
		return nil, err
	}

	rnd := make([]byte, 32)
	if _, err := rand.Read(rnd); err != nil {
		return nil, fmt.Errorf("generate random nonce: %w", err)
	}

	version := int32(1)
	cipherID := securegcm.Ukey2HandshakeCipher_P256_SHA512
	serverInitBody, err := proto.Marshal(&securegcm.Ukey2ServerInit{
		Version:         &version,
		Random:          rnd,
		HandshakeCipher: &cipherID,
		PublicKey:       pubBytes,
	})
	if err != nil {
		return nil, err
	}
	msgType := securegcm.Ukey2Message_SERVER_INIT
	serverInitRaw, err := proto.Marshal(&securegcm.Ukey2Message{
		MessageType: &msgType,
		MessageData: serverInitBody,
	})
	if err != nil {
		return nil, err
	}

	s.priv = priv
	s.clientInitRaw = append([]byte(nil), clientInitRaw...)
	s.serverInitRaw = serverInitRaw
	s.commitment = append([]byte(nil), commitment...)
	return serverInitRaw, nil
}

// HandleClientFinish verifies the commitment and completes key derivation.
func (s *ServerHandshake) HandleClientFinish(clientFinishRaw []byte) (*Session, error) {
	if s.priv == nil {
		return nil, errors.New("ukey2: HandleClientInit must be called before HandleClientFinish")
	}
	digest := sha512.Sum512(clientFinishRaw)
	if subtle.ConstantTimeCompare(digest[:], s.commitment) != 1 {
		return nil, &HandshakeError{securegcm.Ukey2Alert_BAD_MESSAGE_DATA, "client finish commitment mismatch"}
	}
	var msg securegcm.Ukey2Message
	if err := proto.Unmarshal(clientFinishRaw, &msg); err != nil {
		return nil, &HandshakeError{securegcm.Ukey2Alert_BAD_MESSAGE, err.Error()}
	}
	if msg.GetMessageType() != securegcm.Ukey2Message_CLIENT_FINISH {
		return nil, &HandshakeError{securegcm.Ukey2Alert_BAD_MESSAGE_TYPE, "expected CLIENT_FINISH"}
	}
	var finish securegcm.Ukey2ClientFinished
	if err := proto.Unmarshal(msg.GetMessageData(), &finish); err != nil {
		return nil, &HandshakeError{securegcm.Ukey2Alert_BAD_MESSAGE_DATA, err.Error()}
	}
	var genPub securemessage.GenericPublicKey
	if err := proto.Unmarshal(finish.GetPublicKey(), &genPub); err != nil {
		return nil, &HandshakeError{securegcm.Ukey2Alert_BAD_PUBLIC_KEY, err.Error()}
	}
	peerPub, err := decodeP256PublicKey(&genPub)
	if err != nil {
		return nil, &HandshakeError{securegcm.Ukey2Alert_BAD_PUBLIC_KEY, err.Error()}
	}

	return deriveSession(s.priv, peerPub, s.clientInitRaw, s.serverInitRaw, true)
}

func deriveSession(priv *ecdh.PrivateKey, peerPub *ecdh.PublicKey, clientInitRaw, serverInitRaw []byte, isServer bool) (*Session, error) {
	dhs, err := priv.ECDH(peerPub)
	if err != nil {
		return nil, fmt.Errorf("ecdh key agreement: %w", err)
	}
	derivedSecret := sha256.Sum256(dhs)

	ukeyInfo := make([]byte, 0, len(clientInitRaw)+len(serverInitRaw))
	ukeyInfo = append(ukeyInfo, clientInitRaw...)
	ukeyInfo = append(ukeyInfo, serverInitRaw...)

	authKey, err := hkdf.Key(sha256.New, derivedSecret[:], []byte("UKEY2 v1 auth"), string(ukeyInfo), 32)
	if err != nil {
		return nil, fmt.Errorf("derive auth key: %w", err)
	}
	nextSecret, err := hkdf.Key(sha256.New, derivedSecret[:], []byte("UKEY2 v1 next"), string(ukeyInfo), 32)
	if err != nil {
		return nil, fmt.Errorf("derive next secret: %w", err)
	}

	d2dSalt := sha256.Sum256([]byte("D2D"))
	d2dClientKey, err := hkdf.Key(sha256.New, nextSecret, d2dSalt[:], "client", 32)
	if err != nil {
		return nil, fmt.Errorf("derive d2d client key: %w", err)
	}
	d2dServerKey, err := hkdf.Key(sha256.New, nextSecret, d2dSalt[:], "server", 32)
	if err != nil {
		return nil, fmt.Errorf("derive d2d server key: %w", err)
	}

	smsgSalt := sha256.Sum256([]byte("SecureMessage"))
	clientEncKey, err := hkdf.Key(sha256.New, d2dClientKey, smsgSalt[:], "ENC:2", 32)
	if err != nil {
		return nil, err
	}
	clientHMACKey, err := hkdf.Key(sha256.New, d2dClientKey, smsgSalt[:], "SIG:1", 32)
	if err != nil {
		return nil, err
	}
	serverEncKey, err := hkdf.Key(sha256.New, d2dServerKey, smsgSalt[:], "ENC:2", 32)
	if err != nil {
		return nil, err
	}
	serverHMACKey, err := hkdf.Key(sha256.New, d2dServerKey, smsgSalt[:], "SIG:1", 32)
	if err != nil {
		return nil, err
	}

	sess := &Session{
		PinCode: PinFromAuthKey(authKey),
		AuthKey: authKey,
	}
	if isServer {
		sess.decryptKey = clientEncKey
		sess.recvHMACKey = clientHMACKey
		sess.encryptKey = serverEncKey
		sess.sendHMACKey = serverHMACKey
	} else {
		sess.decryptKey = serverEncKey
		sess.recvHMACKey = serverHMACKey
		sess.encryptKey = clientEncKey
		sess.sendHMACKey = clientHMACKey
	}
	return sess, nil
}

// PinFromAuthKey derives the 4-digit Quick Share PIN from the 32-byte UKEY2 auth string.
func PinFromAuthKey(key []byte) string {
	hash := 0
	multiplier := 1
	for _, b := range key {
		sb := int(int8(b))
		hash = (hash + sb*multiplier) % 9973
		multiplier = (multiplier * 31) % 9973
	}
	if hash < 0 {
		hash = -hash
	}
	return fmt.Sprintf("%04d", hash)
}

// EncryptMessage wraps a serialized OfflineFrame in a DeviceToDeviceMessage and SecureMessage.
func (s *Session) EncryptMessage(offlineFrameBytes []byte) ([]byte, error) {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()

	s.sendSeq++
	seq := s.sendSeq

	d2dRaw, err := proto.Marshal(&securegcm.DeviceToDeviceMessage{
		SequenceNumber: &seq,
		Message:        offlineFrameBytes,
	})
	if err != nil {
		return nil, err
	}

	iv := make([]byte, aes.BlockSize)
	if _, err := rand.Read(iv); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(s.encryptKey)
	if err != nil {
		return nil, err
	}
	padded := pkcs7Pad(d2dRaw, aes.BlockSize)
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, padded)

	gcmType := securegcm.Type_DEVICE_TO_DEVICE_MESSAGE
	gcmVer := int32(1)
	pubMeta, err := proto.Marshal(&securegcm.GcmMetadata{
		Type:    &gcmType,
		Version: &gcmVer,
	})
	if err != nil {
		return nil, err
	}

	encScheme := securemessage.EncScheme_AES_256_CBC
	sigScheme := securemessage.SigScheme_HMAC_SHA256
	hbRaw, err := proto.Marshal(&securemessage.HeaderAndBody{
		Header: &securemessage.Header{
			EncryptionScheme: &encScheme,
			SignatureScheme:  &sigScheme,
			Iv:               iv,
			PublicMetadata:   pubMeta,
		},
		Body: ciphertext,
	})
	if err != nil {
		return nil, err
	}

	mac := hmac.New(sha256.New, s.sendHMACKey)
	mac.Write(hbRaw)
	sig := mac.Sum(nil)

	return proto.Marshal(&securemessage.SecureMessage{
		HeaderAndBody: hbRaw,
		Signature:     sig,
	})
}

// DecryptMessage authenticates and decrypts a serialized SecureMessage, returning the inner OfflineFrame bytes.
func (s *Session) DecryptMessage(secureMsgBytes []byte) ([]byte, error) {
	var smsg securemessage.SecureMessage
	if err := proto.Unmarshal(secureMsgBytes, &smsg); err != nil {
		return nil, fmt.Errorf("unmarshal SecureMessage: %w", err)
	}
	if len(smsg.GetHeaderAndBody()) == 0 || len(smsg.GetSignature()) == 0 {
		return nil, errors.New("SecureMessage missing header_and_body or signature")
	}

	mac := hmac.New(sha256.New, s.recvHMACKey)
	mac.Write(smsg.GetHeaderAndBody())
	expectedSig := mac.Sum(nil)
	if !hmac.Equal(expectedSig, smsg.GetSignature()) {
		return nil, errors.New("SecureMessage HMAC verification failed")
	}

	var hb securemessage.HeaderAndBody
	if err := proto.Unmarshal(smsg.GetHeaderAndBody(), &hb); err != nil {
		return nil, fmt.Errorf("unmarshal HeaderAndBody: %w", err)
	}
	hdr := hb.GetHeader()
	if hdr == nil {
		return nil, errors.New("HeaderAndBody missing header")
	}
	if hdr.GetEncryptionScheme() != securemessage.EncScheme_AES_256_CBC ||
		hdr.GetSignatureScheme() != securemessage.SigScheme_HMAC_SHA256 {
		return nil, fmt.Errorf("unexpected SecureMessage schemes: enc=%v sig=%v", hdr.GetEncryptionScheme(), hdr.GetSignatureScheme())
	}
	iv := hdr.GetIv()
	body := hb.GetBody()
	if len(iv) != aes.BlockSize || len(body) == 0 || len(body)%aes.BlockSize != 0 {
		return nil, errors.New("invalid IV or ciphertext length")
	}

	block, err := aes.NewCipher(s.decryptKey)
	if err != nil {
		return nil, err
	}
	plaintext := make([]byte, len(body))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plaintext, body)
	unpadded, err := pkcs7Unpad(plaintext, aes.BlockSize)
	if err != nil {
		return nil, fmt.Errorf("pkcs7 unpad: %w", err)
	}

	var d2d securegcm.DeviceToDeviceMessage
	if err := proto.Unmarshal(unpadded, &d2d); err != nil {
		return nil, fmt.Errorf("unmarshal DeviceToDeviceMessage: %w", err)
	}

	s.recvMu.Lock()
	expectedSeq := s.recvSeq + 1
	if d2d.GetSequenceNumber() != expectedSeq {
		s.recvMu.Unlock()
		return nil, fmt.Errorf("unexpected sequence number: got %d, want %d", d2d.GetSequenceNumber(), expectedSeq)
	}
	s.recvSeq = expectedSeq
	s.recvMu.Unlock()
	return d2d.GetMessage(), nil
}

func encodeP256PublicKey(pub *ecdh.PublicKey) (*securemessage.GenericPublicKey, error) {
	raw := pub.Bytes()
	if len(raw) != 65 || raw[0] != 0x04 {
		return nil, fmt.Errorf("unexpected P-256 public key encoding (%d bytes)", len(raw))
	}
	keyType := securemessage.PublicKeyType_EC_P256
	return &securemessage.GenericPublicKey{
		Type: &keyType,
		EcP256PublicKey: &securemessage.EcP256PublicKey{
			X: toSignedBigEndian(raw[1:33]),
			Y: toSignedBigEndian(raw[33:65]),
		},
	}, nil
}

func decodeP256PublicKey(gen *securemessage.GenericPublicKey) (*ecdh.PublicKey, error) {
	if gen.GetType() != securemessage.PublicKeyType_EC_P256 || gen.GetEcP256PublicKey() == nil {
		return nil, errors.New("expected EC_P256 public key")
	}
	x, err := fromSignedBigEndian(gen.GetEcP256PublicKey().GetX(), 32)
	if err != nil {
		return nil, fmt.Errorf("invalid P-256 X: %w", err)
	}
	y, err := fromSignedBigEndian(gen.GetEcP256PublicKey().GetY(), 32)
	if err != nil {
		return nil, fmt.Errorf("invalid P-256 Y: %w", err)
	}
	uncompressed := make([]byte, 65)
	uncompressed[0] = 0x04
	copy(uncompressed[1:33], x)
	copy(uncompressed[33:65], y)
	return ecdh.P256().NewPublicKey(uncompressed)
}

// toSignedBigEndian encodes an unsigned big-endian integer as Java BigInteger two's-complement bytes.
func toSignedBigEndian(unsigned []byte) []byte {
	v := new(big.Int).SetBytes(unsigned)
	b := v.Bytes()
	if len(b) == 0 {
		return []byte{0}
	}
	if b[0]&0x80 != 0 {
		out := make([]byte, len(b)+1)
		copy(out[1:], b)
		return out
	}
	return b
}

func fromSignedBigEndian(signed []byte, size int) ([]byte, error) {
	if len(signed) == 0 {
		return nil, errors.New("empty coordinate")
	}
	trimmed := signed
	for len(trimmed) > size && trimmed[0] == 0x00 {
		trimmed = trimmed[1:]
	}
	if len(trimmed) > size {
		return nil, fmt.Errorf("coordinate length %d exceeds %d", len(trimmed), size)
	}
	out := make([]byte, size)
	copy(out[size-len(trimmed):], trimmed)
	return out, nil
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	pad := blockSize - (len(data) % blockSize)
	out := make([]byte, len(data)+pad)
	copy(out, data)
	copy(out[len(data):], bytes.Repeat([]byte{byte(pad)}, pad))
	return out
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("invalid padded data length")
	}
	pad := int(data[len(data)-1])
	if pad == 0 || pad > blockSize {
		return nil, errors.New("invalid padding byte")
	}
	for i := len(data) - pad; i < len(data); i++ {
		if data[i] != byte(pad) {
			return nil, errors.New("corrupt padding")
		}
	}
	return data[:len(data)-pad], nil
}
