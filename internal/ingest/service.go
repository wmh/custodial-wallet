// Package ingest implements port.DepositIngestor: the single write-path into
// the deposit ledger. The in-process Go indexer and any external (other-language)
// scanner both funnel through here, so crediting logic lives in exactly one place.
package ingest

import (
	"context"
	"errors"
	"math/big"

	"github.com/wmh/custodial-wallet/internal/chainreg"
	"github.com/wmh/custodial-wallet/internal/domain"
	"github.com/wmh/custodial-wallet/internal/port"
	"github.com/wmh/custodial-wallet/internal/store"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Service struct {
	db       *gorm.DB
	chains   *chainreg.Registry
	notifier port.Notifier
}

func NewService(db *gorm.DB, chains *chainreg.Registry) *Service {
	return &Service{db: db, chains: chains, notifier: port.NopNotifier{}}
}

// SetNotifier wires webhook notifications (optional).
func (s *Service) SetNotifier(n port.Notifier) { s.notifier = n }

var _ port.DepositIngestor = (*Service)(nil)

// RecordDeposit inserts a detected deposit, idempotent on (chain, tx, log_index).
// Deposits to addresses we don't own are ignored. The recorded amount is fixed
// on first sight; use ReconcileDeposit to correct it from a re-scan.
func (s *Service) RecordDeposit(ctx context.Context, ev port.DepositEvent) error {
	addr, ok, err := s.ownerAddress(ctx, ev.To)
	if err != nil || !ok {
		return err
	}
	// Internal transfer: a transfer whose sender is also one of our addresses
	// (gas funding, concentration sweep, internal rebalance) is NOT a customer
	// deposit — those movements are booked by the concentration/withdraw
	// services. Crediting it here would double-count.
	if ev.From != "" {
		if _, mine, err := s.ownerAddress(ctx, ev.From); err != nil {
			return err
		} else if mine {
			return nil
		}
	}
	dep := store.Deposit{
		AccountID:   addr.AccountID,
		Chain:       ev.Chain,
		Coin:        ev.Coin,
		BlockNumber: ev.BlockNumber,
		TxHash:      ev.TxHash,
		LogIndex:    ev.LogIndex,
		FromAddr:    ev.From,
		ToAddr:      ev.To,
		Amount:      ev.AmountBase,
		Status:      domain.DepositDetected,
	}
	return s.db.WithContext(ctx).
		Clauses(clause.OnConflict{DoNothing: true}).
		Create(&dep).Error
}

// UpdateConfirmations advances a deposit's confirmation count and credits the
// balance exactly once when the chain's threshold is reached (credit-once; the
// normal scan path).
func (s *Service) UpdateConfirmations(ctx context.Context, chain, txHash string, logIndex uint, confirmations uint64) error {
	threshold := s.chains.Confirmations(chain)
	var credited store.Deposit
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		dep, ok, err := lockDeposit(tx, chain, txHash, logIndex)
		if err != nil || !ok {
			return err
		}
		if dep.Status == domain.DepositConfirmed {
			return nil // already credited
		}
		updates := map[string]any{"confirmations": confirmations}
		if confirmations >= threshold {
			updates["status"] = domain.DepositConfirmed
			if err := store.AddBalance(tx, dep.ToAddr, dep.Chain, dep.Coin,
				parseBig(dep.Amount), nil,
				store.LedgerRef{Reason: "deposit_credit", RefType: "deposit", RefID: dep.ID, TxHash: dep.TxHash}); err != nil {
				return err
			}
			credited = dep
		}
		return tx.Model(&dep).Updates(updates).Error
	})
	if err == nil && credited.ID != 0 {
		s.notifier.Notify(port.WebhookEvent{
			Type: "deposit.confirmed", AccountID: credited.AccountID, RefType: "deposit", RefID: credited.ID,
			Payload: map[string]any{
				"coin": credited.Coin, "amount_base": credited.Amount, "to": credited.ToAddr,
				"tx_hash": credited.TxHash, "confirmations": confirmations,
			},
		})
	}
	return err
}

// ReconcileDeposit corrects a previously-recorded deposit to the freshly scanned
// truth: it updates the recorded amount/sender/block and applies only the *delta*
// of the credited amount to the balance (so re-running is idempotent). Use this
// from a reconcile rescan after a parsing-logic fix.
func (s *Service) ReconcileDeposit(ctx context.Context, ev port.DepositEvent, confirmations uint64) error {
	threshold := s.chains.Confirmations(ev.Chain)
	// New deposits behave like the normal path.
	var existing store.Deposit
	err := s.db.WithContext(ctx).
		Where("chain = ? AND tx_hash = ? AND log_index = ?", ev.Chain, ev.TxHash, ev.LogIndex).
		First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if err := s.RecordDeposit(ctx, ev); err != nil {
			return err
		}
		return s.UpdateConfirmations(ctx, ev.Chain, ev.TxHash, ev.LogIndex, confirmations)
	}
	if err != nil {
		return err
	}

	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		dep, ok, err := lockDeposit(tx, ev.Chain, ev.TxHash, ev.LogIndex)
		if err != nil || !ok {
			return err
		}
		// "Already applied to the balance" for this deposit = its amount iff confirmed.
		oldApplied := big.NewInt(0)
		if dep.Status == domain.DepositConfirmed {
			oldApplied = parseBig(dep.Amount)
		}
		newStatus := domain.DepositDetected
		newApplied := big.NewInt(0)
		if confirmations >= threshold {
			newStatus = domain.DepositConfirmed
			newApplied = parseBig(ev.AmountBase)
		}
		delta := new(big.Int).Sub(newApplied, oldApplied)
		if delta.Sign() != 0 {
			if err := store.AddBalance(tx, dep.ToAddr, dep.Chain, dep.Coin, delta, nil,
				store.LedgerRef{Reason: "deposit_reconcile", RefType: "deposit", RefID: dep.ID, TxHash: dep.TxHash}); err != nil {
				return err
			}
		}
		return tx.Model(&dep).Updates(map[string]any{
			"amount":        ev.AmountBase,
			"from_addr":     ev.From,
			"block_number":  ev.BlockNumber,
			"confirmations": confirmations,
			"status":        newStatus,
		}).Error
	})
}

// VoidDeposit reverses an erroneously-credited deposit: it debits the credited
// amount back from the recipient balance (floored at 0) and marks the deposit
// voided. Idempotent — voiding twice is a no-op. Use for wrong/phantom credits
// that a chain-truth reconcile cannot fix.
func (s *Service) VoidDeposit(ctx context.Context, depositID uint64, operator, note string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var dep store.Deposit
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&dep, depositID).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return errors.New("deposit not found")
		}
		if err != nil {
			return err
		}
		if dep.Status == domain.DepositVoided {
			return nil // already voided
		}
		// Reverse whatever was credited (the amount, iff it was confirmed).
		if dep.Status == domain.DepositConfirmed {
			rev := new(big.Int).Neg(parseBig(dep.Amount))
			if err := store.AddBalance(tx, dep.ToAddr, dep.Chain, dep.Coin, rev, nil,
				store.LedgerRef{Reason: "deposit_void", RefType: "deposit", RefID: dep.ID, TxHash: dep.TxHash, Operator: operator, Note: note}); err != nil {
				return err
			}
		}
		return tx.Model(&dep).Update("status", domain.DepositVoided).Error
	})
}

// AdjustBalance applies an operator-specified signed correction to a balance
// (floored at 0), recording a manual_correction audit entry. For wrong-account
// or otherwise non-chain-derivable errors.
func (s *Service) AdjustBalance(ctx context.Context, address, chain, coin string, delta *big.Int, operator, note string) error {
	if delta == nil || delta.Sign() == 0 {
		return errors.New("delta must be non-zero")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return store.AddBalance(tx, address, chain, coin, delta, nil,
			store.LedgerRef{Reason: "manual_correction", RefType: "manual", Operator: operator, Note: note})
	})
}

func (s *Service) ownerAddress(ctx context.Context, address string) (store.Address, bool, error) {
	var addr store.Address
	err := s.db.WithContext(ctx).Where("address = ?", address).First(&addr).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return store.Address{}, false, nil
	}
	return addr, err == nil, err
}

func lockDeposit(tx *gorm.DB, chain, txHash string, logIndex uint) (store.Deposit, bool, error) {
	var dep store.Deposit
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
		Where("chain = ? AND tx_hash = ? AND log_index = ?", chain, txHash, logIndex).
		First(&dep).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return store.Deposit{}, false, nil
	}
	return dep, err == nil, err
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
