package concentration

import (
	"context"
	"math/big"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/wmh/custodial-wallet/internal/chainreg"
	"github.com/wmh/custodial-wallet/internal/coins"
	"github.com/wmh/custodial-wallet/internal/domain"
	"github.com/wmh/custodial-wallet/internal/port"
	"github.com/wmh/custodial-wallet/internal/store"
	"gorm.io/gorm"
)

// fakeChain implements port.Chain for settle tests; only Name/TxStatus matter.
type fakeChain struct {
	name string
	st   port.TxConfirmation
}

func (f *fakeChain) Name() string { return f.name }
func (f *fakeChain) TxStatus(context.Context, string) (port.TxConfirmation, error) {
	return f.st, nil
}
func (f *fakeChain) BuildTransfer(context.Context, port.TransferRequest) (port.UnsignedTx, error) {
	return nil, nil
}
func (f *fakeChain) EstimateTransferFee(context.Context, port.TransferRequest) (*big.Int, error) {
	return big.NewInt(0), nil
}
func (f *fakeChain) Broadcast(context.Context, port.UnsignedTx, []byte) (string, error) { return "", nil }
func (f *fakeChain) LatestBlock(context.Context) (uint64, error)                        { return 0, nil }
func (f *fakeChain) ScanBlock(context.Context, uint64, []string) ([]port.Transfer, error) {
	return nil, nil
}
func (f *fakeChain) ScanTx(context.Context, string, []string) ([]port.Transfer, port.TxConfirmation, error) {
	return nil, port.TxConfirmation{}, nil
}
func (f *fakeChain) BlockHeader(context.Context, uint64) (string, string, error) {
	return "", "", nil
}
func (f *fakeChain) ValidateAddress(string) bool { return true }
func (f *fakeChain) NativeBalance(context.Context, string) (*big.Int, error) {
	return big.NewInt(0), nil
}
func (f *fakeChain) TokenBalance(context.Context, string, string) (*big.Int, error) {
	return big.NewInt(0), nil
}

func newConcSvc(t *testing.T) (*Service, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&store.Address{}, &store.Balance{}, &store.Coin{}, &store.Concentration{}, &store.LedgerEntry{}); err != nil {
		t.Fatal(err)
	}
	db.Create(&store.Coin{Chain: "SEPOLIA", Symbol: "ETH", ContractAddress: "", Decimals: 18, MinConcentration: "0"})
	db.Create(&store.Coin{Chain: "SEPOLIA", Symbol: "USDC", ContractAddress: "0xUSDC", Decimals: 6, MinConcentration: "10000000"})
	chains := chainreg.NewStub(map[string]uint64{"SEPOLIA": 3})
	return &Service{db: db, chains: chains, coins: coins.NewService(db)}, db
}

func bal(t *testing.T, db *gorm.DB, addr, coin string) string {
	t.Helper()
	var b store.Balance
	if err := db.Where("address = ? AND coin = ?", addr, coin).First(&b).Error; err != nil {
		return "0"
	}
	return b.Amount
}

func confd(block uint64, fee *big.Int) port.TxConfirmation {
	return port.TxConfirmation{Found: true, Success: true, BlockNumber: block, GasUsed: 21000, Fee: fee}
}

// Native sweep settle: deposit loses value+fee, hot gains value; ledger recorded.
func TestSettleNativeSweep(t *testing.T) {
	s, db := newConcSvc(t)
	db.Create(&store.Balance{Address: "0xD", Chain: "SEPOLIA", Coin: "ETH", Amount: "1000000000000000000"})
	c := &store.Concentration{AccountID: 1, Chain: "SEPOLIA", Coin: "ETH", FromAddr: "0xD", ToAddr: "0xH",
		Amount: "990000000000000000", SweepTx: "0xs", Status: domain.ConcentrationSweeping}
	db.Create(c)

	fee := big.NewInt(1_000_000_000_000_000) // 0.001 ETH
	if err := s.settleSweep(context.Background(), &fakeChain{name: "SEPOLIA", st: confd(100, fee)}, c, 200); err != nil {
		t.Fatal(err)
	}
	if got := bal(t, db, "0xD", "ETH"); got != "9000000000000000" { // 1e18 - 0.99e18 - 1e15
		t.Fatalf("D ETH = %s, want 9000000000000000", got)
	}
	if got := bal(t, db, "0xH", "ETH"); got != "990000000000000000" {
		t.Fatalf("H ETH = %s, want 0.99e18", got)
	}
	var got store.Concentration
	db.First(&got, c.ID)
	if got.Status != domain.ConcentrationSuccess {
		t.Fatalf("status = %s, want success", got.Status)
	}
	// Idempotent re-run.
	if err := s.settleSweep(context.Background(), &fakeChain{name: "SEPOLIA", st: confd(100, fee)}, c, 200); err != nil {
		t.Fatal(err)
	}
	if got := bal(t, db, "0xH", "ETH"); got != "990000000000000000" {
		t.Fatalf("H ETH after re-run = %s, want unchanged", got)
	}
	var n int64
	db.Model(&store.LedgerEntry{}).Where("ref_type = ? AND reason = ?", "concentration", "concentration_in").Count(&n)
	if n != 1 {
		t.Fatalf("concentration_in entries = %d, want 1", n)
	}
}

// ERC20 two-step settle: gas-fund moves native hot->deposit; sweep moves token
// deposit->hot and charges sweep gas to the deposit's native balance.
func TestSettleERC20TwoStep(t *testing.T) {
	s, db := newConcSvc(t)
	db.Create(&store.Balance{Address: "0xH", Chain: "SEPOLIA", Coin: "ETH", Amount: "1000000000000000000"})
	db.Create(&store.Balance{Address: "0xD", Chain: "SEPOLIA", Coin: "USDC", Amount: "50000000"}) // 50 USDC
	ctx := context.Background()

	// Stage 1: gas funding (hot -> deposit, 0.004 ETH), fee 0.0005 ETH.
	c := &store.Concentration{AccountID: 1, Chain: "SEPOLIA", Coin: "USDC", FromAddr: "0xD", ToAddr: "0xH",
		Amount: "50000000", GasFundTx: "0xg", GasFundAmount: "4000000000000000", Status: domain.ConcentrationGasFunding}
	db.Create(c)
	if err := s.settleGasFund(ctx, &fakeChain{name: "SEPOLIA", st: confd(100, big.NewInt(500000000000000))}, c, 200); err != nil {
		t.Fatal(err)
	}
	if got := bal(t, db, "0xH", "ETH"); got != "995500000000000000" { // 1e18 - 0.004 - 0.0005
		t.Fatalf("H ETH after fund = %s, want 995500000000000000", got)
	}
	if got := bal(t, db, "0xD", "ETH"); got != "4000000000000000" { // +0.004
		t.Fatalf("D ETH after fund = %s, want 4000000000000000", got)
	}
	db.First(c, c.ID)
	if c.Status != domain.ConcentrationGasFunded {
		t.Fatalf("status = %s, want gas_funded", c.Status)
	}

	// Stage 2: sweep token (deposit -> hot), sweep fee 0.003 ETH.
	db.Model(c).Updates(map[string]any{"status": domain.ConcentrationSweeping, "sweep_tx": "0xs"})
	c.Status = domain.ConcentrationSweeping
	c.SweepTx = "0xs"
	if err := s.settleSweep(ctx, &fakeChain{name: "SEPOLIA", st: confd(110, big.NewInt(3000000000000000))}, c, 200); err != nil {
		t.Fatal(err)
	}
	if got := bal(t, db, "0xD", "USDC"); got != "0" {
		t.Fatalf("D USDC = %s, want 0", got)
	}
	if got := bal(t, db, "0xH", "USDC"); got != "50000000" {
		t.Fatalf("H USDC = %s, want 50000000", got)
	}
	if got := bal(t, db, "0xD", "ETH"); got != "1000000000000000" { // 0.004 - 0.003
		t.Fatalf("D ETH after sweep = %s, want 1000000000000000", got)
	}
}

// Below-threshold sweep is skipped before any chain interaction.
func TestSweepBelowThreshold(t *testing.T) {
	s, db := newConcSvc(t)
	db.Create(&store.Address{AccountID: 1, Chain: "SEPOLIA", Address: "0xH", Type: domain.AddressTypeHot})
	db.Create(&store.Address{AccountID: 1, Chain: "SEPOLIA", Address: "0xD", Type: domain.AddressTypeDeposit})
	db.Create(&store.Balance{Address: "0xD", Chain: "SEPOLIA", Coin: "USDC", Amount: "5000000"}) // 5 < 10 USDC min

	_, err := s.Sweep(context.Background(), 1, "SEPOLIA", "USDC", "0xD")
	if err != ErrBelowThreshold {
		t.Fatalf("err = %v, want ErrBelowThreshold", err)
	}
}
