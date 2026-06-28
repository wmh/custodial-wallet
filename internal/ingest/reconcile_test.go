package ingest

import (
	"context"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/wmh/custodial-wallet/internal/chainreg"
	"github.com/wmh/custodial-wallet/internal/domain"
	"github.com/wmh/custodial-wallet/internal/port"
	"github.com/wmh/custodial-wallet/internal/store"
	"gorm.io/gorm"
)

func newIngest(t *testing.T) (*Service, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&store.Address{}, &store.Deposit{}, &store.Balance{}, &store.Coin{}, &store.LedgerEntry{}); err != nil {
		t.Fatal(err)
	}
	db.Create(&store.Address{AccountID: 1, Chain: "SEPOLIA", Address: "0xTO", Type: domain.AddressTypeDeposit})
	chains := chainreg.NewStub(map[string]uint64{"SEPOLIA": 3})
	return NewService(db, chains), db
}

func ev(amount string) port.DepositEvent {
	return port.DepositEvent{
		Chain: "SEPOLIA", Coin: "ETH", BlockNumber: 100, TxHash: "0xdep", LogIndex: 0,
		From: "0xFROM", To: "0xTO", AmountBase: amount,
	}
}

func ethBal(t *testing.T, db *gorm.DB) string {
	t.Helper()
	var b store.Balance
	if err := db.Where("address = ? AND coin = ?", "0xTO", "ETH").First(&b).Error; err != nil {
		return "0"
	}
	return b.Amount
}

// A deposit credited under buggy parsing (1 ETH) is reconciled to the correct
// amount (1.5 ETH); only the +0.5 delta is applied, and re-running is a no-op.
func TestReconcileDepositCorrectsAmount(t *testing.T) {
	s, db := newIngest(t)
	ctx := context.Background()

	if err := s.RecordDeposit(ctx, ev("1000000000000000000")); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateConfirmations(ctx, "SEPOLIA", "0xdep", 0, 5); err != nil {
		t.Fatal(err)
	}
	if got := ethBal(t, db); got != "1000000000000000000" {
		t.Fatalf("after credit balance = %s, want 1e18", got)
	}

	// Reconcile to the corrected amount.
	if err := s.ReconcileDeposit(ctx, ev("1500000000000000000"), 5); err != nil {
		t.Fatal(err)
	}
	if got := ethBal(t, db); got != "1500000000000000000" {
		t.Fatalf("after reconcile balance = %s, want 1.5e18", got)
	}
	var dep store.Deposit
	db.Where("tx_hash = ?", "0xdep").First(&dep)
	if dep.Amount != "1500000000000000000" {
		t.Fatalf("deposit amount = %s, want corrected 1.5e18", dep.Amount)
	}

	// Idempotent re-run.
	if err := s.ReconcileDeposit(ctx, ev("1500000000000000000"), 5); err != nil {
		t.Fatal(err)
	}
	if got := ethBal(t, db); got != "1500000000000000000" {
		t.Fatalf("after re-run balance = %s, want unchanged 1.5e18", got)
	}

	var entries int64
	db.Model(&store.LedgerEntry{}).Where("ref_type = ?", "deposit").Count(&entries)
	if entries < 2 { // credit + reconcile
		t.Fatalf("expected >=2 deposit ledger entries, got %d", entries)
	}
}

// If a reconcile finds the deposit no longer has enough confirmations (reorged
// out), the previously-credited amount is reversed.
func TestReconcileDepositReversesOnReorg(t *testing.T) {
	s, db := newIngest(t)
	ctx := context.Background()
	s.RecordDeposit(ctx, ev("1000000000000000000"))
	s.UpdateConfirmations(ctx, "SEPOLIA", "0xdep", 0, 5)
	if got := ethBal(t, db); got != "1000000000000000000" {
		t.Fatalf("precondition balance = %s", got)
	}

	// Reconcile with confs below threshold => uncredit.
	if err := s.ReconcileDeposit(ctx, ev("1000000000000000000"), 1); err != nil {
		t.Fatal(err)
	}
	if got := ethBal(t, db); got != "0" {
		t.Fatalf("after reorg reconcile balance = %s, want 0", got)
	}
	var dep store.Deposit
	db.Where("tx_hash = ?", "0xdep").First(&dep)
	if dep.Status != domain.DepositDetected {
		t.Fatalf("deposit status = %s, want detected", dep.Status)
	}
}
