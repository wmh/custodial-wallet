// Package base58 implements Bitcoin/Solana base58 encoding (no checksum). It is
// used for ed25519/Solana addresses and signatures, which are base58-encoded
// raw bytes. EVM (hex) does not use this.
package base58

import (
	"fmt"
	"math/big"
	"strings"
)

// alphabet is the Bitcoin base58 alphabet, also used by Solana.
const alphabet = "123456789ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz"

var radix = big.NewInt(58)

// Encode returns the base58 encoding of input. Leading zero bytes map to
// leading '1's (the zero digit), preserving length information.
func Encode(input []byte) string {
	zeros := 0
	for zeros < len(input) && input[zeros] == 0 {
		zeros++
	}
	num := new(big.Int).SetBytes(input)
	mod := new(big.Int)
	var out []byte
	for num.Sign() > 0 {
		num.DivMod(num, radix, mod)
		out = append(out, alphabet[mod.Int64()])
	}
	for i := 0; i < zeros; i++ {
		out = append(out, alphabet[0])
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return string(out)
}

// Decode parses a base58 string into its raw bytes.
func Decode(s string) ([]byte, error) {
	num := new(big.Int)
	for i := 0; i < len(s); i++ {
		idx := strings.IndexByte(alphabet, s[i])
		if idx < 0 {
			return nil, fmt.Errorf("invalid base58 character %q", s[i])
		}
		num.Mul(num, radix)
		num.Add(num, big.NewInt(int64(idx)))
	}
	dec := num.Bytes()
	zeros := 0
	for zeros < len(s) && s[zeros] == alphabet[0] {
		zeros++
	}
	out := make([]byte, zeros+len(dec))
	copy(out[zeros:], dec)
	return out, nil
}
