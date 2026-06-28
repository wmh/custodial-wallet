package signer

import (
	"context"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	ethcrypto "github.com/ethereum/go-ethereum/crypto"
	"github.com/glebarez/sqlite"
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

// TestSignDigestRecoversAddress is the core security property: the signature
// produced by SignDigest must recover to the address returned by CreateAccount.
func TestSignDigestRecoversAddress(t *testing.T) {
	s := newTestSigner(t)
	ctx := context.Background()

	acct, err := s.CreateAccount(ctx, "evm")
	if err != nil {
		t.Fatal(err)
	}

	digest := ethcrypto.Keccak256([]byte("withdraw 1.5 ETH"))
	sig, err := s.SignDigest(ctx, acct.Address, digest)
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

func TestSignDigestUnknownAddress(t *testing.T) {
	s := newTestSigner(t)
	_, err := s.SignDigest(context.Background(), "0xdeadbeef", ethcrypto.Keccak256([]byte("x")))
	if err == nil {
		t.Fatal("expected error for unknown address")
	}
}

func TestCreateAccountRejectsNonEVM(t *testing.T) {
	s := newTestSigner(t)
	if _, err := s.CreateAccount(context.Background(), "btc"); err == nil {
		t.Fatal("expected error for unsupported chain kind")
	}
}
