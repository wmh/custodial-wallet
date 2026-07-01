// Package indexer scans chains for deposits and tracks withdrawal confirmations.
// Deposits are written through the DepositIngestor port (shared with external
// scanners); withdrawal settlement updates the ledger directly. It supports
// both a continuous cursor-driven loop and on-demand rescans of a single block
// or tx.
package indexer

import (
	"context"
	"errors"
	"log"
	"math/big"
	"time"

	"github.com/wmh/custodial-wallet/internal/chainreg"
	"github.com/wmh/custodial-wallet/internal/coins"
	"github.com/wmh/custodial-wallet/internal/domain"
	"github.com/wmh/custodial-wallet/internal/port"
	"github.com/wmh/custodial-wallet/internal/store"
	"github.com/wmh/custodial-wallet/internal/wallet"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Service struct {
	db       *gorm.DB
	chains   *chainreg.Registry
	wallet   *wallet.Service
	coins    *coins.Service
	ingestor port.DepositIngestor
	advancer Advancer
	notifier port.Notifier
}

// Advancer progresses unfinished concentrations; the indexer loop drives it.
type Advancer interface {
	Advance(ctx context.Context, chainName string, head uint64) error
}

func NewService(db *gorm.DB, chains *chainreg.Registry, w *wallet.Service, c *coins.Service, ing port.DepositIngestor) *Service {
	return &Service{db: db, chains: chains, wallet: w, coins: c, ingestor: ing, notifier: port.NopNotifier{}}
}

// SetAdvancer wires the concentration advancer (optional; called from app).
func (s *Service) SetAdvancer(a Advancer) { s.advancer = a }

// SetNotifier wires webhook notifications (optional).
func (s *Service) SetNotifier(n port.Notifier) { s.notifier = n }

// Ingestor exposes the deposit write-path for the internal ingest endpoints.
func (s *Service) Ingestor() port.DepositIngestor { return s.ingestor }

// ChainNames returns all configured chain names (for the admin console).
func (s *Service) ChainNames() []string { return s.chains.Names() }

// ChainInfos returns public per-chain metadata (name + explorer) for the console.
func (s *Service) ChainInfos() []chainreg.ChainInfo { return s.chains.List() }

// OnChainBalance reads the live on-chain balance of address for a coin
// (contract empty = native).
func (s *Service) OnChainBalance(ctx context.Context, chainName, address, contract string) (*big.Int, error) {
	chain, ok := s.chains.Get(chainName)
	if !ok {
		return nil, errors.New("unknown chain")
	}
	if contract == "" {
		return chain.NativeBalance(ctx, address)
	}
	return chain.TokenBalance(ctx, address, contract)
}

// Head returns the current head block of a chain.
func (s *Service) Head(ctx context.Context, chainName string) (uint64, error) {
	chain, ok := s.chains.Get(chainName)
	if !ok {
		return 0, errors.New("unknown chain")
	}
	return chain.LatestBlock(ctx)
}

// RescanBlock processes a single block: records deposits and updates their
// confirmations against the current head. Does not move the cursor. When
// reconcile is true, already-final rows are corrected to the freshly-scanned
// truth (delta-applied); otherwise it is insert-once / credit-once.
func (s *Service) RescanBlock(ctx context.Context, chainName string, number uint64, reconcile bool) error {
	chain, ok := s.chains.Get(chainName)
	if !ok {
		return errors.New("unknown chain")
	}
	head, err := chain.LatestBlock(ctx)
	if err != nil {
		return err
	}
	return s.processBlock(ctx, chain, number, head, reconcile)
}

// RescanTx processes a single tx: records any deposits in it and, if it backs a
// withdrawal, updates that withdrawal's confirmation/settlement. When reconcile
// is true, already-settled deposits/withdrawals are corrected (delta-applied).
func (s *Service) RescanTx(ctx context.Context, chainName, txHash string, reconcile bool) error {
	chain, ok := s.chains.Get(chainName)
	if !ok {
		return errors.New("unknown chain")
	}
	head, err := chain.LatestBlock(ctx)
	if err != nil {
		return err
	}
	watch, err := s.wallet.WatchedAddresses(ctx, chainName)
	if err != nil {
		return err
	}
	transfers, conf, err := chain.ScanTx(ctx, txHash, watch)
	if err != nil {
		return err
	}
	if conf.Found {
		for _, t := range transfers {
			if err := s.ingestTransfer(ctx, chainName, t, head, reconcile); err != nil {
				return err
			}
		}
	}
	if err := s.settleWithdrawalByTx(ctx, chain, chainName, txHash, head, reconcile); err != nil {
		return err
	}
	// The tx may also back a concentration sweep/gas-funding (settled by the
	// advancer, not the deposit/withdrawal paths above). Advance the chain's
	// pending concentrations so an operator rescan settles them too, instead of
	// having to wait for the continuous loop. Log-and-continue: a failure here
	// must not mask the rescan's primary result.
	if s.advancer != nil {
		if err := s.advancer.Advance(ctx, chainName, head); err != nil {
			log.Printf("[indexer] %s rescan-tx concentration advance error: %v", chainName, err)
		}
	}
	return nil
}

// Run drives the continuous scan loop for a chain until ctx is cancelled.
func (s *Service) Run(ctx context.Context, chainName string) error {
	chain, ok := s.chains.Get(chainName)
	if !ok {
		return errors.New("unknown chain")
	}
	poll := time.Duration(s.chains.PollInterval(chainName)) * time.Millisecond
	batch := s.chains.BlockBatch(chainName)
	log.Printf("[indexer] %s loop start (poll=%s batch=%d confs=%d)", chainName, poll, batch, s.chains.Confirmations(chainName))

	for {
		if err := s.tick(ctx, chain, chainName, batch); err != nil {
			log.Printf("[indexer] %s tick error: %v", chainName, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

func (s *Service) tick(ctx context.Context, chain port.Chain, chainName string, batch uint64) error {
	head, err := chain.LatestBlock(ctx)
	if err != nil {
		return err
	}
	cur, err := s.cursorOrInit(ctx, chainName, head)
	if err != nil {
		return err
	}
	if cur.LastScannedBlock < head {
		to := cur.LastScannedBlock + batch
		if to > head {
			to = head
		}
		for n := cur.LastScannedBlock + 1; n <= to; n++ {
			hash, parent, err := chain.BlockHeader(ctx, n)
			if err != nil {
				return err
			}
			// Empty hash = no block produced at this height (e.g. a Solana
			// skipped slot). Advance past it without scanning or reorg-checking,
			// preserving the last real block hash so parent-continuity still
			// chains across the gap.
			if hash == "" {
				if err := s.saveCursor(ctx, chainName, n, cur.LastBlockHash); err != nil {
					return err
				}
				cur.LastScannedBlock = n
				continue
			}
			// Reorg: the next block's parent no longer matches our scanned tip.
			if cur.LastBlockHash != "" && parent != cur.LastBlockHash {
				return s.handleReorg(ctx, chain, chainName, cur.LastScannedBlock)
			}
			if err := s.processBlock(ctx, chain, n, head, false); err != nil {
				return err
			}
			if err := s.saveCursor(ctx, chainName, n, hash); err != nil {
				return err
			}
			cur.LastScannedBlock, cur.LastBlockHash = n, hash
		}
	}
	// Refresh confirmations for outstanding deposits and withdrawals; reverse
	// any credited deposit whose tx was dropped by a reorg.
	s.refreshDeposits(ctx, chainName, head)
	s.reverseDroppedDeposits(ctx, chain, chainName, head)
	s.refreshWithdrawals(ctx, chain, chainName, head)
	if s.advancer != nil {
		if err := s.advancer.Advance(ctx, chainName, head); err != nil {
			log.Printf("[indexer] %s concentration advance error: %v", chainName, err)
		}
	}
	return nil
}

// processBlock records every watched transfer in a block and confirms it
// against head.
func (s *Service) processBlock(ctx context.Context, chain port.Chain, number, head uint64, reconcile bool) error {
	watch, err := s.wallet.WatchedAddresses(ctx, chain.Name())
	if err != nil {
		return err
	}
	if len(watch) == 0 {
		return nil
	}
	transfers, err := chain.ScanBlock(ctx, number, watch)
	if err != nil {
		return err
	}
	for _, t := range transfers {
		if err := s.ingestTransfer(ctx, chain.Name(), t, head, reconcile); err != nil {
			return err
		}
	}
	return nil
}

// ingestTransfer maps a chain transfer to a known coin and records+confirms it
// (or reconciles it to fresh truth when reconcile is set).
func (s *Service) ingestTransfer(ctx context.Context, chainName string, t port.Transfer, head uint64, reconcile bool) error {
	coin, err := s.coins.ByContract(ctx, chainName, t.Contract)
	if err != nil {
		return nil // unknown asset; ignore
	}
	ev := port.DepositEvent{
		Chain: chainName, Coin: coin.Symbol, BlockNumber: t.BlockNumber,
		TxHash: t.TxHash, LogIndex: t.LogIndex, From: t.From, To: t.To,
		AmountBase: t.AmountBase.String(),
	}
	confs := confirmations(head, t.BlockNumber)
	if reconcile {
		return s.ingestor.ReconcileDeposit(ctx, ev, confs)
	}
	if err := s.ingestor.RecordDeposit(ctx, ev); err != nil {
		return err
	}
	return s.ingestor.UpdateConfirmations(ctx, chainName, t.TxHash, t.LogIndex, confs)
}

// refreshDeposits advances confirmations for still-detected deposits.
func (s *Service) refreshDeposits(ctx context.Context, chainName string, head uint64) {
	var deps []store.Deposit
	if err := s.db.WithContext(ctx).
		Where("chain = ? AND status = ?", chainName, domain.DepositDetected).
		Find(&deps).Error; err != nil {
		return
	}
	for _, d := range deps {
		_ = s.ingestor.UpdateConfirmations(ctx, chainName, d.TxHash, d.LogIndex, confirmations(head, d.BlockNumber))
	}
}

// refreshWithdrawals settles sent withdrawals once confirmed (or marks failed).
func (s *Service) refreshWithdrawals(ctx context.Context, chain port.Chain, chainName string, head uint64) {
	var ws []store.Withdrawal
	if err := s.db.WithContext(ctx).
		Where("chain = ? AND status = ? AND tx_hash <> ''", chainName, domain.WithdrawSent).
		Find(&ws).Error; err != nil {
		return
	}
	for _, w := range ws {
		_ = s.settleWithdrawalByTx(ctx, chain, chainName, w.TxHash, head, false)
	}
}

// settleWithdrawalByTx checks a withdrawal's on-chain status and settles it.
// Normally it only acts on a still-"sent" withdrawal; with reconcile=true it
// also corrects an already-confirmed/failed one to the freshly-scanned truth
// (delta-applied, so re-running is safe).
func (s *Service) settleWithdrawalByTx(ctx context.Context, chain port.Chain, chainName, txHash string, head uint64, reconcile bool) error {
	var w store.Withdrawal
	err := s.db.WithContext(ctx).Where("chain = ? AND tx_hash = ?", chainName, txHash).First(&w).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	firstTime := w.Status == domain.WithdrawSent
	if !firstTime && !reconcile {
		return nil // already settled; only correct under reconcile
	}
	st, err := chain.TxStatus(ctx, txHash)
	if err != nil || !st.Found {
		return err
	}
	confs := confirmations(head, st.BlockNumber)

	// Target ledger effect derived from on-chain truth.
	targetPrincipal := big.NewInt(0)
	targetFee := feeOrZero(st.Fee)
	var finalStatus domain.WithdrawStatus
	reason := ""
	switch {
	case !st.Success:
		finalStatus = domain.WithdrawFailed
		reason = "tx reverted on-chain"
	case confs >= s.chains.Confirmations(chainName):
		finalStatus = domain.WithdrawConfirmed
		targetPrincipal = bigOrZero(w.Amount)
	default:
		// Mined, success, but not enough confirmations yet: progress only.
		if firstTime {
			s.db.WithContext(ctx).Model(&store.Transaction{}).Where("tx_hash = ?", txHash).
				Updates(map[string]any{"block_number": st.BlockNumber, "confirmations": confs})
		}
		return nil
	}
	return s.applyWithdrawalLedger(ctx, &w, chainName, st, confs, finalStatus, targetPrincipal, targetFee, firstTime, reason)
}

// applyWithdrawalLedger reconciles the balance to the target settlement effect by
// applying only the delta versus what was already applied. "Already applied" is
// read from existing state — principal from the withdrawal status, fee from the
// transaction's recorded fee_paid — so no extra bookkeeping columns are needed
// and the operation is idempotent (re-running yields zero delta).
func (s *Service) applyWithdrawalLedger(ctx context.Context, w *store.Withdrawal, chainName string, st port.TxConfirmation, confs uint64, finalStatus domain.WithdrawStatus, targetPrincipal, targetFee *big.Int, firstTime bool, reason string) error {
	native := s.nativeSymbol(ctx, chainName)
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// What has already been applied to the ledger for this withdrawal.
		appliedPrincipal := big.NewInt(0)
		if w.Status == domain.WithdrawConfirmed {
			appliedPrincipal = bigOrZero(w.Amount)
		}
		appliedFee := big.NewInt(0)
		var trx store.Transaction
		if err := tx.Where("tx_hash = ?", w.TxHash).First(&trx).Error; err == nil {
			appliedFee = bigOrZero(trx.FeePaid)
		}

		pDelta := new(big.Int).Sub(targetPrincipal, appliedPrincipal)
		fDelta := new(big.Int).Sub(targetFee, appliedFee)

		// Principal: debit pDelta from the coin balance; on the first settlement
		// also release the whole lock. (When the coin is native, the fee debit
		// below lands on the same row, netting to value+fee.)
		var lockDelta *big.Int
		if firstTime {
			lockDelta = new(big.Int).Neg(bigOrZero(w.Amount))
		}
		if pDelta.Sign() != 0 || lockDelta != nil {
			if err := store.AddBalance(tx, w.FromAddr, w.Chain, w.Coin,
				new(big.Int).Neg(pDelta), lockDelta,
				store.LedgerRef{Reason: principalReason(firstTime), RefType: "withdrawal", RefID: w.ID, TxHash: w.TxHash}); err != nil {
				return err
			}
		}
		// Fee: debit fDelta from the native balance.
		if fDelta.Sign() != 0 && native != "" {
			if err := store.AddBalance(tx, w.FromAddr, w.Chain, native,
				new(big.Int).Neg(fDelta), nil,
				store.LedgerRef{Reason: feeReason(firstTime), RefType: "withdrawal", RefID: w.ID, TxHash: w.TxHash}); err != nil {
				return err
			}
		}

		txStatus := domain.TxConfirmed
		if finalStatus == domain.WithdrawFailed {
			txStatus = domain.TxFailed
		}
		if err := tx.Model(&store.Transaction{}).Where("tx_hash = ?", w.TxHash).
			Updates(map[string]any{
				"status": txStatus, "block_number": st.BlockNumber,
				"confirmations": confs, "gas_used": st.GasUsed, "fee_paid": targetFee.String(),
			}).Error; err != nil {
			return err
		}
		upd := map[string]any{"status": finalStatus}
		if reason != "" {
			upd["error_reason"] = reason
		}
		return tx.Model(w).Updates(upd).Error
	})
	if err == nil {
		w.Status = finalStatus
		w.ErrorReason = reason
		evType := "withdrawal.confirmed"
		if finalStatus == domain.WithdrawFailed {
			evType = "withdrawal.failed"
		}
		s.notifier.Notify(port.WebhookEvent{
			Type: evType, AccountID: w.AccountID, RefType: "withdrawal", RefID: w.ID,
			Payload: map[string]any{
				"client_withdraw_id": w.ClientWithdrawID, "coin": w.Coin, "amount_base": w.Amount,
				"to": w.ToAddr, "status": finalStatus, "tx_hash": w.TxHash,
			},
		})
	}
	return err
}

// nativeSymbol returns the chain's native coin symbol (empty if not configured).
func (s *Service) nativeSymbol(ctx context.Context, chainName string) string {
	c, err := s.coins.Native(ctx, chainName)
	if err != nil {
		return ""
	}
	return c.Symbol
}

func principalReason(firstTime bool) string {
	if firstTime {
		return "withdraw_settle"
	}
	return "withdraw_reconcile"
}

func feeReason(firstTime bool) string {
	if firstTime {
		return "withdraw_fee"
	}
	return "withdraw_reconcile_fee"
}

func feeOrZero(fee *big.Int) *big.Int {
	if fee == nil {
		return big.NewInt(0)
	}
	return fee
}

// --- cursor ---

func (s *Service) cursorOrInit(ctx context.Context, chainName string, head uint64) (store.ScanCursor, error) {
	var cur store.ScanCursor
	err := s.db.WithContext(ctx).Where("chain = ?", chainName).First(&cur).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		start := s.chains.StartBlock(chainName)
		init := head // default: only scan new blocks
		if start > 0 {
			init = start - 1
		}
		cur = store.ScanCursor{Chain: chainName, LastScannedBlock: init}
		if err := s.db.WithContext(ctx).Create(&cur).Error; err != nil {
			return store.ScanCursor{}, err
		}
		return cur, nil
	}
	if err != nil {
		return store.ScanCursor{}, err
	}
	return cur, nil
}

func (s *Service) saveCursor(ctx context.Context, chainName string, n uint64, hash string) error {
	return s.db.WithContext(ctx).Model(&store.ScanCursor{}).
		Where("chain = ?", chainName).
		Updates(map[string]any{"last_scanned_block": n, "last_block_hash": hash}).Error
}

// handleReorg rolls the cursor back by reorg_depth and re-anchors to the
// canonical block hash there; the next ticks re-scan the canonical chain.
func (s *Service) handleReorg(ctx context.Context, chain port.Chain, chainName string, tip uint64) error {
	depth := s.chains.ReorgDepth(chainName)
	rollback := uint64(0)
	if tip > depth {
		rollback = tip - depth
	}
	if start := s.chains.StartBlock(chainName); start > 0 && rollback < start-1 {
		rollback = start - 1
	}
	hash, _, err := chain.BlockHeader(ctx, rollback)
	if err != nil {
		return err
	}
	log.Printf("[indexer] %s reorg detected at tip %d; rolling back to %d", chainName, tip, rollback)
	return s.saveCursor(ctx, chainName, rollback, hash)
}

// reverseDroppedDeposits re-verifies recently-confirmed deposits: if a credited
// deposit's tx is no longer on-chain (dropped by a reorg) it reverses the
// credit; if the tx moved to another block it updates the recorded block.
//
// Known gap: the symmetric case for *withdrawals* — a settled
// withdrawal whose tx is dropped by a reorg — is not yet reversed here.
// Reversing a delta-settled withdrawal is non-trivial; see docs/improvements.md.
func (s *Service) reverseDroppedDeposits(ctx context.Context, chain port.Chain, chainName string, head uint64) {
	depth := s.chains.ReorgDepth(chainName)
	minBlock := uint64(0)
	if head > depth {
		minBlock = head - depth
	}
	var deps []store.Deposit
	if err := s.db.WithContext(ctx).
		Where("chain = ? AND status = ? AND block_number >= ?", chainName, domain.DepositConfirmed, minBlock).
		Find(&deps).Error; err != nil {
		return
	}
	for _, d := range deps {
		st, err := chain.TxStatus(ctx, d.TxHash)
		if err != nil {
			continue
		}
		if !st.Found {
			_ = s.reverseDeposit(ctx, d)
		} else if st.BlockNumber != d.BlockNumber {
			s.db.WithContext(ctx).Model(&store.Deposit{}).Where("id = ?", d.ID).
				Update("block_number", st.BlockNumber)
		}
	}
}

// reverseDeposit debits a reorged-out deposit's credit and marks it failed (once).
func (s *Service) reverseDeposit(ctx context.Context, d store.Deposit) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var cur store.Deposit
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&cur, d.ID).Error; err != nil {
			return err
		}
		if cur.Status != domain.DepositConfirmed {
			return nil // already handled
		}
		if err := store.AddBalance(tx, cur.ToAddr, cur.Chain, cur.Coin,
			new(big.Int).Neg(bigOrZero(cur.Amount)), nil,
			store.LedgerRef{Reason: "deposit_reorg", RefType: "deposit", RefID: cur.ID, TxHash: cur.TxHash}); err != nil {
			return err
		}
		return tx.Model(&cur).Update("status", domain.DepositFailed).Error
	})
}

// --- helpers ---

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
