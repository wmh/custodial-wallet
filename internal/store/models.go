package store

import (
	"time"

	"github.com/wmh/custodial-wallet/internal/domain"
)

// All monetary amounts are stored as base-unit (wei / smallest-unit) decimal
// strings to avoid float rounding. Human <-> base conversion uses the coin's
// Decimals (see internal/store/amount.go).

// Account is an integrating party (exchange or other client) that calls the API.
// The HMAC request-signing secret is stored encrypted at rest (KEK-wrapped),
// because the server must reproduce the HMAC to verify requests.
type Account struct {
	ID             uint64 `gorm:"primaryKey"`
	Name           string `gorm:"size:128;not null"`
	APIKey         string `gorm:"size:64;uniqueIndex;not null"`
	APISecretEnc   string `gorm:"type:text;not null"`
	APISecretNonce string `gorm:"size:64;not null"`
	// Mode gates secret recovery: "test"/"demo" accounts may have their secret
	// revealed by operators; "live" accounts may not (secure default).
	Mode        string `gorm:"size:8;not null;default:live"`
	CallbackURL string `gorm:"size:512"` // webhook endpoint for event callbacks (empty = disabled)
	Status      string `gorm:"size:16;not null;default:active"`
	CreatedAt   time.Time
}

// WebhookDelivery is an audit record of a webhook callback attempt.
type WebhookDelivery struct {
	ID         uint64 `gorm:"primaryKey"`
	AccountID  uint64 `gorm:"index;not null"`
	EventType  string `gorm:"size:32;not null"`
	RefType    string `gorm:"size:16"`
	RefID      uint64
	URL        string `gorm:"size:512"`
	Attempts   int
	StatusCode int
	Success    bool
	Error      string `gorm:"type:text"`
	CreatedAt  time.Time
}

// AccountModeLive and AccountModeTest are the valid Account.Mode values.
const (
	AccountModeLive = "live"
	AccountModeTest = "test"
)

// Address is a custodial address owned by an account.
type Address struct {
	ID        uint64             `gorm:"primaryKey"`
	AccountID uint64             `gorm:"index;not null"`
	Chain     string             `gorm:"size:32;not null;index"`
	Address   string             `gorm:"size:128;uniqueIndex;not null"`
	Type      domain.AddressType `gorm:"size:16;not null;default:deposit"`
	Label     string             `gorm:"size:128"`
	CreatedAt time.Time
}

// WalletKey holds the encrypted private key for an address. This table is
// signer-private: only the signer package reads EncPrivateKey. In production it
// moves to a dedicated signer service / KMS.
type WalletKey struct {
	ID        uint64 `gorm:"primaryKey"`
	Address   string `gorm:"size:128;uniqueIndex;not null"`
	PublicKey string `gorm:"size:256;not null"` // pubkey hex (secp256k1 uncompressed / ed25519 32-byte)
	// Scheme is the signature scheme of the key: "secp256k1" (EVM) or
	// "ed25519" (Solana). It tells the signer how to sign. Existing EVM rows
	// default to secp256k1.
	Scheme     string `gorm:"size:16;not null;default:secp256k1"`
	EncType    string `gorm:"size:32;not null"` // e.g. "aesgcm-kek-v1"
	EncPrivKey string `gorm:"type:text;not null"`
	Nonce      string `gorm:"size:64;not null"`
	CreatedAt  time.Time
}

// Coin is a transferable asset on a chain. ContractAddress empty => native coin.
type Coin struct {
	ID              uint64 `gorm:"primaryKey"`
	Chain           string `gorm:"size:32;not null;uniqueIndex:uq_coin"`
	Symbol          string `gorm:"size:32;not null;uniqueIndex:uq_coin"`
	ContractAddress string `gorm:"size:128"` // empty for native
	Decimals        uint8  `gorm:"not null"`
	CanDeposit      bool   `gorm:"not null;default:true"`
	CanWithdraw     bool   `gorm:"not null;default:true"`
	// MinConcentration is the minimum available balance (base units) before a
	// deposit address is swept; below it the balance is left as dust. "0"/empty = always sweep.
	MinConcentration string `gorm:"size:80;not null;default:0"`
	// MaxWithdraw caps a single withdrawal (base units); "0" = unlimited.
	MaxWithdraw string `gorm:"size:80;not null;default:0"`
	// MaxWithdrawDaily caps the per-account 24h withdrawal total (base units); "0" = unlimited.
	MaxWithdrawDaily string `gorm:"size:80;not null;default:0"`
}

// Deposit is a detected inbound transfer to one of our addresses.
type Deposit struct {
	ID            uint64               `gorm:"primaryKey"`
	AccountID     uint64               `gorm:"index;not null"`
	Chain         string               `gorm:"size:32;not null;uniqueIndex:uq_deposit"`
	Coin          string               `gorm:"size:32;not null"`
	BlockNumber   uint64               `gorm:"index;not null"`
	TxHash        string               `gorm:"size:128;not null;uniqueIndex:uq_deposit"` // 128: Solana sigs are base58(64B) ≈ 88 chars
	LogIndex      uint                 `gorm:"not null;uniqueIndex:uq_deposit"`          // 0 for native transfers
	FromAddr      string               `gorm:"size:128"`
	ToAddr        string               `gorm:"size:128;index;not null"`
	Amount        string               `gorm:"size:80;not null"` // base units
	Confirmations uint64               `gorm:"not null;default:0"`
	Status        domain.DepositStatus `gorm:"size:16;not null"`
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// Withdrawal is an outbound transfer requested by an account.
type Withdrawal struct {
	ID               uint64                `gorm:"primaryKey"`
	AccountID        uint64                `gorm:"not null;uniqueIndex:uq_withdraw"`
	ClientWithdrawID string                `gorm:"size:72;not null;uniqueIndex:uq_withdraw"`
	Chain            string                `gorm:"size:32;not null"`
	Coin             string                `gorm:"size:32;not null"`
	FromAddr         string                `gorm:"size:128;not null"`
	ToAddr           string                `gorm:"size:128;not null"`
	Amount           string                `gorm:"size:80;not null"` // base units
	SignMethod       domain.SignMethod     `gorm:"size:16;not null"`
	Status           domain.WithdrawStatus `gorm:"size:16;not null;index"`
	TxHash           string                `gorm:"size:128;index"`
	ErrorReason      string                `gorm:"type:text"`
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// Transaction is the on-chain tx backing a withdrawal.
type Transaction struct {
	ID             uint64          `gorm:"primaryKey"`
	WithdrawalID   uint64          `gorm:"index;not null"`
	Chain          string          `gorm:"size:32;not null"`
	FromAddr       string          `gorm:"size:128;not null;index:idx_tx_nonce"`
	ToAddr         string          `gorm:"size:128;not null"`
	Nonce          uint64          `gorm:"not null;index:idx_tx_nonce"`
	GasLimit       uint64          `gorm:"not null"`
	GasFeeCap      string          `gorm:"size:80"`
	GasTipCap      string          `gorm:"size:80"`
	Value          string          `gorm:"size:80"`
	InputData      string          `gorm:"type:text"`
	TxHash         string          `gorm:"size:128;index"`
	Raw            string          `gorm:"type:text"` // raw signed tx hex
	Status         domain.TxStatus `gorm:"size:16;not null"`
	BlockNumber    uint64
	Confirmations  uint64
	GasUsed        uint64
	FeePaid        string `gorm:"size:80"` // native base units actually paid as gas
	BroadcastBlock uint64 // head block when (re)broadcast; for stuck-tx detection
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// Concentration is one sweep of a deposit address into a hot wallet. For ERC20
// it also tracks the gas-funding tx (hot->deposit) that precedes the sweep.
type Concentration struct {
	ID            uint64                     `gorm:"primaryKey"`
	AccountID     uint64                     `gorm:"index;not null"`
	Chain         string                     `gorm:"size:32;not null;index:idx_conc_chain_status"`
	Coin          string                     `gorm:"size:32;not null"`
	FromAddr      string                     `gorm:"size:128;not null"` // deposit address
	ToAddr        string                     `gorm:"size:128;not null"` // hot wallet (sweep destination)
	Amount        string                     `gorm:"size:80;not null"`  // base units to sweep
	GasWallet     string                     `gorm:"size:128"`          // ERC20: fee/hot wallet that funded gas
	GasFundTx     string                     `gorm:"size:128"`          // ERC20: gasWallet->deposit gas tx
	GasFundAmount string                     `gorm:"size:80"`           // ERC20: native gas funded to deposit (base units)
	SweepTx       string                     `gorm:"size:128"`          // the token/native sweep tx
	Status        domain.ConcentrationStatus `gorm:"size:16;not null;index:idx_conc_chain_status"`
	ErrorReason   string                     `gorm:"type:text"`
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// Balance is the credited (confirmed) ledger balance for an address+coin.
type Balance struct {
	ID           uint64 `gorm:"primaryKey"`
	Address      string `gorm:"size:128;not null;uniqueIndex:uq_balance"`
	Chain        string `gorm:"size:32;not null"`
	Coin         string `gorm:"size:32;not null;uniqueIndex:uq_balance"`
	Amount       string `gorm:"size:80;not null;default:0"` // base units, confirmed
	LockedAmount string `gorm:"size:80;not null;default:0"` // base units, reserved by pending withdrawals
	UpdatedAt    time.Time
}

// ScanCursor records the last fully-scanned block per chain for the continuous
// indexer. LastBlockHash is the hash of that block, used to detect reorgs by
// checking the next block's parent hash.
type ScanCursor struct {
	Chain            string `gorm:"size:32;primaryKey"`
	LastScannedBlock uint64 `gorm:"not null"`
	LastBlockHash    string `gorm:"size:80"`
	UpdatedAt        time.Time
}

// AllModels lists every table for AutoMigrate.
func AllModels() []any {
	return []any{
		&Account{},
		&Address{},
		&WalletKey{},
		&Coin{},
		&Deposit{},
		&Withdrawal{},
		&Transaction{},
		&Balance{},
		&ScanCursor{},
		&LedgerEntry{},
		&Concentration{},
		&WebhookDelivery{},
	}
}
