package withdraw

import (
	"context"
	"math/big"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/wmh/custodial-wallet/internal/chainreg"
	"github.com/wmh/custodial-wallet/internal/coins"
	"github.com/wmh/custodial-wallet/internal/domain"
	"github.com/wmh/custodial-wallet/internal/port"
	"github.com/wmh/custodial-wallet/internal/risk"
	"github.com/wmh/custodial-wallet/internal/store"
	"gorm.io/gorm"
)

// --- capturing fakes ---

type bumpUnsigned struct{}

func (bumpUnsigned) From() string           { return "0xFROM" }
func (bumpUnsigned) SigningPayload() []byte { return make([]byte, 32) }
func (bumpUnsigned) Signers() []string      { return []string{"0xFROM"} }
func (bumpUnsigned) Meta() port.TxMeta {
	return port.TxMeta{Nonce: 5, GasFeeCap: "125", GasTipCap: "12"}
}

type bumpChain struct{ lastReq port.TransferRequest }

func (c *bumpChain) Name() string { return "SEPOLIA" }
func (c *bumpChain) BuildTransfer(_ context.Context, r port.TransferRequest) (port.UnsignedTx, error) {
	c.lastReq = r
	return bumpUnsigned{}, nil
}
func (c *bumpChain) Broadcast(context.Context, port.UnsignedTx, map[string][]byte) (string, error) {
	return "0xnewhash", nil
}
func (c *bumpChain) LatestBlock(context.Context) (uint64, error) { return 200, nil }
func (c *bumpChain) ValidateAddress(string) bool                 { return true }
func (c *bumpChain) EstimateTransferFee(context.Context, port.TransferRequest) (*big.Int, error) {
	return big.NewInt(0), nil
}
func (c *bumpChain) BlockHeader(context.Context, uint64) (string, string, error) { return "", "", nil }
func (c *bumpChain) TxStatus(context.Context, string) (port.TxConfirmation, error) {
	return port.TxConfirmation{}, nil
}
func (c *bumpChain) ScanBlock(context.Context, uint64, []string) ([]port.Transfer, error) {
	return nil, nil
}
func (c *bumpChain) ScanTx(context.Context, string, []string) ([]port.Transfer, port.TxConfirmation, error) {
	return nil, port.TxConfirmation{}, nil
}
func (c *bumpChain) NativeBalance(context.Context, string) (*big.Int, error) {
	return big.NewInt(0), nil
}
func (c *bumpChain) TokenBalance(context.Context, string, string) (*big.Int, error) {
	return big.NewInt(0), nil
}

type bumpSigner struct{}

func (bumpSigner) CreateAccount(context.Context, string) (port.SignerAccount, error) {
	return port.SignerAccount{}, nil
}
func (bumpSigner) Sign(context.Context, string, []byte) ([]byte, error) {
	return make([]byte, 65), nil
}

// Bump rebuilds the tx with the SAME nonce and +25% fee floors, and updates the hash.
func TestBumpReplacesWithHigherFee(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&store.Coin{}, &store.Withdrawal{}, &store.Transaction{}); err != nil {
		t.Fatal(err)
	}
	db.Create(&store.Coin{Chain: "SEPOLIA", Symbol: "ETH", Decimals: 18, CanWithdraw: true})
	db.Create(&store.Withdrawal{AccountID: 1, ClientWithdrawID: "wd1", Chain: "SEPOLIA", Coin: "ETH",
		FromAddr: "0xFROM", ToAddr: "0xTO", Amount: "1000000000000000000", Status: domain.WithdrawSent, TxHash: "0xold"})
	db.Create(&store.Transaction{WithdrawalID: 1, Chain: "SEPOLIA", FromAddr: "0xFROM", Nonce: 5,
		GasFeeCap: "100", GasTipCap: "10", TxHash: "0xold", Status: domain.TxSent, BroadcastBlock: 100})

	chains := chainreg.NewStub(map[string]uint64{"SEPOLIA": 3})
	bc := &bumpChain{}
	chains.SetChain("SEPOLIA", bc)
	svc := NewService(db, chains, bumpSigner{}, risk.NewPassthrough(), coins.NewService(db))

	w, err := svc.Bump(context.Background(), 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	if bc.lastReq.Nonce == nil || *bc.lastReq.Nonce != 5 {
		t.Fatalf("rebuilt nonce = %v, want 5", bc.lastReq.Nonce)
	}
	if bc.lastReq.MinGasFeeCap == nil || bc.lastReq.MinGasFeeCap.String() != "125" {
		t.Fatalf("MinGasFeeCap = %v, want 125 (100*1.25)", bc.lastReq.MinGasFeeCap)
	}
	if bc.lastReq.MinGasTipCap == nil || bc.lastReq.MinGasTipCap.String() != "12" {
		t.Fatalf("MinGasTipCap = %v, want 12 (10*1.25)", bc.lastReq.MinGasTipCap)
	}
	if w.TxHash != "0xnewhash" {
		t.Fatalf("tx_hash = %s, want 0xnewhash", w.TxHash)
	}
	var tx store.Transaction
	db.First(&tx, "withdrawal_id = ?", 1)
	if tx.TxHash != "0xnewhash" || tx.BroadcastBlock != 200 {
		t.Fatalf("tx hash/block = %s/%d, want 0xnewhash/200", tx.TxHash, tx.BroadcastBlock)
	}
}
