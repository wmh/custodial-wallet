// Package wallet manages custodial addresses and read access to the ledger
// (deposits, balances). Address creation delegates key generation to the Signer
// port, keeping this package free of any crypto.
package wallet

import (
	"context"
	"fmt"

	"github.com/wmh/custodial-wallet/internal/chainreg"
	"github.com/wmh/custodial-wallet/internal/domain"
	"github.com/wmh/custodial-wallet/internal/port"
	"github.com/wmh/custodial-wallet/internal/store"
	"gorm.io/gorm"
)

type Service struct {
	db     *gorm.DB
	signer port.Signer
	chains *chainreg.Registry
}

func NewService(db *gorm.DB, signer port.Signer, chains *chainreg.Registry) *Service {
	return &Service{db: db, signer: signer, chains: chains}
}

// CreateAddress generates a new custodial address for the account on the given
// chain. addrType is "deposit" (per-user receiving address) or "hot" (an
// operational wallet used to fund withdrawals); empty defaults to deposit.
func (s *Service) CreateAddress(ctx context.Context, accountID uint64, chain string, addrType domain.AddressType) (store.Address, error) {
	if !s.chains.Has(chain) {
		return store.Address{}, fmt.Errorf("unknown chain %q", chain)
	}
	if addrType == "" {
		addrType = domain.AddressTypeDeposit
	}
	if addrType != domain.AddressTypeDeposit && addrType != domain.AddressTypeHot && addrType != domain.AddressTypeFee {
		return store.Address{}, fmt.Errorf("invalid address type %q (want deposit, hot or fee)", addrType)
	}
	acct, err := s.signer.CreateAccount(ctx, s.chains.Kind(chain))
	if err != nil {
		return store.Address{}, err
	}
	addr := store.Address{
		AccountID: accountID,
		Chain:     chain,
		Address:   acct.Address,
		Type:      addrType,
	}
	if err := s.db.WithContext(ctx).Create(&addr).Error; err != nil {
		return store.Address{}, fmt.Errorf("store address: %w", err)
	}
	return addr, nil
}

func (s *Service) ListAddresses(ctx context.Context, accountID uint64) ([]store.Address, error) {
	var out []store.Address
	err := s.db.WithContext(ctx).Where("account_id = ?", accountID).Order("id desc").Find(&out).Error
	return out, err
}

// OwnsAddress reports whether address belongs to accountID.
func (s *Service) OwnsAddress(ctx context.Context, accountID uint64, address string) (store.Address, bool, error) {
	var a store.Address
	err := s.db.WithContext(ctx).Where("account_id = ? AND address = ?", accountID, address).First(&a).Error
	if err == gorm.ErrRecordNotFound {
		return store.Address{}, false, nil
	}
	if err != nil {
		return store.Address{}, false, err
	}
	return a, true, nil
}

// WatchedAddresses returns every custodial address on a chain, for the indexer.
func (s *Service) WatchedAddresses(ctx context.Context, chain string) ([]string, error) {
	var addrs []string
	err := s.db.WithContext(ctx).Model(&store.Address{}).
		Where("chain = ?", chain).Pluck("address", &addrs).Error
	return addrs, err
}

// DepositFilter narrows a deposit listing.
type DepositFilter struct {
	Coin    string
	Address string
	Status  string
}

func (s *Service) ListDeposits(ctx context.Context, accountID uint64, f DepositFilter) ([]store.Deposit, error) {
	q := s.db.WithContext(ctx).Where("account_id = ?", accountID)
	if f.Coin != "" {
		q = q.Where("coin = ?", f.Coin)
	}
	if f.Address != "" {
		q = q.Where("to_addr = ?", f.Address)
	}
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	var out []store.Deposit
	err := q.Order("id desc").Limit(200).Find(&out).Error
	return out, err
}

func (s *Service) Balances(ctx context.Context, address string) ([]store.Balance, error) {
	var out []store.Balance
	err := s.db.WithContext(ctx).Where("address = ?", address).Find(&out).Error
	return out, err
}

// LedgerEntries returns the audit log of balance mutations for an address.
func (s *Service) LedgerEntries(ctx context.Context, address string) ([]store.LedgerEntry, error) {
	var out []store.LedgerEntry
	err := s.db.WithContext(ctx).Where("address = ?", address).
		Order("id desc").Limit(200).Find(&out).Error
	return out, err
}
