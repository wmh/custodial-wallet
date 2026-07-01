package evm

import (
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/wmh/custodial-wallet/internal/port"
)

// unsignedTx wraps a built *types.Transaction so the Signer can sign its hash
// and Broadcast can reassemble it with the signature.
type unsignedTx struct {
	tx     *types.Transaction
	signer types.Signer
	from   string
}

var _ port.UnsignedTx = (*unsignedTx)(nil)

func (u *unsignedTx) From() string { return u.from }

func (u *unsignedTx) SigningPayload() []byte { return u.signer.Hash(u.tx).Bytes() }

// Signers: an EVM tx is authorized by a single sender signature.
func (u *unsignedTx) Signers() []string { return []string{u.from} }

func (u *unsignedTx) Meta() port.TxMeta {
	tx := u.tx
	to := ""
	if tx.To() != nil {
		to = tx.To().Hex()
	}
	data := "0x"
	if len(tx.Data()) > 0 {
		data += hexEncode(tx.Data())
	}
	return port.TxMeta{
		To:        to,
		Nonce:     tx.Nonce(),
		GasLimit:  tx.Gas(),
		GasFeeCap: tx.GasFeeCap().String(),
		GasTipCap: tx.GasTipCap().String(),
		Value:     tx.Value().String(),
		Data:      data,
	}
}

func hexEncode(b []byte) string {
	const hexdigits = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, c := range b {
		out[i*2] = hexdigits[c>>4]
		out[i*2+1] = hexdigits[c&0x0f]
	}
	return string(out)
}
