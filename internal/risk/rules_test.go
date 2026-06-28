package risk

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/wmh/custodial-wallet/internal/domain"
	"github.com/wmh/custodial-wallet/internal/port"
	"github.com/wmh/custodial-wallet/internal/store"
	"gorm.io/gorm"
)

func newEngine(t *testing.T, coin store.Coin) (*RuleEngine, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&store.Coin{}, &store.Withdrawal{}); err != nil {
		t.Fatal(err)
	}
	db.Create(&coin)
	return NewRuleEngine(db), db
}

func intent(amount string) port.WithdrawIntent {
	n, _ := new(big.Int).SetString(amount, 10)
	return port.WithdrawIntent{AccountID: 1, Chain: "SEPOLIA", Coin: "ETH", AmountBase: n}
}

func TestRuleSingleLimit(t *testing.T) {
	e, _ := newEngine(t, store.Coin{Chain: "SEPOLIA", Symbol: "ETH", Decimals: 18,
		MaxWithdraw: "1000000000000000000", MaxWithdrawDaily: "0"}) // 1 ETH cap

	if d, _ := e.Evaluate(context.Background(), intent("500000000000000000")); !d.Approved {
		t.Fatal("0.5 ETH should be approved")
	}
	d, _ := e.Evaluate(context.Background(), intent("2000000000000000000"))
	if d.Approved {
		t.Fatal("2 ETH should be rejected (over single limit)")
	}
}

func TestRuleDailyLimit(t *testing.T) {
	e, db := newEngine(t, store.Coin{Chain: "SEPOLIA", Symbol: "ETH", Decimals: 18,
		MaxWithdraw: "0", MaxWithdrawDaily: "1000000000000000000"}) // 1 ETH/day
	// 0.8 ETH already withdrawn today.
	db.Create(&store.Withdrawal{AccountID: 1, ClientWithdrawID: "a", Chain: "SEPOLIA", Coin: "ETH",
		Amount: "800000000000000000", Status: domain.WithdrawConfirmed, CreatedAt: time.Now()})

	if d, _ := e.Evaluate(context.Background(), intent("100000000000000000")); !d.Approved {
		t.Fatal("0.8 + 0.1 = 0.9 ETH should be approved")
	}
	d, _ := e.Evaluate(context.Background(), intent("300000000000000000"))
	if d.Approved {
		t.Fatal("0.8 + 0.3 = 1.1 ETH should exceed daily limit")
	}
}
