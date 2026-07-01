// Package concentration sweeps funds from per-user deposit addresses into the
// account's hot wallet. Native coins sweep in one step; ERC20 tokens use a
// gas-station two-step (the hot wallet funds the deposit address with native
// coin first, then the deposit address sweeps the token). It reuses the Chain
// and Signer ports and the store.AddBalance ledger primitive.
package concentration

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"

	"github.com/wmh/custodial-wallet/internal/chainreg"
	"github.com/wmh/custodial-wallet/internal/coins"
	"github.com/wmh/custodial-wallet/internal/domain"
	"github.com/wmh/custodial-wallet/internal/port"
	"github.com/wmh/custodial-wallet/internal/store"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Service struct {
	db     *gorm.DB
	chains *chainreg.Registry
	signer port.Signer
	coins  *coins.Service

	nonceMu sync.Map // from-address -> *sync.Mutex
}

func NewService(db *gorm.DB, chains *chainreg.Registry, signer port.Signer, coins *coins.Service) *Service {
	return &Service{db: db, chains: chains, signer: signer, coins: coins}
}

var ErrBelowThreshold = errors.New("balance below concentration threshold")

// Sweep starts concentrating one deposit address's balance of a coin into the
// account's hot wallet. Returns the created concentration record.
func (s *Service) Sweep(ctx context.Context, accountID uint64, chainName, coinSymbol, fromAddr string) (store.Concentration, error) {
	chain, ok := s.chains.Get(chainName)
	if !ok {
		return store.Concentration{}, fmt.Errorf("unknown chain %q", chainName)
	}
	coin, err := s.coins.Get(ctx, chainName, coinSymbol)
	if err != nil {
		return store.Concentration{}, fmt.Errorf("coin %s/%s: %w", chainName, coinSymbol, err)
	}
	hot, err := s.pickHot(ctx, accountID, chainName)
	if err != nil {
		return store.Concentration{}, err
	}
	if fromAddr == hot {
		return store.Concentration{}, errors.New("cannot sweep the hot wallet itself")
	}
	avail, err := s.available(ctx, fromAddr, coinSymbol)
	if err != nil {
		return store.Concentration{}, err
	}
	if avail.Sign() <= 0 || avail.Cmp(bigOrZero(coin.MinConcentration)) < 0 {
		return store.Concentration{}, ErrBelowThreshold
	}

	if coin.ContractAddress == "" {
		return s.startNativeSweep(ctx, chain, accountID, coin, fromAddr, hot, avail)
	}
	// Solana SPL sweeps are a single tx with a separate fee payer (the gas/hot
	// wallet), so the empty deposit address needs no SOL — no gas-funding step.
	if s.chains.Kind(chainName) == "solana" {
		return s.startSolanaTokenSweep(ctx, chain, accountID, coin, fromAddr, hot, avail)
	}
	return s.startERC20Sweep(ctx, chain, accountID, coin, fromAddr, hot, avail)
}

// startSolanaTokenSweep sweeps an SPL token from the deposit address to the hot
// wallet in one tx, with the gas/fee wallet as fee payer (and ATA-rent payer).
// The deposit address only signs as the token authority; it spends no SOL.
func (s *Service) startSolanaTokenSweep(ctx context.Context, chain port.Chain, accountID uint64, coin store.Coin, from, hot string, availToken *big.Int) (store.Concentration, error) {
	gasWallet, err := s.pickGasWallet(ctx, accountID, chain.Name(), hot)
	if err != nil {
		return store.Concentration{}, err
	}
	// NOTE: broadcast precedes the row write (see reliable-broadcast note above).
	txHash, err := s.send(ctx, chain, from, hot, availToken, coin.ContractAddress, coin.Decimals, gasWallet)
	if err != nil {
		return store.Concentration{}, err
	}
	c := store.Concentration{
		AccountID: accountID, Chain: chain.Name(), Coin: coin.Symbol,
		FromAddr: from, ToAddr: hot, Amount: availToken.String(),
		GasWallet: gasWallet, SweepTx: txHash, Status: domain.ConcentrationSweeping,
	}
	if err := s.db.WithContext(ctx).Create(&c).Error; err != nil {
		return store.Concentration{}, fmt.Errorf("store concentration: %w", err)
	}
	return c, nil
}

// startNativeSweep sweeps (available - gas) of the native coin in one tx.
func (s *Service) startNativeSweep(ctx context.Context, chain port.Chain, accountID uint64, coin store.Coin, from, hot string, avail *big.Int) (store.Concentration, error) {
	fee, err := chain.EstimateTransferFee(ctx, port.TransferRequest{From: from, To: hot, AmountBase: avail, Decimals: coin.Decimals})
	if err != nil {
		return store.Concentration{}, fmt.Errorf("estimate fee: %w", err)
	}
	value := new(big.Int).Sub(avail, fee)
	if value.Sign() <= 0 {
		return store.Concentration{}, fmt.Errorf("balance %s below gas cost %s", avail, fee)
	}
	// NOTE: the sweep is broadcast before the concentration row is
	// created, so a crash in between would leave an untracked on-chain sweep. A
	// reliable design records the (deterministic) tx hash before broadcasting;
	// see docs/improvements.md (reliable broadcast).
	txHash, err := s.send(ctx, chain, from, hot, value, "", coin.Decimals, "")
	if err != nil {
		return store.Concentration{}, err
	}
	c := store.Concentration{
		AccountID: accountID, Chain: chain.Name(), Coin: coin.Symbol,
		FromAddr: from, ToAddr: hot, Amount: value.String(),
		SweepTx: txHash, Status: domain.ConcentrationSweeping,
	}
	if err := s.db.WithContext(ctx).Create(&c).Error; err != nil {
		return store.Concentration{}, fmt.Errorf("store concentration: %w", err)
	}
	return c, nil
}

// startERC20Sweep funds the deposit address with native gas from the hot wallet
// (step 1); the token sweep itself happens once the gas tx confirms (Advance).
func (s *Service) startERC20Sweep(ctx context.Context, chain port.Chain, accountID uint64, coin store.Coin, from, hot string, availToken *big.Int) (store.Concentration, error) {
	// Gas to fund = worst-case sweep fee with headroom (price may rise before step 2).
	sweepFee, err := chain.EstimateTransferFee(ctx, port.TransferRequest{
		From: from, To: hot, AmountBase: availToken, Contract: coin.ContractAddress, Decimals: coin.Decimals,
	})
	if err != nil {
		return store.Concentration{}, fmt.Errorf("estimate sweep fee: %w", err)
	}
	gasFund := new(big.Int).Mul(sweepFee, big.NewInt(2)) // 2x headroom

	// Step 1: the fee/gas wallet sends native gas to the deposit address.
	gasWallet, err := s.pickGasWallet(ctx, accountID, chain.Name(), hot)
	if err != nil {
		return store.Concentration{}, err
	}
	txHash, err := s.send(ctx, chain, gasWallet, from, gasFund, "", 18, "")
	if err != nil {
		return store.Concentration{}, fmt.Errorf("gas funding: %w", err)
	}
	c := store.Concentration{
		AccountID: accountID, Chain: chain.Name(), Coin: coin.Symbol,
		FromAddr: from, ToAddr: hot, Amount: availToken.String(),
		GasWallet: gasWallet, GasFundTx: txHash, GasFundAmount: gasFund.String(),
		Status: domain.ConcentrationGasFunding,
	}
	if err := s.db.WithContext(ctx).Create(&c).Error; err != nil {
		return store.Concentration{}, fmt.Errorf("store concentration: %w", err)
	}
	return c, nil
}

// settleGasFund confirms the gas-funding tx, moves native gas from hot to deposit
// in the ledger, and advances the state to gas_funded.
func (s *Service) settleGasFund(ctx context.Context, chain port.Chain, c *store.Concentration, head uint64) error {
	st, err := chain.TxStatus(ctx, c.GasFundTx)
	if err != nil || !st.Found {
		return err
	}
	if !st.Success {
		return s.markFailed(ctx, c, "gas-funding tx reverted on-chain")
	}
	if confirmations(head, st.BlockNumber) < s.chains.Confirmations(c.Chain) {
		return nil
	}
	native := s.nativeSymbol(ctx, c.Chain)
	gasFund := bigOrZero(c.GasFundAmount)
	fee := feeOrZero(st.Fee)

	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		cur, ok, err := lockConcentration(tx, c.ID)
		if err != nil || !ok || cur.Status != domain.ConcentrationGasFunding {
			return err // already advanced by a concurrent Advance
		}
		ref := func(reason string) store.LedgerRef {
			return store.LedgerRef{Reason: reason, RefType: "concentration", RefID: c.ID, TxHash: c.GasFundTx}
		}
		if native != "" {
			// the gas wallet pays the fund value + its gas; deposit receives the fund value.
			payer := c.GasWallet
			if payer == "" {
				payer = c.ToAddr // backward-compat for rows created before GasWallet existed
			}
			if err := store.AddBalance(tx, payer, c.Chain, native, new(big.Int).Neg(gasFund), nil, ref("gas_fund_out")); err != nil {
				return err
			}
			if fee.Sign() > 0 {
				if err := store.AddBalance(tx, payer, c.Chain, native, new(big.Int).Neg(fee), nil, ref("gas_fund_fee")); err != nil {
					return err
				}
			}
			if err := store.AddBalance(tx, c.FromAddr, c.Chain, native, gasFund, nil, ref("gas_fund_in")); err != nil {
				return err
			}
		}
		return tx.Model(c).Update("status", domain.ConcentrationGasFunded).Error
	})
}

// sendERC20Sweep broadcasts the token sweep (deposit -> hot) using the funded gas
// and advances the state to sweeping.
func (s *Service) sendERC20Sweep(ctx context.Context, chain port.Chain, c *store.Concentration) error {
	coin, err := s.coins.Get(ctx, c.Chain, c.Coin)
	if err != nil {
		return err
	}
	// Atomically claim this concentration (gas_funded -> sweeping) so only one
	// Advance broadcasts the sweep tx.
	res := s.db.WithContext(ctx).Model(&store.Concentration{}).
		Where("id = ? AND status = ?", c.ID, domain.ConcentrationGasFunded).
		Update("status", domain.ConcentrationSweeping)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return nil // claimed by another Advance
	}
	// NOTE: the token sweep is broadcast before sweep_tx is persisted;
	// a crash in between leaves the concentration in "sweeping" with no hash to
	// settle by. See docs/improvements.md (reliable broadcast).
	txHash, err := s.send(ctx, chain, c.FromAddr, c.ToAddr, bigOrZero(c.Amount), coin.ContractAddress, coin.Decimals, "")
	if err != nil {
		return s.markFailed(ctx, c, "send sweep: "+err.Error())
	}
	return s.db.WithContext(ctx).Model(c).Update("sweep_tx", txHash).Error
}

// Advance progresses every unfinished concentration on a chain against head.
func (s *Service) Advance(ctx context.Context, chainName string, head uint64) error {
	chain, ok := s.chains.Get(chainName)
	if !ok {
		return errors.New("unknown chain")
	}
	var cs []store.Concentration
	if err := s.db.WithContext(ctx).
		Where("chain = ? AND status IN ?", chainName,
			[]domain.ConcentrationStatus{domain.ConcentrationGasFunding, domain.ConcentrationGasFunded, domain.ConcentrationSweeping}).
		Find(&cs).Error; err != nil {
		return err
	}
	for i := range cs {
		if err := s.advanceOne(ctx, chain, &cs[i], head); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) advanceOne(ctx context.Context, chain port.Chain, c *store.Concentration, head uint64) error {
	switch c.Status {
	case domain.ConcentrationSweeping:
		return s.settleSweep(ctx, chain, c, head)
	case domain.ConcentrationGasFunding:
		return s.settleGasFund(ctx, chain, c, head)
	case domain.ConcentrationGasFunded:
		return s.sendERC20Sweep(ctx, chain, c)
	}
	return nil
}

// settleSweep confirms the sweep tx and moves the ledger: principal from deposit
// to hot, and the gas fee off the deposit address (native: same coin; ERC20: the
// native coin).
func (s *Service) settleSweep(ctx context.Context, chain port.Chain, c *store.Concentration, head uint64) error {
	st, err := chain.TxStatus(ctx, c.SweepTx)
	if err != nil || !st.Found {
		return err
	}
	if !st.Success {
		return s.markFailed(ctx, c, "sweep tx reverted on-chain")
	}
	if confirmations(head, st.BlockNumber) < s.chains.Confirmations(c.Chain) {
		return nil
	}
	coin, err := s.coins.Get(ctx, c.Chain, c.Coin)
	if err != nil {
		return err
	}
	amount := bigOrZero(c.Amount)
	fee := feeOrZero(st.Fee)
	native := s.nativeSymbol(ctx, c.Chain)

	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		cur, ok, err := lockConcentration(tx, c.ID)
		if err != nil || !ok || cur.Status != domain.ConcentrationSweeping {
			return err // already settled by a concurrent Advance
		}
		ref := func(reason string) store.LedgerRef {
			return store.LedgerRef{Reason: reason, RefType: "concentration", RefID: c.ID, TxHash: c.SweepTx}
		}
		// principal: deposit -> hot
		if err := store.AddBalance(tx, c.FromAddr, c.Chain, c.Coin, new(big.Int).Neg(amount), nil, ref("concentration_out")); err != nil {
			return err
		}
		if err := store.AddBalance(tx, c.ToAddr, c.Chain, c.Coin, amount, nil, ref("concentration_in")); err != nil {
			return err
		}
		// Gas fee, in the native coin. EVM: the deposit address pays its own
		// sweep gas (funded earlier for ERC20). Solana SPL: the separate fee
		// payer (gas/hot wallet) paid it, so debit there instead.
		feeCoin := c.Coin
		if coin.ContractAddress != "" {
			feeCoin = native
		}
		feePayer := c.FromAddr
		if coin.ContractAddress != "" && s.chains.Kind(c.Chain) == "solana" && c.GasWallet != "" {
			feePayer = c.GasWallet
		}
		if fee.Sign() > 0 && feeCoin != "" {
			if err := store.AddBalance(tx, feePayer, c.Chain, feeCoin, new(big.Int).Neg(fee), nil, ref("concentration_fee")); err != nil {
				return err
			}
		}
		return tx.Model(c).Update("status", domain.ConcentrationSuccess).Error
	})
}

func (s *Service) markFailed(ctx context.Context, c *store.Concentration, reason string) error {
	return s.db.WithContext(ctx).Model(c).
		Updates(map[string]any{"status": domain.ConcentrationFailed, "error_reason": reason}).Error
}

// SweepEligible sweeps every deposit address of an account on a chain whose
// available balance of the given coin meets the threshold. Returns the started
// concentrations; per-address errors (below threshold, dust) are skipped.
func (s *Service) SweepEligible(ctx context.Context, accountID uint64, chainName, coinSymbol string) ([]store.Concentration, error) {
	hot, err := s.pickHot(ctx, accountID, chainName)
	if err != nil {
		return nil, err
	}
	var addrs []string
	if err := s.db.WithContext(ctx).Model(&store.Address{}).
		Where("account_id = ? AND chain = ? AND type = ?", accountID, chainName, domain.AddressTypeDeposit).
		Pluck("address", &addrs).Error; err != nil {
		return nil, err
	}
	var started []store.Concentration
	for _, a := range addrs {
		if a == hot {
			continue
		}
		c, err := s.Sweep(ctx, accountID, chainName, coinSymbol, a)
		if errors.Is(err, ErrBelowThreshold) {
			continue
		}
		if err != nil {
			return started, fmt.Errorf("sweep %s: %w", a, err)
		}
		started = append(started, c)
	}
	return started, nil
}

// List returns recent concentrations for an account (for the console).
func (s *Service) List(ctx context.Context, accountID uint64) ([]store.Concentration, error) {
	var out []store.Concentration
	err := s.db.WithContext(ctx).Where("account_id = ?", accountID).
		Order("id desc").Limit(200).Find(&out).Error
	return out, err
}

// --- helpers ---

// send builds, signs and broadcasts a transfer from->to, serialised per from.
// feePayer (empty = from pays) names a separate fee payer (Solana); the tx may
// then require multiple signatures, which SignAll collects.
func (s *Service) send(ctx context.Context, chain port.Chain, from, to string, amount *big.Int, contract string, decimals uint8, feePayer string) (string, error) {
	unlock := s.lockNonce(from)
	defer unlock()
	unsigned, err := chain.BuildTransfer(ctx, port.TransferRequest{
		From: from, To: to, AmountBase: amount, Contract: contract, Decimals: decimals, FeePayer: feePayer,
	})
	if err != nil {
		return "", fmt.Errorf("build tx: %w", err)
	}
	sigs, err := port.SignAll(ctx, s.signer, unsigned)
	if err != nil {
		return "", fmt.Errorf("sign: %w", err)
	}
	txHash, err := chain.Broadcast(ctx, unsigned, sigs)
	if err != nil {
		return "", fmt.Errorf("broadcast: %w", err)
	}
	return txHash, nil
}

func (s *Service) pickHot(ctx context.Context, accountID uint64, chainName string) (string, error) {
	var addr store.Address
	err := s.db.WithContext(ctx).
		Where("account_id = ? AND chain = ? AND type = ?", accountID, chainName, domain.AddressTypeHot).
		Order("id").First(&addr).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", fmt.Errorf("no hot wallet for account %d on %s; create a type=hot address first", accountID, chainName)
	}
	if err != nil {
		return "", err
	}
	return addr.Address, nil
}

// pickGasWallet returns the account's dedicated fee wallet for the chain, or
// falls back to the hot wallet when no fee wallet exists.
func (s *Service) pickGasWallet(ctx context.Context, accountID uint64, chainName, hot string) (string, error) {
	var addr store.Address
	err := s.db.WithContext(ctx).
		Where("account_id = ? AND chain = ? AND type = ?", accountID, chainName, domain.AddressTypeFee).
		Order("id").First(&addr).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return hot, nil
	}
	if err != nil {
		return "", err
	}
	return addr.Address, nil
}

func (s *Service) available(ctx context.Context, address, coin string) (*big.Int, error) {
	var bal store.Balance
	err := s.db.WithContext(ctx).Where("address = ? AND coin = ?", address, coin).First(&bal).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return big.NewInt(0), nil
	}
	if err != nil {
		return nil, err
	}
	return new(big.Int).Sub(bigOrZero(bal.Amount), bigOrZero(bal.LockedAmount)), nil
}

func (s *Service) nativeSymbol(ctx context.Context, chainName string) string {
	c, err := s.coins.Native(ctx, chainName)
	if err != nil {
		return ""
	}
	return c.Symbol
}

func (s *Service) lockNonce(from string) func() {
	muAny, _ := s.nonceMu.LoadOrStore(from, &sync.Mutex{})
	mu := muAny.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func lockConcentration(tx *gorm.DB, id uint64) (store.Concentration, bool, error) {
	var c store.Concentration
	err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&c, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return store.Concentration{}, false, nil
	}
	return c, err == nil, err
}

func confirmations(head, block uint64) uint64 {
	if block == 0 || head < block {
		return 0
	}
	return head - block + 1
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

func feeOrZero(fee *big.Int) *big.Int {
	if fee == nil {
		return big.NewInt(0)
	}
	return fee
}
