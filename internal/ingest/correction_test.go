package ingest

import (
	"context"
	"math/big"
	"testing"

	"github.com/wmh/custodial-wallet/internal/domain"
	"github.com/wmh/custodial-wallet/internal/store"
)

// Voiding a wrongly-credited deposit reverses the credit and marks it voided.
func TestVoidDepositReversesCredit(t *testing.T) {
	s, db := newIngest(t)
	ctx := context.Background()
	s.RecordDeposit(ctx, ev("1000000000000000000"))
	s.UpdateConfirmations(ctx, "SEPOLIA", "0xdep", 0, 5)
	if got := ethBal(t, db); got != "1000000000000000000" {
		t.Fatalf("precondition balance = %s", got)
	}
	var dep store.Deposit
	db.Where("tx_hash = ?", "0xdep").First(&dep)

	if err := s.VoidDeposit(ctx, dep.ID, "alice", "credited to wrong account"); err != nil {
		t.Fatal(err)
	}
	if got := ethBal(t, db); got != "0" {
		t.Fatalf("after void balance = %s, want 0", got)
	}
	db.Where("tx_hash = ?", "0xdep").First(&dep)
	if dep.Status != domain.DepositVoided {
		t.Fatalf("status = %s, want voided", dep.Status)
	}
	// Idempotent.
	if err := s.VoidDeposit(ctx, dep.ID, "alice", "again"); err != nil {
		t.Fatal(err)
	}
	if got := ethBal(t, db); got != "0" {
		t.Fatalf("after re-void balance = %s, want still 0", got)
	}
	// Audit row carries operator/note.
	var le store.LedgerEntry
	if err := db.Where("reason = ?", "deposit_void").First(&le).Error; err != nil {
		t.Fatalf("expected deposit_void ledger entry: %v", err)
	}
	if le.Operator != "alice" || le.Note == "" {
		t.Fatalf("ledger operator/note = %q/%q", le.Operator, le.Note)
	}
}

// AdjustBalance applies a signed correction and floors at zero.
func TestAdjustBalanceFloorsAtZero(t *testing.T) {
	s, db := newIngest(t)
	ctx := context.Background()
	db.Create(&store.Balance{Address: "0xTO", Chain: "SEPOLIA", Coin: "ETH", Amount: "1000000000000000000"})

	// Debit more than the balance => floors to 0 (no negative).
	if err := s.AdjustBalance(ctx, "0xTO", "SEPOLIA", "ETH", big.NewInt(-2_000_000_000_000_000_000), "bob", "manual fix"); err != nil {
		t.Fatal(err)
	}
	if got := ethBal(t, db); got != "0" {
		t.Fatalf("balance = %s, want floored 0", got)
	}
	var le store.LedgerEntry
	db.Where("reason = ?", "manual_correction").First(&le)
	if le.Operator != "bob" {
		t.Fatalf("ledger operator = %q", le.Operator)
	}
}
