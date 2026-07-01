// Package store owns the single MySQL database: GORM models, connection,
// migration and seed data. Other packages depend on these types but not on
// GORM internals beyond *gorm.DB passed in.
package store

import (
	"fmt"

	"github.com/wmh/custodial-wallet/internal/config"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Open connects to MySQL and returns a *gorm.DB.
func Open(cfg config.DatabaseConfig) (*gorm.DB, error) {
	lvl := logger.Warn
	switch cfg.LogLevel {
	case "silent":
		lvl = logger.Silent
	case "error":
		lvl = logger.Error
	case "info":
		lvl = logger.Info
	}
	db, err := gorm.Open(mysql.Open(cfg.DSN), &gorm.Config{
		Logger: logger.Default.LogMode(lvl),
	})
	if err != nil {
		return nil, fmt.Errorf("open mysql: %w", err)
	}
	return db, nil
}

// Migrate creates/updates all tables.
func Migrate(db *gorm.DB) error {
	if err := db.AutoMigrate(AllModels()...); err != nil {
		return fmt.Errorf("automigrate: %w", err)
	}
	return nil
}

// SeedCoins inserts the default coin set if absent (idempotent on chain+symbol).
func SeedCoins(db *gorm.DB) error {
	defaults := []Coin{
		{Chain: "SEPOLIA", Symbol: "ETH", ContractAddress: "", Decimals: 18, CanDeposit: true, CanWithdraw: true},
		// Circle USDC on Sepolia
		{Chain: "SEPOLIA", Symbol: "USDC", ContractAddress: "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238", Decimals: 6, CanDeposit: true, CanWithdraw: true},
		// Solana devnet: native SOL (9 decimals) + Circle devnet USDC (SPL mint, 6 decimals).
		{Chain: "SOLANA_DEVNET", Symbol: "SOL", ContractAddress: "", Decimals: 9, CanDeposit: true, CanWithdraw: true},
		{Chain: "SOLANA_DEVNET", Symbol: "USDC", ContractAddress: "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU", Decimals: 6, CanDeposit: true, CanWithdraw: true},
	}
	for _, c := range defaults {
		var existing Coin
		err := db.Where("chain = ? AND symbol = ?", c.Chain, c.Symbol).First(&existing).Error
		if err == gorm.ErrRecordNotFound {
			if err := db.Create(&c).Error; err != nil {
				return fmt.Errorf("seed coin %s/%s: %w", c.Chain, c.Symbol, err)
			}
		} else if err != nil {
			return err
		}
	}
	return nil
}
