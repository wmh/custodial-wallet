// Package solana implements port.Chain for Solana via gagliardetto/solana-go.
// It handles native SOL and SPL token transfers (deriving associated token
// accounts and creating the recipient's ATA when missing), a separate fee
// payer (multi-signer transactions, e.g. sweeps), and block/tx scanning for the
// indexer. Keys live in the Signer; this adapter only builds, broadcasts and
// queries.
package solana

import (
	"context"
	"fmt"
	"math/big"
	"strings"

	sol "github.com/gagliardetto/solana-go"
	ata "github.com/gagliardetto/solana-go/programs/associated-token-account"
	"github.com/gagliardetto/solana-go/programs/system"
	"github.com/gagliardetto/solana-go/programs/token"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/wmh/custodial-wallet/internal/port"
)

// ataRentLamports is the rent-exempt minimum for a 165-byte SPL token account,
// paid by the fee payer when creating a recipient's ATA. ~0.00203928 SOL.
const ataRentLamports = 2_039_280

// lamportsPerSignature is Solana's base fee per signature.
const lamportsPerSignature = 5000

// Chain is a Solana port.Chain implementation.
type Chain struct {
	name       string
	client     *rpc.Client
	commitment rpc.CommitmentType
}

var _ port.Chain = (*Chain)(nil)

// New dials the RPC endpoint. commitment defaults to "finalized" (no reorgs),
// which is what the indexer scans at.
func New(name, endpoint, commitment string) (*Chain, error) {
	if endpoint == "" {
		return nil, fmt.Errorf("chain %s: empty rpc endpoint", name)
	}
	c := rpc.CommitmentType(commitment)
	if c == "" {
		c = rpc.CommitmentFinalized
	}
	return &Chain{name: name, client: rpc.New(endpoint), commitment: c}, nil
}

func (c *Chain) Name() string { return c.name }

// --- build / sign / broadcast ---

// BuildTransfer assembles an unsigned SOL or SPL transfer. For SPL it derives
// the sender/recipient ATAs and prepends a create-ATA instruction when the
// recipient's ATA does not yet exist (rent paid by the fee payer).
func (c *Chain) BuildTransfer(ctx context.Context, req port.TransferRequest) (port.UnsignedTx, error) {
	utx, _, err := c.build(ctx, req)
	return utx, err
}

// build returns the unsigned tx plus whether a create-ATA instruction was added
// (so EstimateTransferFee can add the rent cost).
func (c *Chain) build(ctx context.Context, req port.TransferRequest) (*unsignedTx, bool, error) {
	from, err := sol.PublicKeyFromBase58(req.From)
	if err != nil {
		return nil, false, fmt.Errorf("from address: %w", err)
	}
	feePayer := from
	if req.FeePayer != "" {
		feePayer, err = sol.PublicKeyFromBase58(req.FeePayer)
		if err != nil {
			return nil, false, fmt.Errorf("fee payer address: %w", err)
		}
	}
	if req.AmountBase == nil || !req.AmountBase.IsUint64() {
		return nil, false, fmt.Errorf("amount out of range for u64: %v", req.AmountBase)
	}
	amount := req.AmountBase.Uint64()

	to, err := sol.PublicKeyFromBase58(req.To)
	if err != nil {
		return nil, false, fmt.Errorf("to address: %w", err)
	}

	var instrs []sol.Instruction
	ataCreated := false
	if req.Contract == "" {
		instrs = append(instrs, system.NewTransferInstruction(amount, from, to).Build())
	} else {
		mint, err := sol.PublicKeyFromBase58(req.Contract)
		if err != nil {
			return nil, false, fmt.Errorf("mint address: %w", err)
		}
		fromATA, _, err := sol.FindAssociatedTokenAddress(from, mint)
		if err != nil {
			return nil, false, fmt.Errorf("derive source ATA: %w", err)
		}
		toATA, _, err := sol.FindAssociatedTokenAddress(to, mint)
		if err != nil {
			return nil, false, fmt.Errorf("derive dest ATA: %w", err)
		}
		if !c.tokenAccountExists(ctx, toATA) {
			instrs = append(instrs, ata.NewCreateInstruction(feePayer, to, mint).Build())
			ataCreated = true
		}
		instrs = append(instrs,
			token.NewTransferCheckedInstruction(amount, req.Decimals, fromATA, mint, toATA, from, nil).Build())
	}

	blockhash, err := c.client.GetLatestBlockhash(ctx, c.commitment)
	if err != nil {
		return nil, false, fmt.Errorf("latest blockhash: %w", err)
	}
	tx, err := sol.NewTransaction(instrs, blockhash.Value.Blockhash, sol.TransactionPayer(feePayer))
	if err != nil {
		return nil, false, fmt.Errorf("build tx: %w", err)
	}
	msg, err := tx.Message.MarshalBinary()
	if err != nil {
		return nil, false, fmt.Errorf("marshal message: %w", err)
	}
	// Required signers are the first NumRequiredSignatures account keys, in order.
	n := int(tx.Message.Header.NumRequiredSignatures)
	signers := make([]string, 0, n)
	for i := 0; i < n && i < len(tx.Message.AccountKeys); i++ {
		signers = append(signers, tx.Message.AccountKeys[i].String())
	}
	return &unsignedTx{tx: tx, msg: msg, signers: signers, to: req.To, value: req.AmountBase.String()}, ataCreated, nil
}

// EstimateTransferFee returns the worst-case fee: base fee per signature plus
// ATA rent when the recipient's token account must be created.
func (c *Chain) EstimateTransferFee(ctx context.Context, req port.TransferRequest) (*big.Int, error) {
	utx, ataCreated, err := c.build(ctx, req)
	if err != nil {
		return nil, err
	}
	fee := int64(lamportsPerSignature) * int64(len(utx.signers))
	if ataCreated {
		fee += ataRentLamports
	}
	return big.NewInt(fee), nil
}

// Broadcast places each signature at its signer's account index and submits the
// raw transaction, returning the base58 signature (the tx "hash").
func (c *Chain) Broadcast(ctx context.Context, utx port.UnsignedTx, sigs map[string][]byte) (string, error) {
	ev, ok := utx.(*unsignedTx)
	if !ok {
		return "", fmt.Errorf("unexpected UnsignedTx type %T", utx)
	}
	ev.tx.Signatures = make([]sol.Signature, len(ev.signers))
	for i, addr := range ev.signers {
		sig, ok := sigs[addr]
		if !ok {
			return "", fmt.Errorf("missing signature for signer %s", addr)
		}
		if len(sig) != 64 {
			return "", fmt.Errorf("signer %s: expected 64-byte ed25519 signature, got %d", addr, len(sig))
		}
		ev.tx.Signatures[i] = sol.SignatureFromBytes(sig)
	}
	raw, err := ev.tx.MarshalBinary()
	if err != nil {
		return "", fmt.Errorf("serialize tx: %w", err)
	}
	sig, err := c.client.SendRawTransaction(ctx, raw)
	if err != nil {
		return "", fmt.Errorf("broadcast: %w", err)
	}
	return sig.String(), nil
}

// --- chain queries ---

// LatestBlock returns the latest finalized slot.
func (c *Chain) LatestBlock(ctx context.Context) (uint64, error) {
	return c.client.GetSlot(ctx, c.commitment)
}

// BlockHeader returns a slot's blockhash and its parent's blockhash. A skipped
// slot (no block produced) returns empty strings with no error, so the indexer
// advances past it without scanning or flagging a reorg.
func (c *Chain) BlockHeader(ctx context.Context, slot uint64) (string, string, error) {
	blk, err := c.getBlock(ctx, slot, rpc.TransactionDetailsNone)
	if err != nil {
		if isSkippedSlot(err) {
			return "", "", nil
		}
		return "", "", err
	}
	return blk.Blockhash.String(), blk.PreviousBlockhash.String(), nil
}

// ScanBlock returns native + SPL transfers in a slot whose recipient (owner) is
// in watch. A skipped slot returns no transfers.
func (c *Chain) ScanBlock(ctx context.Context, slot uint64, watch []string) ([]port.Transfer, error) {
	set := strSet(watch)
	if len(set) == 0 {
		return nil, nil
	}
	blk, err := c.getBlock(ctx, slot, rpc.TransactionDetailsFull)
	if err != nil {
		if isSkippedSlot(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get block %d: %w", slot, err)
	}
	var out []port.Transfer
	for i := range blk.Transactions {
		out = append(out, transfersFromTx(&blk.Transactions[i], set, slot)...)
	}
	return out, nil
}

// ScanTx returns transfers within a single tx (filtered by watch) plus its
// confirmation status.
func (c *Chain) ScanTx(ctx context.Context, txHash string, watch []string) ([]port.Transfer, port.TxConfirmation, error) {
	sig, err := sol.SignatureFromBase58(txHash)
	if err != nil {
		return nil, port.TxConfirmation{}, fmt.Errorf("parse signature: %w", err)
	}
	maxVer := uint64(0)
	res, err := c.client.GetTransaction(ctx, sig, &rpc.GetTransactionOpts{
		Encoding:                       sol.EncodingBase64,
		Commitment:                     c.commitment,
		MaxSupportedTransactionVersion: &maxVer,
	})
	if err != nil {
		if isNotFound(err) {
			return nil, port.TxConfirmation{Found: false}, nil
		}
		return nil, port.TxConfirmation{}, err
	}
	if res == nil || res.Meta == nil {
		return nil, port.TxConfirmation{Found: false}, nil
	}
	conf := confirmationFromMeta(res.Meta, res.Slot)

	var out []port.Transfer
	if set := strSet(watch); len(set) > 0 {
		parsed, perr := res.Transaction.GetTransaction()
		if perr == nil {
			out = transfersFromParts(txHash, parsed, res.Meta, set, res.Slot)
		}
	}
	return out, conf, nil
}

// TxStatus returns the confirmation status (and fee) of a broadcast tx.
func (c *Chain) TxStatus(ctx context.Context, txHash string) (port.TxConfirmation, error) {
	sig, err := sol.SignatureFromBase58(txHash)
	if err != nil {
		return port.TxConfirmation{}, fmt.Errorf("parse signature: %w", err)
	}
	maxVer := uint64(0)
	res, err := c.client.GetTransaction(ctx, sig, &rpc.GetTransactionOpts{
		Encoding:                       sol.EncodingBase64,
		Commitment:                     c.commitment,
		MaxSupportedTransactionVersion: &maxVer,
	})
	if err != nil {
		if isNotFound(err) {
			return port.TxConfirmation{Found: false}, nil
		}
		return port.TxConfirmation{}, err
	}
	if res == nil || res.Meta == nil {
		return port.TxConfirmation{Found: false}, nil
	}
	return confirmationFromMeta(res.Meta, res.Slot), nil
}

// ValidateAddress reports whether address is a valid base58 ed25519 public key.
func (c *Chain) ValidateAddress(address string) bool {
	_, err := sol.PublicKeyFromBase58(address)
	return err == nil
}

// NativeBalance reads the on-chain SOL balance (lamports).
func (c *Chain) NativeBalance(ctx context.Context, address string) (*big.Int, error) {
	pk, err := sol.PublicKeyFromBase58(address)
	if err != nil {
		return nil, err
	}
	res, err := c.client.GetBalance(ctx, pk, c.commitment)
	if err != nil {
		return nil, fmt.Errorf("get balance: %w", err)
	}
	return new(big.Int).SetUint64(res.Value), nil
}

// TokenBalance reads the SPL balance of mint held by address's associated token
// account. A missing ATA reads as zero.
func (c *Chain) TokenBalance(ctx context.Context, address, contract string) (*big.Int, error) {
	owner, err := sol.PublicKeyFromBase58(address)
	if err != nil {
		return nil, err
	}
	mint, err := sol.PublicKeyFromBase58(contract)
	if err != nil {
		return nil, err
	}
	tokenAcc, _, err := sol.FindAssociatedTokenAddress(owner, mint)
	if err != nil {
		return nil, err
	}
	res, err := c.client.GetTokenAccountBalance(ctx, tokenAcc, c.commitment)
	if err != nil {
		return big.NewInt(0), nil // no ATA yet => zero balance
	}
	return parseAmount(res.Value.Amount), nil
}

// --- helpers ---

func (c *Chain) getBlock(ctx context.Context, slot uint64, details rpc.TransactionDetailsType) (*rpc.GetBlockResult, error) {
	rewards := false
	maxVer := uint64(0)
	return c.client.GetBlockWithOpts(ctx, slot, &rpc.GetBlockOpts{
		Commitment:                     c.commitment,
		TransactionDetails:             details,
		Rewards:                        &rewards,
		MaxSupportedTransactionVersion: &maxVer,
	})
}

// tokenAccountExists reports whether an SPL token account is already initialized.
func (c *Chain) tokenAccountExists(ctx context.Context, tokenAcc sol.PublicKey) bool {
	_, err := c.client.GetTokenAccountBalance(ctx, tokenAcc, c.commitment)
	return err == nil
}

// transfersFromTx extracts watched transfers from a block transaction.
func transfersFromTx(twm *rpc.TransactionWithMeta, watch map[string]bool, slot uint64) []port.Transfer {
	if twm.Meta == nil || twm.Meta.Err != nil {
		return nil // skip failed txs
	}
	parsed, err := twm.GetTransaction()
	if err != nil || parsed == nil || len(parsed.Signatures) == 0 {
		return nil
	}
	return transfersFromParts(parsed.Signatures[0].String(), parsed, twm.Meta, watch, slot)
}

// transfersFromParts derives native + SPL credits to watched owners from a
// transaction's account-balance and token-balance deltas. Native From is the
// fee payer (account index 0, the sender in our single-transfer txs); SPL From
// is the owner of the token account whose balance decreased.
func transfersFromParts(txHash string, parsed *sol.Transaction, meta *rpc.TransactionMeta, watch map[string]bool, slot uint64) []port.Transfer {
	var out []port.Transfer
	keys := parsed.Message.AccountKeys
	payer := ""
	if len(keys) > 0 {
		payer = keys[0].String()
	}

	// Native SOL: per-account lamport deltas.
	for i := range keys {
		if i >= len(meta.PreBalances) || i >= len(meta.PostBalances) {
			break
		}
		addr := keys[i].String()
		if !watch[addr] {
			continue
		}
		delta := new(big.Int).Sub(
			new(big.Int).SetUint64(meta.PostBalances[i]),
			new(big.Int).SetUint64(meta.PreBalances[i]),
		)
		if delta.Sign() <= 0 {
			continue
		}
		out = append(out, port.Transfer{
			TxHash: txHash, LogIndex: uint(i), BlockNumber: slot,
			From: payer, To: addr, Contract: "", AmountBase: delta,
		})
	}

	// SPL tokens: per-token-account amount deltas.
	pre := tokenByIndex(meta.PreTokenBalances)
	for _, tb := range meta.PostTokenBalances {
		if tb.Owner == nil || tb.UiTokenAmount == nil {
			continue
		}
		owner := tb.Owner.String()
		if !watch[owner] {
			continue
		}
		postAmt := parseAmount(tb.UiTokenAmount.Amount)
		preAmt := big.NewInt(0)
		if p, ok := pre[tb.AccountIndex]; ok && p.UiTokenAmount != nil {
			preAmt = parseAmount(p.UiTokenAmount.Amount)
		}
		delta := new(big.Int).Sub(postAmt, preAmt)
		if delta.Sign() <= 0 {
			continue
		}
		out = append(out, port.Transfer{
			TxHash: txHash, LogIndex: uint(tb.AccountIndex), BlockNumber: slot,
			From:       senderOwner(meta, tb.Mint),
			To:         owner,
			Contract:   tb.Mint.String(),
			AmountBase: delta,
		})
	}
	return out
}

// senderOwner finds the owner of the token account of mint whose balance
// decreased (the SPL transfer's source), best-effort; "" if none.
func senderOwner(meta *rpc.TransactionMeta, mint sol.PublicKey) string {
	post := tokenByIndex(meta.PostTokenBalances)
	for _, p := range meta.PreTokenBalances {
		if p.Mint != mint || p.Owner == nil || p.UiTokenAmount == nil {
			continue
		}
		preAmt := parseAmount(p.UiTokenAmount.Amount)
		postAmt := big.NewInt(0)
		if q, ok := post[p.AccountIndex]; ok && q.UiTokenAmount != nil {
			postAmt = parseAmount(q.UiTokenAmount.Amount)
		}
		if postAmt.Cmp(preAmt) < 0 {
			return p.Owner.String()
		}
	}
	return ""
}

func tokenByIndex(bals []rpc.TokenBalance) map[uint16]rpc.TokenBalance {
	m := make(map[uint16]rpc.TokenBalance, len(bals))
	for _, b := range bals {
		m[b.AccountIndex] = b
	}
	return m
}

func confirmationFromMeta(meta *rpc.TransactionMeta, slot uint64) port.TxConfirmation {
	return port.TxConfirmation{
		Found:       true,
		Success:     meta.Err == nil,
		BlockNumber: slot,
		Fee:         new(big.Int).SetUint64(meta.Fee),
	}
}

func strSet(watch []string) map[string]bool {
	set := make(map[string]bool, len(watch))
	for _, a := range watch {
		set[a] = true
	}
	return set
}

func parseAmount(s string) *big.Int {
	if s == "" {
		return big.NewInt(0)
	}
	n, ok := new(big.Int).SetString(s, 10)
	if !ok {
		return big.NewInt(0)
	}
	return n
}

// isSkippedSlot reports whether an error means the slot produced no block (was
// skipped, or is unavailable), so the indexer can advance past it.
func isSkippedSlot(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "skipped") ||
		strings.Contains(s, "not available") ||
		strings.Contains(s, "missing due to ledger") ||
		strings.Contains(s, "-32007") ||
		strings.Contains(s, "-32009") ||
		strings.Contains(s, "-32004")
}

// isNotFound reports whether GetTransaction returned "not found" (tx not yet
// finalized or unknown).
func isNotFound(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "not found")
}
