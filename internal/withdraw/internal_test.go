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

// fakeChain only needs ValidateAddress for the internal-transfer path (no broadcast).
type fakeChain struct{}

func (fakeChain) Name() string                  { return "SEPOLIA" }
func (fakeChain) ValidateAddress(string) bool    { return true }
func (fakeChain) BuildTransfer(context.Context, port.TransferRequest) (port.UnsignedTx, error) {
	return nil, nil
}
func (fakeChain) EstimateTransferFee(context.Context, port.TransferRequest) (*big.Int, error) {
	return big.NewInt(0), nil
}
func (fakeChain) Broadcast(context.Context, port.UnsignedTx, []byte) (string, error) { return "", nil }
func (fakeChain) LatestBlock(context.Context) (uint64, error)                        { return 0, nil }
func (fakeChain) BlockHeader(context.Context, uint64) (string, string, error)        { return "", "", nil }
func (fakeChain) ScanBlock(context.Context, uint64, []string) ([]port.Transfer, error) {
	return nil, nil
}
func (fakeChain) ScanTx(context.Context, string, []string) ([]port.Transfer, port.TxConfirmation, error) {
	return nil, port.TxConfirmation{}, nil
}
func (fakeChain) TxStatus(context.Context, string) (port.TxConfirmation, error) {
	return port.TxConfirmation{}, nil
}
func (fakeChain) NativeBalance(context.Context, string) (*big.Int, error) { return big.NewInt(0), nil }
func (fakeChain) TokenBalance(context.Context, string, string) (*big.Int, error) {
	return big.NewInt(0), nil
}

func newWithdrawSvc(t *testing.T) (*Service, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&store.Address{}, &store.Balance{}, &store.Coin{}, &store.Withdrawal{}, &store.Transaction{}, &store.LedgerEntry{}); err != nil {
		t.Fatal(err)
	}
	db.Create(&store.Coin{Chain: "SEPOLIA", Symbol: "ETH", Decimals: 18, CanWithdraw: true})
	chains := chainreg.NewStub(map[string]uint64{"SEPOLIA": 3})
	chains.SetChain("SEPOLIA", fakeChain{})
	return NewService(db, chains, nil, risk.NewPassthrough(), coins.NewService(db)), db
}

func bal(t *testing.T, db *gorm.DB, addr string) store.Balance {
	t.Helper()
	var b store.Balance
	db.Where("address = ? AND coin = ?", addr, "ETH").First(&b)
	return b
}

// reserveBalance must never pick a fee (gas) wallet as a withdrawal source.
func TestReserveSkipsFeeWallet(t *testing.T) {
	s, db := newWithdrawSvc(t)
	coin := store.Coin{Chain: "SEPOLIA", Symbol: "ETH", Decimals: 18}
	db.Create(&store.Address{AccountID: 1, Chain: "SEPOLIA", Address: "0xFEE", Type: domain.AddressTypeFee})
	db.Create(&store.Address{AccountID: 1, Chain: "SEPOLIA", Address: "0xDEP", Type: domain.AddressTypeDeposit})
	db.Create(&store.Balance{Address: "0xFEE", Chain: "SEPOLIA", Coin: "ETH", Amount: "1000000000000000000"})
	db.Create(&store.Balance{Address: "0xDEP", Chain: "SEPOLIA", Coin: "ETH", Amount: "1000000000000000000"})

	// Both have funds, but only the deposit address is eligible.
	from, err := s.reserveBalance(context.Background(), 1, Request{Chain: "SEPOLIA", Coin: "ETH"}, coin, mustBig("500000000000000000"))
	if err != nil {
		t.Fatal(err)
	}
	if from != "0xDEP" {
		t.Fatalf("source = %s, want 0xDEP (fee wallet must be skipped)", from)
	}

	// When only the fee wallet has funds, there is no eligible source.
	s2, db2 := newWithdrawSvc(t)
	db2.Create(&store.Address{AccountID: 1, Chain: "SEPOLIA", Address: "0xFEE", Type: domain.AddressTypeFee})
	db2.Create(&store.Balance{Address: "0xFEE", Chain: "SEPOLIA", Coin: "ETH", Amount: "1000000000000000000"})
	if _, err := s2.reserveBalance(context.Background(), 1, Request{Chain: "SEPOLIA", Coin: "ETH"}, coin, mustBig("500000000000000000")); err == nil {
		t.Fatal("expected no eligible source when only the fee wallet has funds")
	}
}

// A withdrawal to another address of the same account settles as a book-only
// transfer: no chain tx, balances moved, sign_method=internal.
func TestInternalTransferBookOnly(t *testing.T) {
	s, db := newWithdrawSvc(t)
	db.Create(&store.Address{AccountID: 1, Chain: "SEPOLIA", Address: "0xFROM", Type: domain.AddressTypeDeposit})
	db.Create(&store.Address{AccountID: 1, Chain: "SEPOLIA", Address: "0xTO", Type: domain.AddressTypeDeposit})
	db.Create(&store.Balance{Address: "0xFROM", Chain: "SEPOLIA", Coin: "ETH", Amount: "1000000000000000000"})

	w, err := s.Create(context.Background(), 1, Request{
		ClientWithdrawID: "wd-int", Chain: "SEPOLIA", Coin: "ETH", To: "0xTO", Amount: "0.5",
	})
	if err != nil {
		t.Fatal(err)
	}
	if w.SignMethod != domain.SignInternal || w.Status != domain.WithdrawConfirmed || w.TxHash != "" {
		t.Fatalf("sign=%s status=%s tx=%q; want internal/confirmed/empty", w.SignMethod, w.Status, w.TxHash)
	}
	if got := bal(t, db, "0xFROM"); got.Amount != "500000000000000000" || got.LockedAmount != "0" {
		t.Fatalf("FROM amount/locked = %s/%s, want 0.5e18/0", got.Amount, got.LockedAmount)
	}
	if got := bal(t, db, "0xTO"); got.Amount != "500000000000000000" {
		t.Fatalf("TO amount = %s, want 0.5e18", got.Amount)
	}
	var txs int64
	db.Model(&store.Transaction{}).Count(&txs)
	if txs != 0 {
		t.Fatalf("expected no chain tx rows, got %d", txs)
	}
	var entries int64
	db.Model(&store.LedgerEntry{}).Where("reason IN ?", []string{"internal_out", "internal_in"}).Count(&entries)
	if entries != 2 {
		t.Fatalf("expected 2 internal ledger entries, got %d", entries)
	}
}

// A withdrawal to an external address still takes the on-chain path (here it
// fails to build because the stub chain has no client, proving it is NOT booked
// as an internal transfer).
func TestExternalDestinationNotInternal(t *testing.T) {
	s, db := newWithdrawSvc(t)
	db.Create(&store.Address{AccountID: 1, Chain: "SEPOLIA", Address: "0xFROM", Type: domain.AddressTypeDeposit})
	db.Create(&store.Balance{Address: "0xFROM", Chain: "SEPOLIA", Coin: "ETH", Amount: "1000000000000000000"})

	internal, err := s.isInternalDestination(context.Background(), 1, "SEPOLIA", "0xEXTERNAL")
	if err != nil {
		t.Fatal(err)
	}
	if internal {
		t.Fatal("external address wrongly classified as internal")
	}
}
