package risk

import (
	"context"
	"fmt"
	"math/big"
	"time"

	"github.com/wmh/custodial-wallet/internal/domain"
	"github.com/wmh/custodial-wallet/internal/port"
	"github.com/wmh/custodial-wallet/internal/store"
	"gorm.io/gorm"
)

// RuleEngine is a DB-backed risk engine enforcing per-coin single-withdrawal and
// per-account 24h withdrawal caps (configured on the coin). Approved withdrawals
// are auto-signed. It implements the same port.RiskEngine as Passthrough so it
// can be swapped in without touching the withdraw flow.
type RuleEngine struct {
	db *gorm.DB
}

func NewRuleEngine(db *gorm.DB) *RuleEngine { return &RuleEngine{db: db} }

var _ port.RiskEngine = (*RuleEngine)(nil)

func (e *RuleEngine) Evaluate(ctx context.Context, intent port.WithdrawIntent) (port.RiskDecision, error) {
	var coin store.Coin
	if err := e.db.WithContext(ctx).
		Where("chain = ? AND symbol = ?", intent.Chain, intent.Coin).First(&coin).Error; err != nil {
		return port.RiskDecision{}, err
	}

	// Single-withdrawal cap.
	if max := bigOrZero(coin.MaxWithdraw); max.Sign() > 0 && intent.AmountBase.Cmp(max) > 0 {
		return reject(fmt.Sprintf("amount %s exceeds per-withdrawal limit %s", intent.AmountBase, max)), nil
	}

	// Per-account 24h cap (sum of non-failed withdrawals of this coin + this one).
	if max := bigOrZero(coin.MaxWithdrawDaily); max.Sign() > 0 {
		since := time.Now().Add(-24 * time.Hour)
		var ws []store.Withdrawal
		if err := e.db.WithContext(ctx).
			Where("account_id = ? AND chain = ? AND coin = ? AND status <> ? AND created_at >= ?",
				intent.AccountID, intent.Chain, intent.Coin, domain.WithdrawFailed, since).
			Find(&ws).Error; err != nil {
			return port.RiskDecision{}, err
		}
		total := new(big.Int).Set(intent.AmountBase)
		for _, w := range ws {
			total.Add(total, bigOrZero(w.Amount))
		}
		if total.Cmp(max) > 0 {
			return reject(fmt.Sprintf("24h total %s exceeds daily limit %s", total, max)), nil
		}
	}

	return port.RiskDecision{Approved: true, SignMethod: domain.SignAuto}, nil
}

func reject(reason string) port.RiskDecision {
	return port.RiskDecision{Approved: false, SignMethod: domain.SignReject, Reason: reason}
}

func bigOrZero(s string) *big.Int {
	if s == "" {
		return big.NewInt(0)
	}
	n, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return big.NewInt(0)
	}
	return n
}
