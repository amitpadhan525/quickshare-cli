package qr

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"math/big"
	"strings"
	"testing"
)

func TestPairingSessionSignAndMatch(t *testing.T) {
	ps, err := NewPairingSession()
	if err != nil {
		t.Fatalf("NewPairingSession: %v", err)
	}
	if !strings.HasPrefix(ps.URL, "https://quickshare.google/qrcode#key=") {
		t.Fatalf("unexpected QR URL: %s", ps.URL)
	}

	// Verify IEEE P1363 signature (R || S) against SHA-256(authKey)
	authKey := []byte("0123456789abcdef0123456789abcdef")
	sig, err := ps.SignAuthKey(authKey)
	if err != nil {
		t.Fatalf("SignAuthKey: %v", err)
	}
	if len(sig) != 64 {
		t.Fatalf("signature len = %d, want 64", len(sig))
	}
	digest := sha256.Sum256(authKey)
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(&ps.PrivateKey.PublicKey, digest[:], r, s) {
		t.Fatalf("ECDSA signature verification failed")
	}

	// Visible endpoint match via advertising token
	if ok, name := ps.MatchEndpoint(ps.AdvertisingToken, "Pixel 9"); !ok || name != "Pixel 9" {
		t.Fatalf("expected visible match, got ok=%v name=%q", ok, name)
	}

	// Hidden endpoint match via AES-GCM encrypted device name
	block, err := aes.NewCipher(ps.NameEncryptionKey)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	sealed := gcm.Seal(nonce, nonce, []byte("Hidden Phone"), ps.AdvertisingToken)
	if ok, name := ps.MatchEndpoint(sealed, ""); !ok || name != "Hidden Phone" {
		t.Fatalf("expected hidden decrypt match, got ok=%v name=%q", ok, name)
	}

	// Terminal render sanity check
	art, err := RenderTerminal(ps.URL)
	if err != nil || len(art) == 0 {
		t.Fatalf("RenderTerminal failed: %v", err)
	}
}
