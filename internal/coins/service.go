// Package coins resolves coin metadata (decimals, contract) by symbol or by
// on-chain contract address. Used for amount conversion, withdrawal building
// and mapping scanned ERC20 logs back to a known coin.
package coins

import (
	"context"
	"errors"
	"strings"

	"github.com/wmh/custodial-wallet/internal/store"
	"gorm.io/gorm"
)

var ErrNotFound = errors.New("coin not found")

type Service struct {
	db *gorm.DB
}

func NewService(db *gorm.DB) *Service { return &Service{db: db} }

// Get resolves a coin by chain and symbol.
func (s *Service) Get(ctx context.Context, chain, symbol string) (store.Coin, error) {
	var c store.Coin
	err := s.db.WithContext(ctx).Where("chain = ? AND symbol = ?", chain, symbol).First(&c).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return store.Coin{}, ErrNotFound
	}
	return c, err
}

// Native returns the native coin (empty contract) for a chain.
func (s *Service) Native(ctx context.Context, chain string) (store.Coin, error) {
	var c store.Coin
	err := s.db.WithContext(ctx).
		Where("chain = ? AND (contract_address = '' OR contract_address IS NULL)", chain).
		First(&c).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return store.Coin{}, ErrNotFound
	}
	return c, err
}

// List returns all coins for a chain (empty chain = all coins).
func (s *Service) List(ctx context.Context, chain string) ([]store.Coin, error) {
	q := s.db.WithContext(ctx)
	if chain != "" {
		q = q.Where("chain = ?", chain)
	}
	var out []store.Coin
	err := q.Order("chain, symbol").Find(&out).Error
	return out, err
}

// Upsert creates or updates a coin (keyed on chain+symbol). Used by the admin
// console to add ERC20 tokens without code changes.
func (s *Service) Upsert(ctx context.Context, c store.Coin) (store.Coin, error) {
	if c.Chain == "" || c.Symbol == "" {
		return store.Coin{}, errors.New("chain and symbol required")
	}
	if c.MinConcentration == "" {
		c.MinConcentration = "0"
	}
	if c.MaxWithdraw == "" {
		c.MaxWithdraw = "0"
	}
	if c.MaxWithdrawDaily == "" {
		c.MaxWithdrawDaily = "0"
	}
	var existing store.Coin
	err := s.db.WithContext(ctx).Where("chain = ? AND symbol = ?", c.Chain, c.Symbol).First(&existing).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		if err := s.db.WithContext(ctx).Create(&c).Error; err != nil {
			return store.Coin{}, err
		}
		return c, nil
	}
	if err != nil {
		return store.Coin{}, err
	}
	c.ID = existing.ID
	if c.MaxWithdraw == "" {
		c.MaxWithdraw = "0"
	}
	if c.MaxWithdrawDaily == "" {
		c.MaxWithdrawDaily = "0"
	}
	if err := s.db.WithContext(ctx).Model(&existing).Updates(map[string]any{
		"contract_address":   c.ContractAddress,
		"decimals":           c.Decimals,
		"can_deposit":        c.CanDeposit,
		"can_withdraw":       c.CanWithdraw,
		"min_concentration":  c.MinConcentration,
		"max_withdraw":       c.MaxWithdraw,
		"max_withdraw_daily": c.MaxWithdrawDaily,
	}).Error; err != nil {
		return store.Coin{}, err
	}
	return c, nil
}

// ByContract resolves a token by chain and contract/mint address. It matches
// exactly first — required for case-sensitive Solana base58 mints — then falls
// back to a case-insensitive match for EVM hex addresses (which may differ only
// in checksum casing). Empty contract returns the native coin.
func (s *Service) ByContract(ctx context.Context, chain, contract string) (store.Coin, error) {
	if contract == "" {
		return s.Native(ctx, chain)
	}
	var c store.Coin
	err := s.db.WithContext(ctx).
		Where("chain = ? AND contract_address = ?", chain, contract).
		First(&c).Error
	if err == nil {
		return c, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return store.Coin{}, err
	}
	err = s.db.WithContext(ctx).
		Where("chain = ? AND LOWER(contract_address) = ?", chain, strings.ToLower(contract)).
		First(&c).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return store.Coin{}, ErrNotFound
	}
	return c, err
}
