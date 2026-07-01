// Package withdraw orchestrates the outbound flow: idempotency, balance lock,
// risk evaluation, signing (via the Signer port) and broadcast (via the Chain
// port). It is deliberately chain-agnostic; EVM specifics live behind the ports.
package withdraw

import (
	"context"
	"errors"
	"fmt"
	"log"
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
	db       *gorm.DB
	chains   *chainreg.Registry
	signer   port.Signer
	risk     port.RiskEngine
	coins    *coins.Service
	notifier port.Notifier

	// nonceMu serialises build+broadcast per from-address so concurrent
	// withdrawals don't reuse a nonce (single-instance; see docs/improvements for HA).
	nonceMu sync.Map // from-address -> *sync.Mutex
}

func NewService(db *gorm.DB, chains *chainreg.Registry, signer port.Signer, risk port.RiskEngine, coins *coins.Service) *Service {
	return &Service{db: db, chains: chains, signer: signer, risk: risk, coins: coins, notifier: port.NopNotifier{}}
}

// SetNotifier wires webhook notifications (optional).
func (s *Service) SetNotifier(n port.Notifier) { s.notifier = n }

// notify emits a withdrawal webhook event.
func (s *Service) notify(w *store.Withdrawal, eventType string) {
	s.notifier.Notify(port.WebhookEvent{
		Type: eventType, AccountID: w.AccountID, RefType: "withdrawal", RefID: w.ID,
		Payload: map[string]any{
			"client_withdraw_id": w.ClientWithdrawID, "coin": w.Coin, "amount_base": w.Amount,
			"to": w.ToAddr, "status": w.Status, "tx_hash": w.TxHash, "sign_method": w.SignMethod,
			"error_reason": w.ErrorReason,
		},
	})
}

// Request is an integrator withdrawal request. Amount is human-readable.
type Request struct {
	ClientWithdrawID string
	Chain            string
	Coin             string
	From             string // optional; auto-selected if empty
	To               string
	Amount           string // human units
}

var ErrInsufficientBalance = errors.New("insufficient balance")

// Create processes a withdrawal idempotently and returns the resulting record.
func (s *Service) Create(ctx context.Context, accountID uint64, req Request) (store.Withdrawal, error) {
	chain, ok := s.chains.Get(req.Chain)
	if !ok {
		return store.Withdrawal{}, fmt.Errorf("unknown chain %q", req.Chain)
	}
	coin, err := s.coins.Get(ctx, req.Chain, req.Coin)
	if err != nil {
		return store.Withdrawal{}, fmt.Errorf("coin %s/%s: %w", req.Chain, req.Coin, err)
	}
	if !coin.CanWithdraw {
		return store.Withdrawal{}, fmt.Errorf("coin %s not withdrawable", req.Coin)
	}
	amountBase, err := store.HumanToBase(req.Amount, coin.Decimals)
	if err != nil {
		return store.Withdrawal{}, err
	}
	if amountBase.Sign() <= 0 {
		return store.Withdrawal{}, errors.New("amount must be positive")
	}
	if !chain.ValidateAddress(req.To) {
		return store.Withdrawal{}, fmt.Errorf("invalid destination address %q", req.To)
	}

	// Idempotency: return the existing record for a repeated client_withdraw_id.
	var existing store.Withdrawal
	err = s.db.WithContext(ctx).
		Where("account_id = ? AND client_withdraw_id = ?", accountID, req.ClientWithdrawID).
		First(&existing).Error
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return store.Withdrawal{}, err
	}

	// Pick and lock a funded source address.
	from, err := s.reserveBalance(ctx, accountID, req, coin, amountBase)
	if err != nil {
		return store.Withdrawal{}, err
	}

	w := store.Withdrawal{
		AccountID:        accountID,
		ClientWithdrawID: req.ClientWithdrawID,
		Chain:            req.Chain,
		Coin:             req.Coin,
		FromAddr:         from,
		ToAddr:           req.To,
		Amount:           amountBase.String(),
		Status:           domain.WithdrawPending,
	}
	if err := s.db.WithContext(ctx).Create(&w).Error; err != nil {
		s.releaseBalance(ctx, from, req.Chain, req.Coin, amountBase) // best-effort unlock
		return store.Withdrawal{}, fmt.Errorf("create withdrawal: %w", err)
	}

	// Risk evaluation decides the signing method.
	decision, err := s.risk.Evaluate(ctx, port.WithdrawIntent{
		AccountID: accountID, Chain: req.Chain, Coin: req.Coin,
		From: from, To: req.To, AmountBase: amountBase,
	})
	if err != nil {
		return s.fail(ctx, &w, amountBase, fmt.Sprintf("risk error: %v", err))
	}
	w.SignMethod = decision.SignMethod
	if !decision.Approved {
		return s.fail(ctx, &w, amountBase, "rejected by risk: "+decision.Reason)
	}

	// Internal transfer: when the destination is another address of the SAME
	// account, no on-chain tx (and no gas) is needed — move the balance on the
	// books. Net of total custody is unchanged.
	internal, err := s.isInternalDestination(ctx, accountID, req.Chain, req.To)
	if err != nil {
		return s.fail(ctx, &w, amountBase, "internal check: "+err.Error())
	}
	if internal {
		return s.settleInternal(ctx, &w, amountBase)
	}

	if decision.SignMethod != domain.SignAuto {
		// Manual / multi-sig signing is not yet implemented: leave pending.
		s.db.WithContext(ctx).Model(&w).Updates(map[string]any{"sign_method": w.SignMethod})
		return w, nil
	}

	return s.signAndBroadcast(ctx, chain, &w, coin, amountBase)
}

// isInternalDestination reports whether `to` is another address owned by the
// same account on the chain (so the transfer can be book-only).
func (s *Service) isInternalDestination(ctx context.Context, accountID uint64, chain, to string) (bool, error) {
	var n int64
	err := s.db.WithContext(ctx).Model(&store.Address{}).
		Where("account_id = ? AND chain = ? AND address = ?", accountID, chain, to).
		Count(&n).Error
	return n > 0, err
}

// settleInternal performs a book-only transfer: release+debit the source,
// credit the destination, and mark the withdrawal settled. No chain tx, no gas.
func (s *Service) settleInternal(ctx context.Context, w *store.Withdrawal, amountBase *big.Int) (store.Withdrawal, error) {
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// source: debit principal and release the lock taken at reserve time.
		if err := store.AddBalance(tx, w.FromAddr, w.Chain, w.Coin,
			new(big.Int).Neg(amountBase), new(big.Int).Neg(amountBase),
			store.LedgerRef{Reason: "internal_out", RefType: "withdrawal", RefID: w.ID}); err != nil {
			return err
		}
		// destination: credit principal.
		if err := store.AddBalance(tx, w.ToAddr, w.Chain, w.Coin,
			amountBase, nil,
			store.LedgerRef{Reason: "internal_in", RefType: "withdrawal", RefID: w.ID}); err != nil {
			return err
		}
		return tx.Model(w).Updates(map[string]any{
			"status": domain.WithdrawConfirmed, "sign_method": domain.SignInternal,
		}).Error
	})
	if err != nil {
		return store.Withdrawal{}, fmt.Errorf("internal transfer: %w", err)
	}
	w.Status = domain.WithdrawConfirmed
	w.SignMethod = domain.SignInternal
	s.notify(w, "withdrawal.internal")
	return *w, nil
}

// signAndBroadcast builds, signs and broadcasts the tx, serialised per from-address.
func (s *Service) signAndBroadcast(ctx context.Context, chain port.Chain, w *store.Withdrawal, coin store.Coin, amountBase *big.Int) (store.Withdrawal, error) {
	unlock := s.lockNonce(w.FromAddr)
	defer unlock()

	// Pre-check the source has enough native coin for gas (and value, if native),
	// to fail fast with a clear reason instead of a broadcast rejection. If the
	// estimate/balance read fails (e.g. RPC blip) we log and continue: BuildTransfer
	// will surface the RPC error, and the node rejects an underfunded tx before any
	// funds move — so the pre-check is an optimisation, never a safety boundary.
	req := port.TransferRequest{From: w.FromAddr, To: w.ToAddr, AmountBase: amountBase, Contract: coin.ContractAddress, Decimals: coin.Decimals}
	if fee, err := chain.EstimateTransferFee(ctx, req); err != nil {
		log.Printf("[withdraw] gas pre-check skipped for %s: estimate fee: %v", w.FromAddr, err)
	} else {
		need := new(big.Int).Set(fee)
		if coin.ContractAddress == "" {
			need.Add(need, amountBase) // native: gas + value both come from native balance
		}
		if nb, err := chain.NativeBalance(ctx, w.FromAddr); err != nil {
			log.Printf("[withdraw] gas pre-check skipped for %s: native balance: %v", w.FromAddr, err)
		} else if nb.Cmp(need) < 0 {
			return s.fail(ctx, w, amountBase, fmt.Sprintf("insufficient native balance for gas: have %s need %s", nb, need))
		}
	}

	unsigned, err := chain.BuildTransfer(ctx, req)
	if err != nil {
		return s.fail(ctx, w, amountBase, "build tx: "+err.Error())
	}
	sigs, err := port.SignAll(ctx, s.signer, unsigned)
	if err != nil {
		return s.fail(ctx, w, amountBase, "sign: "+err.Error())
	}
	// NOTE: the tx is broadcast before the DB record is written, so a
	// crash between Broadcast and the Create/Update below would leave an untracked
	// on-chain tx. A reliable design persists the (deterministic) signed-tx hash
	// before broadcasting and reconciles by it; see docs/improvements.md.
	txHash, err := chain.Broadcast(ctx, unsigned, sigs)
	if err != nil {
		return s.fail(ctx, w, amountBase, "broadcast: "+err.Error())
	}

	head, _ := chain.LatestBlock(ctx) // best-effort; for stuck-tx detection
	meta := unsigned.Meta()
	tx := store.Transaction{
		WithdrawalID: w.ID, Chain: w.Chain, FromAddr: w.FromAddr, ToAddr: meta.To,
		Nonce: meta.Nonce, GasLimit: meta.GasLimit, GasFeeCap: meta.GasFeeCap,
		GasTipCap: meta.GasTipCap, Value: meta.Value, InputData: meta.Data,
		TxHash: txHash, Status: domain.TxSent, BroadcastBlock: head,
	}
	if err := s.db.WithContext(ctx).Create(&tx).Error; err != nil {
		return store.Withdrawal{}, fmt.Errorf("store tx: %w", err)
	}
	s.db.WithContext(ctx).Model(w).Updates(map[string]any{
		"status": domain.WithdrawSent, "tx_hash": txHash, "sign_method": domain.SignAuto,
	})
	w.Status = domain.WithdrawSent
	w.TxHash = txHash
	w.SignMethod = domain.SignAuto
	s.notify(w, "withdrawal.sent")
	return *w, nil
}

func (s *Service) Get(ctx context.Context, accountID, id uint64) (store.Withdrawal, error) {
	var w store.Withdrawal
	err := s.db.WithContext(ctx).Where("account_id = ? AND id = ?", accountID, id).First(&w).Error
	return w, err
}

// List returns recent withdrawals for an account (for the admin console).
func (s *Service) List(ctx context.Context, accountID uint64) ([]store.Withdrawal, error) {
	var out []store.Withdrawal
	err := s.db.WithContext(ctx).Where("account_id = ?", accountID).
		Order("id desc").Limit(200).Find(&out).Error
	return out, err
}

// Bump replaces a stuck withdrawal's transaction (same nonce, +25% fees) and
// rebroadcasts it (replace-by-fee). The withdrawal stays "sent" and the indexer
// settles it on the new tx hash.
func (s *Service) Bump(ctx context.Context, accountID, withdrawalID uint64) (store.Withdrawal, error) {
	var w store.Withdrawal
	if err := s.db.WithContext(ctx).Where("account_id = ? AND id = ?", accountID, withdrawalID).First(&w).Error; err != nil {
		return store.Withdrawal{}, err
	}
	if w.Status != domain.WithdrawSent {
		return store.Withdrawal{}, fmt.Errorf("withdrawal not in 'sent' state (is %q)", w.Status)
	}
	// RBF (same-nonce, higher-fee replacement) is EVM-specific. Solana has no
	// nonce/RBF: a stuck tx is one whose blockhash expired and was dropped, so
	// the remedy is to rebuild and resend, not bump.
	if k := s.chains.Kind(w.Chain); k != "evm" {
		return store.Withdrawal{}, fmt.Errorf("fee bump not supported on %s (kind %q)", w.Chain, k)
	}
	tx, ok := s.Transaction(ctx, w.ID)
	if !ok {
		return store.Withdrawal{}, errors.New("no transaction to bump")
	}
	chain, ok := s.chains.Get(w.Chain)
	if !ok {
		return store.Withdrawal{}, fmt.Errorf("unknown chain %q", w.Chain)
	}
	coin, err := s.coins.Get(ctx, w.Chain, w.Coin)
	if err != nil {
		return store.Withdrawal{}, err
	}

	unlock := s.lockNonce(w.FromAddr)
	defer unlock()

	nonce := tx.Nonce
	unsigned, err := chain.BuildTransfer(ctx, port.TransferRequest{
		From: w.FromAddr, To: w.ToAddr, AmountBase: mustBig(w.Amount),
		Contract: coin.ContractAddress, Decimals: coin.Decimals,
		Nonce:        &nonce,
		MinGasFeeCap: bump125(tx.GasFeeCap),
		MinGasTipCap: bump125(tx.GasTipCap),
	})
	if err != nil {
		return store.Withdrawal{}, fmt.Errorf("rebuild: %w", err)
	}
	sigs, err := port.SignAll(ctx, s.signer, unsigned)
	if err != nil {
		return store.Withdrawal{}, fmt.Errorf("sign: %w", err)
	}
	// NOTE: rebroadcast precedes the tx_hash update below; a crash in
	// between leaves the bumped tx untracked (the indexer still watches the old
	// hash). See docs/improvements.md (reliable broadcast).
	newHash, err := chain.Broadcast(ctx, unsigned, sigs)
	if err != nil {
		return store.Withdrawal{}, fmt.Errorf("rebroadcast: %w", err)
	}

	head, _ := chain.LatestBlock(ctx)
	meta := unsigned.Meta()
	s.db.WithContext(ctx).Model(&store.Transaction{}).Where("id = ?", tx.ID).Updates(map[string]any{
		"tx_hash": newHash, "gas_fee_cap": meta.GasFeeCap, "gas_tip_cap": meta.GasTipCap,
		"broadcast_block": head,
	})
	s.db.WithContext(ctx).Model(&w).Update("tx_hash", newHash)
	w.TxHash = newHash
	return w, nil
}

// ListStuck returns "sent" withdrawals on a chain whose tx has not progressed
// within `threshold` blocks since broadcast (candidates for a fee bump).
func (s *Service) ListStuck(ctx context.Context, chain string, head, threshold uint64) ([]store.Withdrawal, error) {
	var ws []store.Withdrawal
	cutoff := uint64(0)
	if head > threshold {
		cutoff = head - threshold
	}
	err := s.db.WithContext(ctx).
		Joins("JOIN transactions t ON t.withdrawal_id = withdrawals.id").
		Where("withdrawals.chain = ? AND withdrawals.status = ? AND t.broadcast_block > 0 AND t.broadcast_block <= ?",
			chain, domain.WithdrawSent, cutoff).
		Find(&ws).Error
	return ws, err
}

// bump125 returns ceil(v * 1.25) as a *big.Int (min replacement fee bump), nil if v empty.
func bump125(v string) *big.Int {
	n := mustBig(v)
	if n.Sign() == 0 {
		return nil
	}
	return new(big.Int).Div(new(big.Int).Mul(n, big.NewInt(125)), big.NewInt(100))
}

// Transaction returns the on-chain transaction backing a withdrawal, if any.
func (s *Service) Transaction(ctx context.Context, withdrawalID uint64) (store.Transaction, bool) {
	var tx store.Transaction
	err := s.db.WithContext(ctx).Where("withdrawal_id = ?", withdrawalID).First(&tx).Error
	if err != nil {
		return store.Transaction{}, false
	}
	return tx, true
}

// reserveBalance selects a source address (req.From or any owned funded address)
// and atomically locks the amount. Returns the chosen from-address.
func (s *Service) reserveBalance(ctx context.Context, accountID uint64, req Request, coin store.Coin, amountBase *big.Int) (string, error) {
	var from string
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Candidate addresses: the requested one (if owned) or all owned on chain.
		// fee wallets are excluded — they only hold operational gas and must never
		// be a customer-withdrawal source (a production deployment may further
		// restrict this to hot wallets only and route deposits via concentration).
		var addrs []string
		q := tx.Model(&store.Address{}).
			Where("account_id = ? AND chain = ? AND type <> ?", accountID, req.Chain, domain.AddressTypeFee)
		if req.From != "" {
			q = q.Where("address = ?", req.From)
		}
		if err := q.Pluck("address", &addrs).Error; err != nil {
			return err
		}
		if len(addrs) == 0 {
			return errors.New("no eligible source address owned by account")
		}

		for _, a := range addrs {
			var bal store.Balance
			err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
				Where("address = ? AND coin = ?", a, req.Coin).First(&bal).Error
			if errors.Is(err, gorm.ErrRecordNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			available := new(big.Int).Sub(mustBig(bal.Amount), mustBig(bal.LockedAmount))
			if available.Cmp(amountBase) >= 0 {
				if err := store.AddBalance(tx, a, req.Chain, req.Coin, nil, amountBase,
					store.LedgerRef{Reason: "withdraw_reserve", RefType: "withdrawal"}); err != nil {
					return err
				}
				from = a
				return nil
			}
		}
		return ErrInsufficientBalance
	})
	if err != nil {
		return "", err
	}
	return from, nil
}

func (s *Service) releaseBalance(ctx context.Context, address, chain, coin string, amountBase *big.Int) {
	s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return store.AddBalance(tx, address, chain, coin, nil, new(big.Int).Neg(amountBase),
			store.LedgerRef{Reason: "withdraw_release", RefType: "withdrawal"})
	})
}

func (s *Service) fail(ctx context.Context, w *store.Withdrawal, amountBase *big.Int, reason string) (store.Withdrawal, error) {
	// Release the lock and mark the withdrawal failed atomically, so we never end
	// up with funds unlocked but the row still pending (or vice versa).
	if err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := store.AddBalance(tx, w.FromAddr, w.Chain, w.Coin, nil, new(big.Int).Neg(amountBase),
			store.LedgerRef{Reason: "withdraw_release", RefType: "withdrawal", RefID: w.ID}); err != nil {
			return err
		}
		return tx.Model(w).Updates(map[string]any{
			"status": domain.WithdrawFailed, "error_reason": reason, "sign_method": w.SignMethod,
		}).Error
	}); err != nil {
		return store.Withdrawal{}, fmt.Errorf("withdrawal failed (%s); rollback error: %w", reason, err)
	}
	w.Status = domain.WithdrawFailed
	w.ErrorReason = reason
	s.notify(w, "withdrawal.failed")
	return *w, fmt.Errorf("withdrawal failed: %s", reason)
}

func (s *Service) lockNonce(from string) func() {
	muAny, _ := s.nonceMu.LoadOrStore(from, &sync.Mutex{})
	mu := muAny.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func mustBig(s string) *big.Int {
	if s == "" {
		return big.NewInt(0)
	}
	n, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return big.NewInt(0)
	}
	return n
}
