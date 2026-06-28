package crypto

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"testing"
)

func TestAESGCMRoundTrip(t *testing.T) {
	kek := make([]byte, 32)
	if _, err := rand.Read(kek); err != nil {
		t.Fatal(err)
	}
	enc, err := NewAESGCM(hex.EncodeToString(kek))
	if err != nil {
		t.Fatal(err)
	}

	plaintext := []byte("a 32-byte secp256k1 private key!")
	cipherHex, nonceHex, err := enc.Encrypt(plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if cipherHex == hex.EncodeToString(plaintext) {
		t.Fatal("ciphertext equals plaintext")
	}
	got, err := enc.Decrypt(cipherHex, nonceHex)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, plaintext) {
		t.Fatalf("round-trip mismatch: got %q want %q", got, plaintext)
	}
}

func TestAESGCMWrongKEKFails(t *testing.T) {
	enc1, _ := NewAESGCM("00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff")
	enc2, _ := NewAESGCM("ffeeddccbbaa99887766554433221100ffeeddccbbaa99887766554433221100")
	c, n, err := enc1.Encrypt([]byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enc2.Decrypt(c, n); err == nil {
		t.Fatal("expected decryption with wrong KEK to fail")
	}
}

func TestNewAESGCMRejectsBadKEK(t *testing.T) {
	if _, err := NewAESGCM("abcd"); err == nil {
		t.Fatal("expected error for short KEK")
	}
}
