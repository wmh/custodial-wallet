package signer

import (
	"context"
	"crypto/ed25519"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/glebarez/sqlite"
	"github.com/wmh/custodial-wallet/internal/base58"
	"github.com/wmh/custodial-wallet/internal/crypto"
	"github.com/wmh/custodial-wallet/internal/store"
	"gorm.io/gorm"
)

func newTestSigner(t *testing.T) *LocalSigner {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&store.WalletKey{}); err != nil {
		t.Fatal(err)
	}
	enc, err := crypto.NewAESGCM("00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff")
	if err != nil {
		t.Fatal(err)
	}
	return NewLocalSigner(db, enc)
}

// TestSignRecoversAddress is the core security property for EVM keys: the
// signature produced by Sign must recover to the address from CreateAccount.
func TestSignRecoversAddress(t *testing.T) {
	s := newTestSigner(t)
	ctx := context.Background()

	acct, err := s.CreateAccount(ctx, "evm")
	if err != nil {
		t.Fatal(err)
	}

	digest := ethcrypto.Keccak256([]byte("withdraw 1.5 ETH"))
	sig, err := s.Sign(ctx, acct.Address, digest)
	if err != nil {
		t.Fatal(err)
	}
	if len(sig) != 65 {
		t.Fatalf("expected 65-byte signature, got %d", len(sig))
	}

	pub, err := ethcrypto.SigToPub(digest, sig)
	if err != nil {
		t.Fatal(err)
	}
	recovered := ethcrypto.PubkeyToAddress(*pub)
	if recovered != common.HexToAddress(acct.Address) {
		t.Fatalf("recovered %s != account %s", recovered.Hex(), acct.Address)
	}
}

// TestSignEd25519Verifies is the equivalent property for Solana keys: the
// 64-byte signature over the raw message must verify against the base58 pubkey
// (the address) returned by CreateAccount.
func TestSignEd25519Verifies(t *testing.T) {
	s := newTestSigner(t)
	ctx := context.Background()

	acct, err := s.CreateAccount(ctx, "solana")
	if err != nil {
		t.Fatal(err)
	}

	msg := []byte("solana message bytes, not a 32-byte digest")
	sig, err := s.Sign(ctx, acct.Address, msg)
	if err != nil {
		t.Fatal(err)
	}
	if len(sig) != ed25519.SignatureSize {
		t.Fatalf("expected 64-byte signature, got %d", len(sig))
	}

	pub, err := base58.Decode(acct.Address)
	if err != nil {
		t.Fatal(err)
	}
	if !ed25519.Verify(ed25519.PublicKey(pub), msg, sig) {
		t.Fatal("signature did not verify against the account pubkey")
	}
}

func TestSignUnknownAddress(t *testing.T) {
	s := newTestSigner(t)
	_, err := s.Sign(context.Background(), "0xdeadbeef", ethcrypto.Keccak256([]byte("x")))
	if err == nil {
		t.Fatal("expected error for unknown address")
	}
}

func TestCreateAccountRejectsUnknownKind(t *testing.T) {
	s := newTestSigner(t)
	if _, err := s.CreateAccount(context.Background(), "btc"); err == nil {
		t.Fatal("expected error for unsupported chain kind")
	}
}
