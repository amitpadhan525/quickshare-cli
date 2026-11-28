package ukey2

import (
	"bytes"
	"testing"
)

func TestHandshakeAndMessaging(t *testing.T) {
	clientHS, clientInit, err := NewClientHandshake()
	if err != nil {
		t.Fatalf("NewClientHandshake: %v", err)
	}

	serverHS := NewServerHandshake()
	serverInit, err := serverHS.HandleClientInit(clientInit)
	if err != nil {
		t.Fatalf("HandleClientInit: %v", err)
	}

	clientFinish, clientSess, err := clientHS.HandleServerInit(serverInit)
	if err != nil {
		t.Fatalf("HandleServerInit: %v", err)
	}

	serverSess, err := serverHS.HandleClientFinish(clientFinish)
	if err != nil {
		t.Fatalf("HandleClientFinish: %v", err)
	}

	if clientSess.PinCode != serverSess.PinCode {
		t.Fatalf("PIN mismatch: client=%s server=%s", clientSess.PinCode, serverSess.PinCode)
	}
	if !bytes.Equal(clientSess.AuthKey, serverSess.AuthKey) {
		t.Fatalf("AuthKey mismatch")
	}

	// Client -> Server encrypted message
	msg1 := []byte("hello from android/win11 client")
	enc1, err := clientSess.EncryptMessage(msg1)
	if err != nil {
		t.Fatalf("client EncryptMessage: %v", err)
	}
	dec1, err := serverSess.DecryptMessage(enc1)
	if err != nil {
		t.Fatalf("server DecryptMessage: %v", err)
	}
	if !bytes.Equal(dec1, msg1) {
		t.Fatalf("got %q, want %q", dec1, msg1)
	}

	// Server -> Client encrypted message
	msg2 := []byte("hello from quickshare-cli server")
	enc2, err := serverSess.EncryptMessage(msg2)
	if err != nil {
		t.Fatalf("server EncryptMessage: %v", err)
	}
	dec2, err := clientSess.DecryptMessage(enc2)
	if err != nil {
		t.Fatalf("client DecryptMessage: %v", err)
	}
	if !bytes.Equal(dec2, msg2) {
		t.Fatalf("got %q, want %q", dec2, msg2)
	}

	// Tampering detection
	enc3, err := clientSess.EncryptMessage([]byte("tamper test"))
	if err != nil {
		t.Fatalf("client EncryptMessage: %v", err)
	}
	enc3[len(enc3)-1] ^= 0xff
	if _, err := serverSess.DecryptMessage(enc3); err == nil {
		t.Fatalf("expected HMAC error on tampered message")
	}
}

func TestServerRejectsTamperedCommitment(t *testing.T) {
	clientHS, clientInit, err := NewClientHandshake()
	if err != nil {
		t.Fatalf("NewClientHandshake: %v", err)
	}
	serverHS := NewServerHandshake()
	serverInit, err := serverHS.HandleClientInit(clientInit)
	if err != nil {
		t.Fatalf("HandleClientInit: %v", err)
	}
	clientFinish, _, err := clientHS.HandleServerInit(serverInit)
	if err != nil {
		t.Fatalf("HandleServerInit: %v", err)
	}
	tampered := append([]byte(nil), clientFinish...)
	tampered[len(tampered)-2] ^= 0x01
	if _, err := serverHS.HandleClientFinish(tampered); err == nil {
		t.Fatalf("expected commitment mismatch error")
	}
}
