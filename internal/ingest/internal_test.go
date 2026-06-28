package ingest

import (
	"context"
	"testing"

	"github.com/wmh/custodial-wallet/internal/domain"
	"github.com/wmh/custodial-wallet/internal/store"
)

// A transfer whose sender is one of our own addresses (gas funding / sweep /
// internal rebalance) must NOT be recorded as a customer deposit.
func TestRecordDepositSkipsInternalTransfer(t *testing.T) {
	s, db := newIngest(t)
	ctx := context.Background()
	// Register the sender as our own (e.g. a hot/fee wallet).
	db.Create(&store.Address{AccountID: 1, Chain: "SEPOLIA", Address: "0xFROM", Type: domain.AddressTypeHot})

	if err := s.RecordDeposit(ctx, ev("1000000000000000000")); err != nil {
		t.Fatal(err)
	}
	var n int64
	db.Model(&store.Deposit{}).Where("tx_hash = ?", "0xdep").Count(&n)
	if n != 0 {
		t.Fatalf("internal transfer recorded as deposit (%d rows); want 0", n)
	}
}

// An external sender is still recorded normally.
func TestRecordDepositKeepsExternalTransfer(t *testing.T) {
	s, db := newIngest(t)
	if err := s.RecordDeposit(context.Background(), ev("1000000000000000000")); err != nil {
		t.Fatal(err)
	}
	var n int64
	db.Model(&store.Deposit{}).Where("tx_hash = ?", "0xdep").Count(&n)
	if n != 1 {
		t.Fatalf("external deposit rows = %d; want 1", n)
	}
}
