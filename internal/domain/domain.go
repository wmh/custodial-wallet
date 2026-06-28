// Package domain holds chain-agnostic entities, enums and status constants
// shared across services. It depends on nothing else in the project.
package domain

// AddressType distinguishes a per-user deposit address from an operational hot
// wallet that funds withdrawals.
type AddressType string

const (
	AddressTypeDeposit AddressType = "deposit" // per-user receiving address
	AddressTypeHot     AddressType = "hot"     // operational wallet that funds withdrawals / collects sweeps
	AddressTypeFee     AddressType = "fee"     // gas wallet: funds deposit addresses' gas for ERC20 sweeps
)

// DepositStatus tracks a detected inbound transfer through confirmation.
type DepositStatus string

const (
	DepositDetected  DepositStatus = "detected"  // seen on-chain, not yet enough confirmations
	DepositConfirmed DepositStatus = "confirmed" // credited to the balance ledger
	DepositFailed    DepositStatus = "failed"    // dropped/reorged out
	DepositVoided    DepositStatus = "voided"    // operator-voided (wrong/erroneous credit reversed)
)

// WithdrawStatus tracks an outbound transfer from request to confirmation.
type WithdrawStatus string

const (
	WithdrawPending   WithdrawStatus = "pending"   // accepted, not yet signed
	WithdrawSigned    WithdrawStatus = "signed"    // signed, not yet broadcast
	WithdrawSent      WithdrawStatus = "sent"      // broadcast, awaiting confirmations
	WithdrawConfirmed WithdrawStatus = "confirmed" // confirmed on-chain
	WithdrawFailed    WithdrawStatus = "failed"    // rejected or failed on-chain
)

// TxStatus tracks the on-chain transaction backing a withdrawal.
type TxStatus string

const (
	TxSigned    TxStatus = "signed"
	TxSent      TxStatus = "sent"
	TxConfirmed TxStatus = "confirmed"
	TxFailed    TxStatus = "failed"
)

// ConcentrationStatus tracks a sweep of a deposit address into a hot wallet.
// Native sweeps go pending->sweeping->success. ERC20 sweeps insert a gas-funding
// stage first: pending->gas_funding->gas_funded->sweeping->success.
type ConcentrationStatus string

const (
	ConcentrationPending    ConcentrationStatus = "pending"
	ConcentrationGasFunding ConcentrationStatus = "gas_funding" // ERC20: hot->deposit gas tx sent
	ConcentrationGasFunded  ConcentrationStatus = "gas_funded"  // ERC20: gas tx confirmed, ready to sweep
	ConcentrationSweeping   ConcentrationStatus = "sweeping"    // sweep tx sent
	ConcentrationSuccess    ConcentrationStatus = "success"
	ConcentrationFailed     ConcentrationStatus = "failed"
)

// SignMethod is the risk engine's decision on how a withdrawal must be signed.
// The bundled engines emit SignAuto; SignManual/SignReject are reserved for a future
// risk service and multi-sig flow.
type SignMethod string

const (
	SignAuto     SignMethod = "auto"     // system fetches the key and signs automatically
	SignManual   SignMethod = "manual"   // requires human / multi-sig approval
	SignReject   SignMethod = "reject"   // blocked by risk control
	SignInternal SignMethod = "internal" // book-only transfer (same-account), no signing/no chain tx
)
