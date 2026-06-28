package indexer

import (
	"context"
	"math/big"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/wmh/custodial-wallet/internal/coins"
	"github.com/wmh/custodial-wallet/internal/domain"
	"github.com/wmh/custodial-wallet/internal/port"
	"github.com/wmh/custodial-wallet/internal/store"
	"gorm.io/gorm"
)

func newSettleSvc(t *testing.T) (*Service, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&store.Balance{}, &store.Withdrawal{}, &store.Transaction{}, &store.Coin{}, &store.LedgerEntry{}); err != nil {
		t.Fatal(err)
	}
	db.Create(&store.Coin{Chain: "SEPOLIA", Symbol: "ETH", ContractAddress: "", Decimals: 18})
	db.Create(&store.Coin{Chain: "SEPOLIA", Symbol: "USDC", ContractAddress: "0xUSDC", Decimals: 6})
	return &Service{db: db, coins: coins.NewService(db), notifier: port.NopNotifier{}}, db
}

func bal(t *testing.T, db *gorm.DB, addr, coin string) store.Balance {
	t.Helper()
	var b store.Balance
	if err := db.Where("address = ? AND coin = ?", addr, coin).First(&b).Error; err != nil {
		t.Fatalf("balance %s/%s: %v", addr, coin, err)
	}
	return b
}

// seedWithdrawal inserts a withdrawal in the given status plus its backing
// transaction with the given already-recorded fee.
func seedWithdrawal(db *gorm.DB, coin, amount, txHash string, status domain.WithdrawStatus, feePaid string) *store.Withdrawal {
	w := &store.Withdrawal{
		AccountID: 1, ClientWithdrawID: "wd-" + txHash, Chain: "SEPOLIA", Coin: coin,
		FromAddr: "0xFROM", ToAddr: "0xTO", Amount: amount, Status: status, TxHash: txHash,
	}
	db.Create(w)
	db.Create(&store.Transaction{WithdrawalID: w.ID, Chain: "SEPOLIA", FromAddr: "0xFROM", TxHash: txHash, Status: domain.TxSent, FeePaid: feePaid})
	return w
}

func confirmed(block uint64, gasUsed uint64, fee *big.Int) port.TxConfirmation {
	return port.TxConfirmation{Found: true, Success: true, BlockNumber: block, GasUsed: gasUsed, Fee: fee}
}

// Native ETH withdrawal (first settlement): balance drops by amount + fee, lock released.
func TestSettleNativeChargesFee(t *testing.T) {
	s, db := newSettleSvc(t)
	db.Create(&store.Balance{Address: "0xFROM", Chain: "SEPOLIA", Coin: "ETH", Amount: "3000000000000000000", LockedAmount: "1000000000000000000"})
	w := seedWithdrawal(db, "ETH", "1000000000000000000", "0xnative", domain.WithdrawSent, "")

	st := confirmed(100, 21000, big.NewInt(1_000_000_000_000_000)) // 0.001 ETH fee
	if err := s.applyWithdrawalLedger(context.Background(), w, "SEPOLIA", st, 5, domain.WithdrawConfirmed, bn("1000000000000000000"), st.Fee, true, ""); err != nil {
		t.Fatal(err)
	}

	b := bal(t, db, "0xFROM", "ETH")
	if b.Amount != "1999000000000000000" || b.LockedAmount != "0" {
		t.Fatalf("ETH amount/locked = %s/%s, want 1999000000000000000/0", b.Amount, b.LockedAmount)
	}
	var tx store.Transaction
	db.Where("tx_hash = ?", "0xnative").First(&tx)
	if tx.FeePaid != "1000000000000000" || tx.GasUsed != 21000 {
		t.Fatalf("tx fee/gas = %s/%d", tx.FeePaid, tx.GasUsed)
	}
}

// ERC20 withdrawal: token balance drops by amount; native ETH drops by fee.
func TestSettleERC20ChargesFeeToNative(t *testing.T) {
	s, db := newSettleSvc(t)
	db.Create(&store.Balance{Address: "0xFROM", Chain: "SEPOLIA", Coin: "ETH", Amount: "1000000000000000000", LockedAmount: "0"})
	db.Create(&store.Balance{Address: "0xFROM", Chain: "SEPOLIA", Coin: "USDC", Amount: "100000000", LockedAmount: "10000000"})
	w := seedWithdrawal(db, "USDC", "10000000", "0xerc20", domain.WithdrawSent, "")

	st := confirmed(100, 51000, big.NewInt(2_000_000_000_000_000))
	if err := s.applyWithdrawalLedger(context.Background(), w, "SEPOLIA", st, 5, domain.WithdrawConfirmed, big.NewInt(10000000), st.Fee, true, ""); err != nil {
		t.Fatal(err)
	}

	usdc := bal(t, db, "0xFROM", "USDC")
	if usdc.Amount != "90000000" || usdc.LockedAmount != "0" {
		t.Fatalf("USDC amount/locked = %s/%s, want 90000000/0", usdc.Amount, usdc.LockedAmount)
	}
	eth := bal(t, db, "0xFROM", "ETH")
	if eth.Amount != "998000000000000000" {
		t.Fatalf("ETH amount = %s, want 998000000000000000", eth.Amount)
	}
}

// Reverted withdrawal: principal lock released (no principal debit), fee charged.
func TestSettleRevertReleasesLockButChargesFee(t *testing.T) {
	s, db := newSettleSvc(t)
	db.Create(&store.Balance{Address: "0xFROM", Chain: "SEPOLIA", Coin: "ETH", Amount: "1000000000000000000", LockedAmount: "0"})
	db.Create(&store.Balance{Address: "0xFROM", Chain: "SEPOLIA", Coin: "USDC", Amount: "100000000", LockedAmount: "10000000"})
	w := seedWithdrawal(db, "USDC", "10000000", "0xrevert", domain.WithdrawSent, "")

	st := port.TxConfirmation{Found: true, Success: false, BlockNumber: 100, GasUsed: 80000, Fee: big.NewInt(3_000_000_000_000_000)}
	if err := s.applyWithdrawalLedger(context.Background(), w, "SEPOLIA", st, 5, domain.WithdrawFailed, big.NewInt(0), st.Fee, true, "tx reverted on-chain"); err != nil {
		t.Fatal(err)
	}

	usdc := bal(t, db, "0xFROM", "USDC")
	if usdc.Amount != "100000000" || usdc.LockedAmount != "0" {
		t.Fatalf("USDC amount/locked = %s/%s, want 100000000/0", usdc.Amount, usdc.LockedAmount)
	}
	eth := bal(t, db, "0xFROM", "ETH")
	if eth.Amount != "997000000000000000" {
		t.Fatalf("ETH amount = %s, want 997000000000000000", eth.Amount)
	}
}

// Reconcile an already-confirmed withdrawal that was booked under old logic with
// zero fee: only the missing fee is charged; principal is NOT debited again.
func TestReconcileBackfillsFeeWithoutDoubleDebit(t *testing.T) {
	s, db := newSettleSvc(t)
	// Old logic already debited 1 ETH principal (3 -> 2) but charged no fee.
	db.Create(&store.Balance{Address: "0xFROM", Chain: "SEPOLIA", Coin: "ETH", Amount: "2000000000000000000", LockedAmount: "0"})
	w := seedWithdrawal(db, "ETH", "1000000000000000000", "0xback", domain.WithdrawConfirmed, "0")

	st := confirmed(100, 21000, big.NewInt(1_000_000_000_000_000)) // real fee 0.001 ETH
	// firstTime=false: reconcile path.
	if err := s.applyWithdrawalLedger(context.Background(), w, "SEPOLIA", st, 5, domain.WithdrawConfirmed, bn("1000000000000000000"), st.Fee, false, ""); err != nil {
		t.Fatal(err)
	}

	eth := bal(t, db, "0xFROM", "ETH")
	if eth.Amount != "1999000000000000000" { // 2e18 - 1e15 fee only
		t.Fatalf("ETH amount = %s, want 1999000000000000000 (fee only, no principal re-debit)", eth.Amount)
	}
	// Running it again must be a no-op (idempotent).
	if err := s.applyWithdrawalLedger(context.Background(), w, "SEPOLIA", st, 5, domain.WithdrawConfirmed, bn("1000000000000000000"), st.Fee, false, ""); err != nil {
		t.Fatal(err)
	}
	eth = bal(t, db, "0xFROM", "ETH")
	if eth.Amount != "1999000000000000000" {
		t.Fatalf("ETH amount after re-run = %s, want unchanged", eth.Amount)
	}

	// Audit trail exists.
	var n int64
	db.Model(&store.LedgerEntry{}).Where("ref_type = ? AND reason LIKE ?", "withdrawal", "withdraw_reconcile%").Count(&n)
	if n == 0 {
		t.Fatal("expected a reconcile ledger entry")
	}
}

// bn parses a decimal string into a *big.Int.
func bn(dec string) *big.Int {
	n, _ := new(big.Int).SetString(dec, 10)
	return n
}
