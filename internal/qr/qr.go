package qr

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	rscqr "rsc.io/qr"
)

// PairingSession holds ephemeral QR-code pairing credentials for Quick Share sender mode.
type PairingSession struct {
	PrivateKey        *ecdsa.PrivateKey
	URL               string
	AdvertisingToken  []byte
	NameEncryptionKey []byte
}

// NewPairingSession generates an ephemeral P-256 keypair and Quick Share QR code URL.
func NewPairingSession() (*PairingSession, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate QR keypair: %w", err)
	}

	xBytes := make([]byte, 32)
	priv.PublicKey.X.FillBytes(xBytes)

	keyData := make([]byte, 0, 35)
	keyData = append(keyData, 0, 0, 2)
	keyData = append(keyData, xBytes...)

	advToken, err := hkdf.Key(sha256.New, keyData, nil, "advertisingContext", 16)
	if err != nil {
		return nil, fmt.Errorf("derive advertising token: %w", err)
	}
	encKey, err := hkdf.Key(sha256.New, keyData, nil, "encryptionKey", 16)
	if err != nil {
		return nil, fmt.Errorf("derive name encryption key: %w", err)
	}

	encoded := base64.RawURLEncoding.EncodeToString(keyData)
	return &PairingSession{
		PrivateKey:        priv,
		URL:               "https://quickshare.google/qrcode#key=" + encoded,
		AdvertisingToken:  advToken,
		NameEncryptionKey: encKey,
	}, nil
}

// SignAuthKey signs the 32-byte UKEY2 auth key in IEEE P1363 format (R || S, 64 bytes).
func (p *PairingSession) SignAuthKey(authKey []byte) ([]byte, error) {
	digest := sha256.Sum256(authKey)
	r, s, err := ecdsa.Sign(rand.Reader, p.PrivateKey, digest[:])
	if err != nil {
		return nil, err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return sig, nil
}

// MatchEndpoint checks whether an endpoint's QR TLV record matches this pairing session.
// If the remote device is hidden, it decrypts and returns its device name.
func (p *PairingSession) MatchEndpoint(qrData []byte, currentName string) (matched bool, decryptedName string) {
	if len(qrData) == 0 {
		return false, ""
	}
	if bytes.Equal(qrData, p.AdvertisingToken) {
		return true, currentName
	}
	// Hidden device: 12-byte IV + ciphertext + 16-byte GCM tag.
	if len(qrData) <= 28 {
		return false, ""
	}
	block, err := aes.NewCipher(p.NameEncryptionKey)
	if err != nil {
		return false, ""
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return false, ""
	}
	nonce := qrData[:12]
	ciphertext := qrData[12:]
	plain, err := gcm.Open(nil, nonce, ciphertext, p.AdvertisingToken)
	if err != nil {
		return false, ""
	}
	return true, string(plain)
}

// RenderTerminal renders the QR code using compact UTF-8 half-block characters.
func RenderTerminal(text string) (string, error) {
	code, err := rscqr.Encode(text, rscqr.L)
	if err != nil {
		return "", err
	}
	if code.Size <= 0 {
		return "", errors.New("empty QR code")
	}

	const quiet = 2
	total := code.Size + 2*quiet
	isBlack := func(x, y int) bool {
		qx, qy := x-quiet, y-quiet
		if qx < 0 || qy < 0 || qx >= code.Size || qy >= code.Size {
			return false
		}
		return code.Black(qx, qy)
	}

	var b strings.Builder
	for y := 0; y < total; y += 2 {
		for x := 0; x < total; x++ {
			top := isBlack(x, y)
			bottom := y+1 < total && isBlack(x, y+1)
			switch {
			case top && bottom:
				b.WriteRune('█')
			case top && !bottom:
				b.WriteRune('▀')
			case !top && bottom:
				b.WriteRune('▄')
			default:
				b.WriteRune(' ')
			}
		}
		b.WriteByte('\n')
	}
	return b.String(), nil
}
