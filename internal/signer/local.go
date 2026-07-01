// Package signer provides LocalSigner: an in-process implementation of
// port.Signer that generates keys (secp256k1 for EVM, ed25519 for Solana),
// stores them AES-GCM-encrypted in the shared DB, and signs payloads. It is the
// seam for a future remote signer (tss-lib MPC + KMS / enclave): the rest of
// the system only depends on port.Signer.
package signer

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"

	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/wmh/custodial-wallet/internal/base58"
	"github.com/wmh/custodial-wallet/internal/crypto"
	"github.com/wmh/custodial-wallet/internal/port"
	"github.com/wmh/custodial-wallet/internal/store"
	"gorm.io/gorm"
)

// Signature schemes recorded on each key, selecting how the signer signs.
const (
	SchemeSecp256k1 = "secp256k1" // EVM: signs a 32-byte digest, 65-byte [R||S||V]
	SchemeEd25519   = "ed25519"   // Solana: signs the full message, 64-byte sig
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

// CreateAccount generates a new key for the chain kind, stores it encrypted and
// returns the derived address and public key. "evm" yields a secp256k1 key
// (hex address); "solana" yields an ed25519 key (base58 address).
func (s *LocalSigner) CreateAccount(ctx context.Context, chainKind string) (port.SignerAccount, error) {
	switch chainKind {
	case "evm":
		return s.createSecp256k1(ctx)
	case "solana":
		return s.createEd25519(ctx)
	default:
		return port.SignerAccount{}, fmt.Errorf("unsupported chain kind %q", chainKind)
	}
}

func (s *LocalSigner) createSecp256k1(ctx context.Context) (port.SignerAccount, error) {
	priv, err := ethcrypto.GenerateKey()
	if err != nil {
		return port.SignerAccount{}, fmt.Errorf("generate key: %w", err)
	}
	address := ethcrypto.PubkeyToAddress(priv.PublicKey).Hex()
	pubHex := hex.EncodeToString(ethcrypto.FromECDSAPub(&priv.PublicKey))
	return s.store(ctx, address, pubHex, SchemeSecp256k1, ethcrypto.FromECDSA(priv))
}

func (s *LocalSigner) createEd25519(ctx context.Context) (port.SignerAccount, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return port.SignerAccount{}, fmt.Errorf("generate key: %w", err)
	}
	address := base58.Encode(pub)                             // Solana address = base58(pubkey)
	pubHex := hex.EncodeToString(pub)                         // 32-byte pubkey
	return s.store(ctx, address, pubHex, SchemeEd25519, priv) // priv = 64-byte seed||pub
}

// store encrypts the private key and persists the wallet key row.
func (s *LocalSigner) store(ctx context.Context, address, pubHex, scheme string, priv []byte) (port.SignerAccount, error) {
	cipherHex, nonceHex, err := s.enc.Encrypt(priv)
	if err != nil {
		return port.SignerAccount{}, fmt.Errorf("encrypt key: %w", err)
	}
	wk := store.WalletKey{
		Address:    address,
		PublicKey:  pubHex,
		Scheme:     scheme,
		EncType:    s.enc.EncType(),
		EncPrivKey: cipherHex,
		Nonce:      nonceHex,
	}
	if err := s.db.WithContext(ctx).Create(&wk).Error; err != nil {
		return port.SignerAccount{}, fmt.Errorf("store key: %w", err)
	}
	return port.SignerAccount{Address: address, PublicKey: pubHex}, nil
}

// Sign loads the key for address, decrypts it and signs payload using the key's
// recorded scheme: secp256k1 signs a 32-byte digest (65-byte [R||S||V]);
// ed25519 signs the full message bytes (64-byte signature).
func (s *LocalSigner) Sign(ctx context.Context, address string, payload []byte) ([]byte, error) {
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

	switch wk.Scheme {
	case SchemeEd25519:
		if len(privBytes) != ed25519.PrivateKeySize {
			return nil, fmt.Errorf("ed25519 key for %s has wrong size %d", address, len(privBytes))
		}
		return ed25519.Sign(ed25519.PrivateKey(privBytes), payload), nil
	case SchemeSecp256k1, "": // "" = legacy EVM rows created before Scheme existed
		if len(payload) != 32 {
			return nil, fmt.Errorf("secp256k1 payload must be 32 bytes, got %d", len(payload))
		}
		priv, err := ethcrypto.ToECDSA(privBytes)
		if err != nil {
			return nil, fmt.Errorf("parse key: %w", err)
		}
		return ethcrypto.Sign(payload, priv)
	default:
		return nil, fmt.Errorf("unknown signature scheme %q for %s", wk.Scheme, address)
	}
}
