// Package port defines the interfaces that decouple the wallet core from the
// pieces most likely to become independent services later: key custody/signing,
// per-chain clients, risk control, and the deposit ingestion boundary. Today
// every implementation is in-process; swapping in a remote adapter (gRPC/HTTP,
// tss-lib + KMS, a different-language scanner) means implementing one of these
// interfaces and changing nothing else.
package port

import (
	"context"
	"math/big"

	"github.com/wmh/custodial-wallet/internal/domain"
)

// ---------------------------------------------------------------------------
// Signer: key custody + signing. In production this is a remote service that
// keeps key material in an enclave / KMS and signs via MPC (tss-lib). The core
// never sees a private key — it only asks for a signature over a digest.
// ---------------------------------------------------------------------------

type SignerAccount struct {
	Address   string
	PublicKey string // uncompressed hex
}

type Signer interface {
	// CreateAccount generates a new key for the given chain kind and returns
	// its address and public key. The private key never leaves the signer.
	CreateAccount(ctx context.Context, chainKind string) (SignerAccount, error)
	// SignDigest returns a signature over digest for the key owning address.
	// For secp256k1/EVM this is a 65-byte [R||S||V] recoverable signature.
	SignDigest(ctx context.Context, address string, digest []byte) ([]byte, error)
}

// ---------------------------------------------------------------------------
// Chain: build/broadcast/query for one blockchain. Adding a chain = adding one
// implementation. Signing is delegated to Signer: BuildTransfer produces an
// UnsignedTx, the caller signs UnsignedTx.SigningHash() via the Signer, then
// Broadcast reassembles and submits.
// ---------------------------------------------------------------------------

type TransferRequest struct {
	From       string
	To         string
	AmountBase *big.Int // base units (wei / smallest unit)
	Contract   string   // empty = native coin
	Decimals   uint8
	// Overrides for replace-by-fee (RBF) bumps; nil = use chain defaults.
	Nonce        *uint64  // reuse a specific nonce (replace a stuck tx)
	MinGasFeeCap *big.Int // floor for gasFeeCap
	MinGasTipCap *big.Int // floor for gasTipCap
}

// TxMeta is the chain-agnostic view of a built transaction, for persistence.
type TxMeta struct {
	To        string
	Nonce     uint64
	GasLimit  uint64
	GasFeeCap string
	GasTipCap string
	Value     string
	Data      string // hex, "0x"-prefixed
}

// UnsignedTx is a built-but-unsigned transaction. SigningHash is what the Signer
// signs; the concrete implementation knows how to reassemble with the signature.
type UnsignedTx interface {
	From() string
	SigningHash() []byte
	Meta() TxMeta
}

// Transfer is a normalized inbound/outbound value movement found on-chain.
type Transfer struct {
	TxHash      string
	LogIndex    uint   // 0 for native transfers
	BlockNumber uint64
	From        string
	To          string
	Contract    string   // empty = native
	AmountBase  *big.Int // base units
}

// TxConfirmation is the on-chain status of a broadcast transaction.
type TxConfirmation struct {
	Found       bool
	Success     bool
	BlockNumber uint64
	GasUsed     uint64
	// Fee is the gas fee actually paid, in the chain's native base units
	// (e.g. wei). For EVM = gasUsed * effectiveGasPrice. Charged to the tx
	// sender's native balance even when the tx reverted.
	Fee *big.Int
}

type Chain interface {
	Name() string
	// BuildTransfer fills nonce/gas/fees and returns an unsigned transfer.
	BuildTransfer(ctx context.Context, req TransferRequest) (UnsignedTx, error)
	// EstimateTransferFee returns the worst-case gas fee (native base units) for
	// a transfer, for sizing native sweeps and ERC20 gas funding.
	EstimateTransferFee(ctx context.Context, req TransferRequest) (*big.Int, error)
	// Broadcast attaches sig to tx and submits it, returning the tx hash.
	Broadcast(ctx context.Context, tx UnsignedTx, sig []byte) (string, error)
	// LatestBlock returns the current head block number.
	LatestBlock(ctx context.Context) (uint64, error)
	// BlockHeader returns a block's own hash and its parent hash, for reorg
	// (parent-continuity) detection.
	BlockHeader(ctx context.Context, number uint64) (hash, parentHash string, err error)
	// ScanBlock returns transfers in block `number` whose To is in `watch`
	// (native + ERC20). Empty `watch` means "match nothing" for efficiency.
	ScanBlock(ctx context.Context, number uint64, watch []string) ([]Transfer, error)
	// ScanTx returns transfers within a single tx (filtered by watch) and its
	// on-chain confirmation status.
	ScanTx(ctx context.Context, txHash string, watch []string) ([]Transfer, TxConfirmation, error)
	// TxStatus returns the confirmation status of a broadcast tx hash.
	TxStatus(ctx context.Context, txHash string) (TxConfirmation, error)
	// ValidateAddress reports whether address is well-formed for the chain.
	ValidateAddress(address string) bool
	// NativeBalance reads the on-chain native-coin balance (base units).
	NativeBalance(ctx context.Context, address string) (*big.Int, error)
	// TokenBalance reads the on-chain ERC20 balance of contract for address.
	TokenBalance(ctx context.Context, address, contract string) (*big.Int, error)
}

// ---------------------------------------------------------------------------
// RiskEngine: decides whether a withdrawal is allowed and how it must be signed.
// The bundled engines approve as auto-sign (Passthrough) or enforce per-coin
// limits (RuleEngine); a richer service can add velocity, SDN/AML and multi-sig
// routing behind the same interface.
// ---------------------------------------------------------------------------

type WithdrawIntent struct {
	AccountID  uint64
	Chain      string
	Coin       string
	From       string
	To         string
	AmountBase *big.Int
}

type RiskDecision struct {
	Approved   bool
	SignMethod domain.SignMethod
	Reason     string
}

type RiskEngine interface {
	Evaluate(ctx context.Context, intent WithdrawIntent) (RiskDecision, error)
}

// ---------------------------------------------------------------------------
// DepositIngestor: the boundary where scanners (any language/process) report
// deposits and confirmations into the ledger. The Go EVM indexer calls it
// in-process; an external scanner POSTs the same normalized events to the
// internal HTTP API, which forwards to this interface.
// ---------------------------------------------------------------------------

type DepositEvent struct {
	Chain       string
	Coin        string
	BlockNumber uint64
	TxHash      string
	LogIndex    uint
	From        string
	To          string
	AmountBase  string // base units (decimal string)
}

// ---------------------------------------------------------------------------
// Notifier: pushes signed webhook events to integrators (deposit confirmed,
// withdrawal state changes). Delivery is best-effort and asynchronous. A no-op
// default means services don't need nil checks.
// ---------------------------------------------------------------------------

type WebhookEvent struct {
	Type      string // deposit.confirmed | withdrawal.sent | withdrawal.confirmed | withdrawal.failed | withdrawal.internal
	AccountID uint64
	RefType   string // deposit | withdrawal
	RefID     uint64
	Payload   map[string]any
}

type Notifier interface {
	Notify(ev WebhookEvent)
}

// NopNotifier discards events; the default until a real notifier is wired.
type NopNotifier struct{}

func (NopNotifier) Notify(WebhookEvent) {}

type DepositIngestor interface {
	// RecordDeposit upserts a detected deposit (idempotent on chain+tx+logindex).
	RecordDeposit(ctx context.Context, ev DepositEvent) error
	// UpdateConfirmations advances confirmations for a deposit and credits the
	// balance once the chain's threshold is reached (credit-once).
	UpdateConfirmations(ctx context.Context, chain, txHash string, logIndex uint, confirmations uint64) error
	// ReconcileDeposit corrects a recorded deposit to freshly-scanned values and
	// applies only the delta of the credited amount (idempotent correction).
	ReconcileDeposit(ctx context.Context, ev DepositEvent, confirmations uint64) error
}
