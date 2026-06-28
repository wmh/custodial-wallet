package store

import (
	"errors"
	"math/big"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// LedgerEntry is an append-only audit record of one balance mutation. Every
// credit/debit/lock/reversal writes one, so the full history of a balance — and
// exactly what each rescan/reconcile changed — is reconstructable.
type LedgerEntry struct {
	ID           uint64 `gorm:"primaryKey"`
	Address      string `gorm:"size:128;not null;index:idx_ledger_addr"`
	Chain        string `gorm:"size:32;not null"`
	Coin         string `gorm:"size:32;not null;index:idx_ledger_addr"`
	DeltaAmount  string `gorm:"size:80;not null"` // signed
	DeltaLocked  string `gorm:"size:80;not null"` // signed
	AmountAfter  string `gorm:"size:80;not null"`
	LockedAfter  string `gorm:"size:80;not null"`
	Reason       string `gorm:"size:40;not null"`             // e.g. deposit_credit, withdraw_fee, manual_correction
	RefType      string `gorm:"size:16;index:idx_ledger_ref"` // deposit | withdrawal | manual
	RefID        uint64 `gorm:"index:idx_ledger_ref"`
	TxHash       string `gorm:"size:80;index"`
	Operator     string `gorm:"size:64"`  // who made a manual correction (empty for automatic entries)
	Note         string `gorm:"size:255"` // operator reason for a manual correction
	CreatedAt    time.Time
}

// LedgerRef tags a balance mutation for the audit log.
type LedgerRef struct {
	Reason   string
	RefType  string
	RefID    uint64
	TxHash   string
	Operator string
	Note     string
}

// AddBalance applies a signed delta to a balance row's amount and locked_amount
// (nil = no change), under a row lock, creating the row if absent. Each field is
// floored at zero so the ledger never goes negative. It records one LedgerEntry
// per non-zero mutation. This is the single primitive every credit/debit/
// reversal goes through, so corrections are just another signed delta.
func AddBalance(tx *gorm.DB, address, chain, coin string, dAmount, dLocked *big.Int, ref LedgerRef) error {
	if dAmount == nil {
		dAmount = big.NewInt(0)
	}
	if dLocked == nil {
		dLocked = big.NewInt(0)
	}

	var bal Balance
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("address = ? AND coin = ?", address, coin).First(&bal).Error

	var amountAfter, lockedAfter string
	switch {
	case errors.Is(err, gorm.ErrRecordNotFound):
		amountAfter, lockedAfter = floorStr(dAmount), floorStr(dLocked)
		if err := tx.Create(&Balance{
			Address: address, Chain: chain, Coin: coin,
			Amount: amountAfter, LockedAmount: lockedAfter,
		}).Error; err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		amountAfter = addFloor(bal.Amount, dAmount)
		lockedAfter = addFloor(bal.LockedAmount, dLocked)
		if err := tx.Model(&bal).Updates(map[string]any{
			"amount": amountAfter, "locked_amount": lockedAfter,
		}).Error; err != nil {
			return err
		}
	}

	if dAmount.Sign() == 0 && dLocked.Sign() == 0 {
		return nil // nothing changed, skip the audit row
	}
	return tx.Create(&LedgerEntry{
		Address: address, Chain: chain, Coin: coin,
		DeltaAmount: dAmount.String(), DeltaLocked: dLocked.String(),
		AmountAfter: amountAfter, LockedAfter: lockedAfter,
		Reason: ref.Reason, RefType: ref.RefType, RefID: ref.RefID, TxHash: ref.TxHash,
		Operator: ref.Operator, Note: ref.Note,
	}).Error
}

// addFloor returns max(0, base + delta) as a decimal string.
func addFloor(base string, delta *big.Int) string {
	return floorStr(new(big.Int).Add(parseBig(base), delta))
}

func floorStr(n *big.Int) string {
	if n.Sign() < 0 {
		return "0"
	}
	return n.String()
}

func parseBig(s string) *big.Int {
	if s == "" {
		return big.NewInt(0)
	}
	n, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return big.NewInt(0)
	}
	return n
}
