// Package signer provides LocalSigner: an in-process implementation of
// port.Signer that generates secp256k1 keys, stores them AES-GCM-encrypted in
// the shared DB, and signs digests. It is the seam for a future remote signer
// (tss-lib MPC + KMS / enclave): the rest of the system only depends on
// port.Signer.
package signer

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"

	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/wmh/custodial-wallet/internal/crypto"
	"github.com/wmh/custodial-wallet/internal/port"
	"github.com/wmh/custodial-wallet/internal/store"
	"gorm.io/gorm"
)

// LocalSigner implements port.Signer using local key generation + DB storage.
type LocalSigner struct {
	db  *gorm.DB
	enc crypto.KeyEncryptor
}

func NewLocalSigner(db *gorm.DB, enc crypto.KeyEncryptor) *LocalSigner {
	return &LocalSigner{db: db, enc: enc}
}

var _ port.Signer = (*LocalSigner)(nil)

// CreateAccount generates a new secp256k1 key, stores it encrypted and returns
// the derived EVM address. chainKind currently must be "evm".
func (s *LocalSigner) CreateAccount(ctx context.Context, chainKind string) (port.SignerAccount, error) {
	if chainKind != "evm" {
		return port.SignerAccount{}, fmt.Errorf("unsupported chain kind %q", chainKind)
	}
	priv, err := ethcrypto.GenerateKey()
	if err != nil {
		return port.SignerAccount{}, fmt.Errorf("generate key: %w", err)
	}
	address := ethcrypto.PubkeyToAddress(priv.PublicKey).Hex()
	pubHex := hex.EncodeToString(ethcrypto.FromECDSAPub(&priv.PublicKey))

	cipherHex, nonceHex, err := s.enc.Encrypt(ethcrypto.FromECDSA(priv))
	if err != nil {
		return port.SignerAccount{}, fmt.Errorf("encrypt key: %w", err)
	}

	wk := store.WalletKey{
		Address:    address,
		PublicKey:  pubHex,
		EncType:    s.enc.EncType(),
		EncPrivKey: cipherHex,
		Nonce:      nonceHex,
	}
	if err := s.db.WithContext(ctx).Create(&wk).Error; err != nil {
		return port.SignerAccount{}, fmt.Errorf("store key: %w", err)
	}
	return port.SignerAccount{Address: address, PublicKey: pubHex}, nil
}

// SignDigest loads the key for address, decrypts it and signs the 32-byte
// digest, returning a 65-byte [R||S||V] recoverable signature.
func (s *LocalSigner) SignDigest(ctx context.Context, address string, digest []byte) ([]byte, error) {
	if len(digest) != 32 {
		return nil, fmt.Errorf("digest must be 32 bytes, got %d", len(digest))
	}
	var wk store.WalletKey
	err := s.db.WithContext(ctx).Where("address = ?", address).First(&wk).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, fmt.Errorf("no key for address %s", address)
	}
	if err != nil {
		return nil, err
	}
	privBytes, err := s.enc.Decrypt(wk.EncPrivKey, wk.Nonce)
	if err != nil {
		return nil, fmt.Errorf("decrypt key: %w", err)
	}
	priv, err := ethcrypto.ToECDSA(privBytes)
	if err != nil {
		return nil, fmt.Errorf("parse key: %w", err)
	}
	return ethcrypto.Sign(digest, priv)
}
