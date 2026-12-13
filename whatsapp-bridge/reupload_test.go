package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"testing"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/util/cbcutil"
	"go.mau.fi/whatsmeow/util/hkdfutil"
)

func encryptForTest(t *testing.T, plain, key []byte, mt whatsmeow.MediaType) []byte {
	ex := hkdfutil.SHA256(key, nil, []byte(mt), 112)
	iv, ck, mk := ex[:16], ex[16:48], ex[48:80]
	ct, err := cbcutil.Encrypt(ck, iv, plain)
	if err != nil {
		t.Fatal(err)
	}
	h := hmac.New(sha256.New, mk)
	h.Write(iv)
	h.Write(ct)
	return append(ct, h.Sum(nil)[:10]...)
}

func TestDecryptVerifiedMedia(t *testing.T) {
	key := make([]byte, 32)
	rand.Read(key)
	plain := []byte("%PDF-1.4 quotation for 20 staff")
	sum := sha256.Sum256(plain)
	data := encryptForTest(t, plain, key, whatsmeow.MediaDocument)

	got, err := decryptVerifiedMedia(data, key, sum[:], whatsmeow.MediaDocument)
	if err != nil || string(got) != string(plain) {
		t.Fatalf("good file refused: %v", err)
	}
	other := make([]byte, 32)
	rand.Read(other)
	if _, err := decryptVerifiedMedia(data, other, sum[:], whatsmeow.MediaDocument); err == nil {
		t.Fatal("file accepted with the wrong media key")
	}
	wrong := sha256.Sum256([]byte("another file"))
	if _, err := decryptVerifiedMedia(data, key, wrong[:], whatsmeow.MediaDocument); err == nil {
		t.Fatal("file accepted with a different plaintext hash")
	}
	tampered := append([]byte{}, data...)
	tampered[0] ^= 1
	if _, err := decryptVerifiedMedia(tampered, key, sum[:], whatsmeow.MediaDocument); err == nil {
		t.Fatal("tampered file accepted")
	}
}
