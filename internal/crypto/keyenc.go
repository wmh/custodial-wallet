// Package crypto wraps private keys at rest with AES-256-GCM under a
// key-encryption-key (KEK). In production the KEK is held by AWS KMS / an
// enclave; here it comes from config so the service is self-contained. The
// KeyEncryptor interface is the seam to swap in a KMS-backed implementation.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
)

// EncTypeAESGCM is recorded alongside ciphertext so a future migration can tell
// how a key was wrapped.
const EncTypeAESGCM = "aesgcm-kek-v1"

// KeyEncryptor wraps/unwraps secret bytes.
type KeyEncryptor interface {
	EncType() string
	// Encrypt returns ciphertext-hex and nonce-hex.
	Encrypt(plaintext []byte) (cipherHex, nonceHex string, err error)
	Decrypt(cipherHex, nonceHex string) ([]byte, error)
}

// AESGCM is a KEK-based AES-256-GCM KeyEncryptor.
type AESGCM struct {
	gcm cipher.AEAD
}

// NewAESGCM builds an encryptor from a 32-byte KEK given as 64 hex chars.
func NewAESGCM(kekHex string) (*AESGCM, error) {
	key, err := hex.DecodeString(kekHex)
	if err != nil {
		return nil, fmt.Errorf("decode kek hex: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("kek must be 32 bytes (64 hex chars), got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &AESGCM{gcm: gcm}, nil
}

func (a *AESGCM) EncType() string { return EncTypeAESGCM }

func (a *AESGCM) Encrypt(plaintext []byte) (string, string, error) {
	nonce := make([]byte, a.gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", "", err
	}
	ct := a.gcm.Seal(nil, nonce, plaintext, nil)
	return hex.EncodeToString(ct), hex.EncodeToString(nonce), nil
}

func (a *AESGCM) Decrypt(cipherHex, nonceHex string) ([]byte, error) {
	ct, err := hex.DecodeString(cipherHex)
	if err != nil {
		return nil, fmt.Errorf("decode ciphertext: %w", err)
	}
	nonce, err := hex.DecodeString(nonceHex)
	if err != nil {
		return nil, fmt.Errorf("decode nonce: %w", err)
	}
	if len(nonce) != a.gcm.NonceSize() {
		return nil, errors.New("invalid nonce size")
	}
	return a.gcm.Open(nil, nonce, ct, nil)
}
