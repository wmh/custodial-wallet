package solana

import (
	sol "github.com/gagliardetto/solana-go"
	"github.com/wmh/custodial-wallet/internal/port"
)

// unsignedTx wraps a built *solana.Transaction. The Signer signs SigningPayload
// (the serialized message) once per required signer; Broadcast places each
// signature at its account index and submits.
type unsignedTx struct {
	tx      *sol.Transaction
	msg     []byte   // serialized message: the bytes every signer signs
	signers []string // required signers, in account-key order (index 0 = fee payer)
	to      string
	value   string
}

var _ port.UnsignedTx = (*unsignedTx)(nil)

func (u *unsignedTx) From() string { return u.signers[0] }

func (u *unsignedTx) SigningPayload() []byte { return u.msg }

func (u *unsignedTx) Signers() []string { return u.signers }

func (u *unsignedTx) Meta() port.TxMeta {
	// Solana has no nonce/gas; only To and Value are meaningful for the record.
	return port.TxMeta{To: u.to, Value: u.value}
}
