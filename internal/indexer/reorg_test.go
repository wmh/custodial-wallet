package indexer

import (
	"context"
	"math/big"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/wmh/custodial-wallet/internal/chainreg"
	"github.com/wmh/custodial-wallet/internal/coins"
	"github.com/wmh/custodial-wallet/internal/domain"
	"github.com/wmh/custodial-wallet/internal/port"
	"github.com/wmh/custodial-wallet/internal/store"
	"gorm.io/gorm"
)

// reorgChain is a configurable fake for reorg tests.
type reorgChain struct {
	txFound map[string]port.TxConfirmation // tx hash -> status (absent = not found)
	header  string                         // hash returned by BlockHeader
}

func (c *reorgChain) Name() string { return "SEPOLIA" }
func (c *reorgChain) TxStatus(_ context.Context, h string) (port.TxConfirmation, error) {
	if st, ok := c.txFound[h]; ok {
		return st, nil
	}
	return port.TxConfirmation{Found: false}, nil
}
func (c *reorgChain) BlockHeader(_ context.Context, _ uint64) (string, string, error) {
	return c.header, "", nil
}
func (c *reorgChain) LatestBlock(context.Context) (uint64, error) { return 0, nil }
func (c *reorgChain) BuildTransfer(context.Context, port.TransferRequest) (port.UnsignedTx, error) {
	return nil, nil
}
func (c *reorgChain) EstimateTransferFee(context.Context, port.TransferRequest) (*big.Int, error) {
	return big.NewInt(0), nil
}
func (c *reorgChain) Broadcast(context.Context, port.UnsignedTx, map[string][]byte) (string, error) {
	return "", nil
}
func (c *reorgChain) ScanBlock(context.Context, uint64, []string) ([]port.Transfer, error) {
	return nil, nil
}
func (c *reorgChain) ScanTx(context.Context, string, []string) ([]port.Transfer, port.TxConfirmation, error) {
	return nil, port.TxConfirmation{}, nil
}
func (c *reorgChain) ValidateAddress(string) bool { return true }
func (c *reorgChain) NativeBalance(context.Context, string) (*big.Int, error) {
	return big.NewInt(0), nil
}
func (c *reorgChain) TokenBalance(context.Context, string, string) (*big.Int, error) {
	return big.NewInt(0), nil
}

func newReorgSvc(t *testing.T) (*Service, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&store.Deposit{}, &store.Balance{}, &store.ScanCursor{}, &store.LedgerEntry{}); err != nil {
		t.Fatal(err)
	}
	chains := chainreg.NewStub(map[string]uint64{"SEPOLIA": 3})
	return &Service{db: db, chains: chains, coins: coins.NewService(db), notifier: port.NopNotifier{}}, db
}

// A confirmed deposit whose tx is dropped by a reorg is reversed: balance
// debited, deposit marked failed, deposit_reorg ledger entry written.
func TestReverseDroppedDeposit(t *testing.T) {
	s, db := newReorgSvc(t)
	db.Create(&store.Balance{Address: "0xUSER", Chain: "SEPOLIA", Coin: "ETH", Amount: "1000000000000000000"})
	db.Create(&store.Deposit{AccountID: 1, Chain: "SEPOLIA", Coin: "ETH", BlockNumber: 98, TxHash: "0xgone",
		ToAddr: "0xUSER", Amount: "1000000000000000000", Status: domain.DepositConfirmed})

	chain := &reorgChain{txFound: map[string]port.TxConfirmation{}} // 0xgone not found
	s.reverseDroppedDeposits(context.Background(), chain, "SEPOLIA", 100)

	var b store.Balance
	db.Where("address = ? AND coin = ?", "0xUSER", "ETH").First(&b)
	if b.Amount != "0" {
		t.Fatalf("balance = %s, want 0 (reversed)", b.Amount)
	}
	var d store.Deposit
	db.Where("tx_hash = ?", "0xgone").First(&d)
	if d.Status != domain.DepositFailed {
		t.Fatalf("status = %s, want failed", d.Status)
	}
	var n int64
	db.Model(&store.LedgerEntry{}).Where("reason = ?", "deposit_reorg").Count(&n)
	if n != 1 {
		t.Fatalf("deposit_reorg entries = %d, want 1", n)
	}
}

// A deposit whose tx merely moved to another block is kept, with its block updated.
func TestMovedDepositUpdatesBlock(t *testing.T) {
	s, db := newReorgSvc(t)
	db.Create(&store.Balance{Address: "0xUSER", Chain: "SEPOLIA", Coin: "ETH", Amount: "1000000000000000000"})
	db.Create(&store.Deposit{AccountID: 1, Chain: "SEPOLIA", Coin: "ETH", BlockNumber: 98, TxHash: "0xmoved",
		ToAddr: "0xUSER", Amount: "1000000000000000000", Status: domain.DepositConfirmed})

	chain := &reorgChain{txFound: map[string]port.TxConfirmation{
		"0xmoved": {Found: true, Success: true, BlockNumber: 99},
	}}
	s.reverseDroppedDeposits(context.Background(), chain, "SEPOLIA", 100)

	var d store.Deposit
	db.Where("tx_hash = ?", "0xmoved").First(&d)
	if d.Status != domain.DepositConfirmed || d.BlockNumber != 99 {
		t.Fatalf("status=%s block=%d, want confirmed/99", d.Status, d.BlockNumber)
	}
	var b store.Balance
	db.Where("address = ? AND coin = ?", "0xUSER", "ETH").First(&b)
	if b.Amount != "1000000000000000000" {
		t.Fatalf("balance changed to %s, want unchanged", b.Amount)
	}
}

// handleReorg rolls the cursor back by reorg_depth and re-anchors its hash.
func TestHandleReorgRollsBack(t *testing.T) {
	s, db := newReorgSvc(t)
	db.Create(&store.ScanCursor{Chain: "SEPOLIA", LastScannedBlock: 100, LastBlockHash: "0xold"})

	chain := &reorgChain{header: "0xcanonical94"}
	if err := s.handleReorg(context.Background(), chain, "SEPOLIA", 100); err != nil {
		t.Fatal(err)
	}
	var cur store.ScanCursor
	db.First(&cur, "chain = ?", "SEPOLIA")
	if cur.LastScannedBlock != 94 || cur.LastBlockHash != "0xcanonical94" { // 100 - default depth 6
		t.Fatalf("cursor = %d/%s, want 94/0xcanonical94", cur.LastScannedBlock, cur.LastBlockHash)
	}
}
